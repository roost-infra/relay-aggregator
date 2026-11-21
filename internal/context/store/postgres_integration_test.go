package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/migrations"
)

// TestPostgresStoreIntegration exercises the real SQL against PostgreSQL. It is
// skipped unless CONTEXT_TEST_DATABASE_URL points at a disposable database:
//
//	CONTEXT_TEST_DATABASE_URL=postgres://... go test ./internal/context/store -run Integration
//
// It applies 0002_context.sql itself (idempotent), uses a unique session id and
// deletes only its own rows.
func TestPostgresStoreIntegration(t *testing.T) {
	dsn := os.Getenv("CONTEXT_TEST_DATABASE_URL")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("CONTEXT_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping: %v", err)
	}
	body, err := migrations.FS.ReadFile("0002_context.sql")
	if err != nil {
		pool.Close()
		t.Fatalf("read migration: %v", err)
	}
	if _, err := pool.Exec(ctx, string(body)); err != nil {
		pool.Close()
		t.Fatalf("apply 0002_context.sql: %v", err)
	}

	cipher, err := NewAESCipher(testKey())
	if err != nil {
		pool.Close()
		t.Fatalf("cipher: %v", err)
	}
	now := time.Now()
	clock := func() time.Time { return now }
	s, err := NewPostgresWithPool(pool,
		WithCipher(cipher),
		WithClock(clock),
		WithLockWait(150*time.Millisecond),
	)
	if err != nil {
		pool.Close()
		t.Fatalf("NewPostgresWithPool: %v", err)
	}
	sessionID := "integration-" + strings.ReplaceAll(t.Name(), "/", "-") + "-" + time.Now().Format("150405.000000000")
	k := session.ResolveKey(sessionID, "org-integration", "keyhash-integration", "claude-test", "system", "hello")
	storageID := k.StorageKey()

	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, q := range []string{
			`DELETE FROM context.context_compressions WHERE session_id = $1`,
			`DELETE FROM context.context_messages WHERE session_id = $1`,
			`DELETE FROM context.context_blocks WHERE session_id = $1`,
			`DELETE FROM context.context_sessions WHERE session_id = $1`,
		} {
			if _, err := pool.Exec(cctx, q, storageID); err != nil {
				t.Logf("cleanup %q: %v", q, err)
			}
		}
		s.Close()
	})

	if _, found, err := s.Load(ctx, k); err != nil || found {
		t.Fatalf("Load missing = found %v, err %v", found, err)
	}

	state := core.State{
		SessionID: k.SessionID,
		Blocks: []core.Block{{
			BlockID:             "b1",
			RunID:               "r1",
			Tier:                1,
			Topic:               "setup",
			Summary:             "The user set up the repository.",
			EffectiveMessageIDs: []string{"m1", "m2"},
			DirectBlockIDs:      []string{},
			Active:              true,
		}},
		Refs: core.RefMap{
			ByRaw: map[string]string{"raw-1": "m1"},
			ByRef: map[string]string{"m1": "raw-1"},
		},
		Nudge:       core.NudgeState{BaselineTokens: 1000, Anchors: map[string]string{"a": "b"}},
		Stats:       core.Stats{TokensCompressed: 800, CompressionCount: 1},
		NextBlockID: 2,
		NextRunID:   2,
	}
	if err := s.Save(ctx, k, state, 30*time.Minute); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, found, err := s.Load(ctx, k)
	if err != nil || !found {
		t.Fatalf("Load = found %v, err %v", found, err)
	}
	if got.SessionID != k.SessionID || len(got.Blocks) != 1 || got.Blocks[0].Summary != state.Blocks[0].Summary {
		t.Fatalf("loaded state mismatch: %+v", got)
	}
	if got.Refs.ByRef["m1"] != "raw-1" || got.Nudge.Anchors["a"] != "b" {
		t.Fatalf("loaded maps mismatch: %+v", got)
	}
	if got.SchemaVersion != session.CurrentSchemaVersion {
		t.Fatalf("schema version = %d", got.SchemaVersion)
	}

	// Blocks are normalised; a second Save with no blocks must clear them.
	if err := s.Save(ctx, k, core.State{SessionID: k.SessionID}, 30*time.Minute); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	var blockCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM context.context_blocks WHERE session_id = $1`, storageID).Scan(&blockCount); err != nil {
		t.Fatal(err)
	}
	if blockCount != 0 {
		t.Fatalf("blocks after empty save = %d, want 0", blockCount)
	}

	const secret = "the user's private prompt 你好"
	msgs := []core.Message{
		{Ref: "m1", RawID: "raw-1", Role: "user", ContentType: "text", Text: secret},
		{Ref: "m2", RawID: "raw-2", Role: "assistant", ContentType: "text", Text: "answer"},
	}
	if err := s.AppendMessages(ctx, k, msgs); err != nil {
		t.Fatalf("AppendMessages: %v", err)
	}
	loaded, err := s.LoadMessages(ctx, k)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("LoadMessages = %v, %v", loaded, err)
	}
	if loaded[0].Text != secret || loaded[0].RawID != "raw-1" || loaded[1].Role != "assistant" {
		t.Fatalf("messages mismatch: %+v", loaded)
	}
	var cipherText []byte
	if err := pool.QueryRow(ctx,
		`SELECT content_cipher FROM context.context_messages WHERE session_id = $1 AND ref = 'm1'`,
		storageID,
	).Scan(&cipherText); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(cipherText, []byte(secret)) {
		t.Fatal("message content is stored in plaintext")
	}
	if plaintext, err := cipher.Decrypt(cipherText); err != nil || string(plaintext) != secret {
		t.Fatalf("stored ciphertext does not decrypt: %q, %v", plaintext, err)
	}

	rec := session.CompressionRecord{
		RequestID:            "req-" + sessionID,
		Ranges:               []core.Range{{StartRef: "m1", EndRef: "m2", Summary: "summary", Topic: "setup"}},
		BeforeTokens:         200,
		AfterTokens:          40,
		BillableTokens:       200,
		UpstreamInputTokens:  40,
		UpstreamOutputTokens: 10,
		CacheReadTokens:      5,
	}
	if err := s.SaveCompression(ctx, k, rec); err != nil {
		t.Fatalf("SaveCompression: %v", err)
	}
	if err := s.SaveCompression(ctx, k, rec); err != nil {
		t.Fatalf("SaveCompression retry: %v", err)
	}
	var compressions int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM context.context_compressions WHERE session_id = $1`, storageID,
	).Scan(&compressions); err != nil {
		t.Fatal(err)
	}
	if compressions != 1 {
		t.Fatalf("compression rows = %d, want 1 (request id is the idempotency key)", compressions)
	}
	if err := s.SaveCompression(ctx, k, session.CompressionRecord{}); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("empty request id error = %v, want ErrInvalidRecord", err)
	}

	// Locks: the second acquisition must time out, the first unlock frees it.
	unlock, err := s.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := s.Lock(waitCtx, k, time.Minute); !errors.Is(err, session.ErrLockTimeout) {
		t.Fatalf("second Lock error = %v, want ErrLockTimeout", err)
	}
	unlock()
	unlock()
	unlock2, err := s.Lock(ctx, k, time.Minute)
	if err != nil {
		t.Fatalf("relock: %v", err)
	}
	unlock2()

	// Expiry: the store's clock is the source of truth for expires_at.
	now = now.Add(31 * time.Minute)
	if _, found, err := s.Load(ctx, k); err != nil || found {
		t.Fatalf("expired Load = found %v, err %v", found, err)
	}
}
