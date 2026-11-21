package acpstore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/JingxuanC/relay-aggregator/migrations"
)

// TestPostgresStoreIntegration exercises the real SQL. It is skipped unless
// ROOST_TEST_DATABASE_URL points at a disposable database:
//
//	ROOST_TEST_DATABASE_URL=postgres://... go test ./internal/acpstore -run Integration
//
// The test applies 0008_acp_sessions.sql itself (idempotent), uses a unique
// org/session pair and deletes only its own rows.
func TestPostgresStoreIntegration(t *testing.T) {
	dsn := os.Getenv("ROOST_TEST_DATABASE_URL")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("ROOST_TEST_DATABASE_URL is not set")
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
	for _, name := range []string{"0008_acp_sessions.sql", "0009_acp_sessions_version.sql"} {
		body, err := migrations.FS.ReadFile(name)
		if err != nil {
			pool.Close()
			t.Fatalf("read migration %s: %v", name, err)
		}
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			pool.Close()
			t.Fatalf("apply %s: %v", name, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := func() time.Time { return now }
	store, err := NewPostgresWithPool(pool, WithPostgresClock(clock))
	if err != nil {
		pool.Close()
		t.Fatalf("NewPostgresWithPool: %v", err)
	}
	suffix := strings.ReplaceAll(t.Name(), "/", "-") + "-" + now.Format("150405.000000000")
	key, err := NewSessionKey("org-"+suffix, "user-"+suffix, "session-"+suffix)
	if err != nil {
		pool.Close()
		t.Fatalf("key: %v", err)
	}
	second, _ := NewSessionKey(key.OrgID, key.UserID, key.SessionID+"-second")
	// Same org and client session, different authenticated user: this must be a
	// different row, not an overwrite of key.
	otherUser, _ := NewSessionKey(key.OrgID, key.UserID+"-other", key.SessionID)

	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, item := range []SessionKey{key, second, otherUser} {
			if _, err := pool.Exec(cctx, deleteSessionSQL, item.OrgID, item.UserID, item.SessionID); err != nil {
				t.Logf("cleanup %s: %v", item, err)
			}
		}
	}
	t.Cleanup(func() {
		cleanup()
		store.Close()
	})

	if _, found, err := store.Load(ctx, key); err != nil || found {
		t.Fatalf("Load missing = found %v err %v", found, err)
	}

	state := testState()
	state.NextBlockID = 7
	state.Nudge.Anchors["unicode"] = "héllo · 世界"
	wantJSON := mustJSON(t, state)
	if err := store.Save(ctx, key, state, time.Minute); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, found, err := store.Load(ctx, key)
	if err != nil || !found {
		t.Fatalf("Load = found %v err %v", found, err)
	}
	if got := mustJSON(t, loaded); got != wantJSON {
		t.Fatalf("round trip changed JSON\n got: %s\nwant: %s", got, wantJSON)
	}
	record, found, err := store.LoadRecord(ctx, key)
	if err != nil || !found || record.Version != 1 {
		t.Fatalf("LoadRecord version = %d found %v err %v", record.Version, found, err)
	}
	if _, err := store.SaveRecord(ctx, key, StateRecord{State: state, Version: 1}, time.Minute); err != nil {
		t.Fatalf("fenced update: %v", err)
	}
	if _, err := store.SaveRecord(ctx, key, StateRecord{State: state, Version: 1}, time.Minute); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale version err = %v, want conflict", err)
	}

	// Upsert replaces the payload for the same composite key.
	state.Blocks[0].Summary = "updated summary"
	state.NextBlockID = 8
	wantJSON = mustJSON(t, state)
	if err := store.Save(ctx, key, state, time.Minute); err != nil {
		t.Fatalf("Save upsert: %v", err)
	}
	loaded, found, err = store.Load(ctx, key)
	if err != nil || !found {
		t.Fatalf("Load after upsert = found %v err %v", found, err)
	}
	if got := mustJSON(t, loaded); got != wantJSON {
		t.Fatalf("upsert JSON mismatch\n got: %s\nwant: %s", got, wantJSON)
	}

	// The same org and client session under a different user is a different
	// row; saving it must not overwrite key.
	otherState := testState()
	otherState.NextBlockID = 99
	if err := store.Save(ctx, otherUser, otherState, time.Minute); err != nil {
		t.Fatalf("Save other user: %v", err)
	}
	if loaded, found, err := store.Load(ctx, otherUser); err != nil || !found {
		t.Fatalf("Load other user = found %v err %v", found, err)
	} else if loaded.NextBlockID != 99 {
		t.Fatalf("other user NextBlockID = %d, want 99", loaded.NextBlockID)
	}
	if loaded, found, err := store.Load(ctx, key); err != nil || !found {
		t.Fatalf("Load key after other user save = found %v err %v", found, err)
	} else if loaded.NextBlockID != 8 {
		t.Fatalf("same-user key was overwritten by another user: NextBlockID = %d", loaded.NextBlockID)
	}

	// Per-key TTL is evaluated against the store clock.
	if err := store.Save(ctx, key, state, time.Minute); err != nil {
		t.Fatalf("Save ttl: %v", err)
	}
	now = now.Add(2 * time.Minute)
	if _, found, err := store.Load(ctx, key); err != nil || found {
		t.Fatalf("expired Load = found %v err %v", found, err)
	}

	// Delete is scoped to the key.
	now = now.Add(time.Minute)
	if err := store.Save(ctx, key, state, time.Hour); err != nil {
		t.Fatalf("Save before delete: %v", err)
	}
	if err := store.Save(ctx, second, state, time.Hour); err != nil {
		t.Fatalf("Save second: %v", err)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, found, err := store.Load(ctx, key); err != nil || found {
		t.Fatalf("Load after Delete = found %v err %v", found, err)
	}
	if _, found, err := store.Load(ctx, second); err != nil || !found {
		t.Fatalf("Delete removed the wrong key: second found %v err %v", found, err)
	}

	// Expired-row cleanup is optional but must be scoped to the deadline.
	if err := store.Save(ctx, key, state, time.Second); err != nil {
		t.Fatalf("Save short ttl: %v", err)
	}
	now = now.Add(time.Minute)
	if _, err := store.DeleteExpired(ctx); err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if _, found, err := store.Load(ctx, key); err != nil || found {
		t.Fatalf("Load after DeleteExpired = found %v err %v", found, err)
	}

	// The stored payload is valid jsonb, not a double-encoded string.
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT state FROM acp_sessions WHERE org_id = $1 AND user_id = $2 AND session_id = $3`,
		second.OrgID, second.UserID, second.SessionID).Scan(&raw); err != nil {
		t.Fatalf("read raw state: %v", err)
	}
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("stored state is not a JSON object: %v", err)
	}
	if _, ok := probe["blocks"]; !ok {
		t.Fatalf("stored state is missing blocks: %s", raw)
	}
}
