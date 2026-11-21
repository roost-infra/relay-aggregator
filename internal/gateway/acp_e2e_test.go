package gateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

const acpTestSession = "session-acp-1"

// acpSpyStore wraps the in-memory store and records calls. It is deliberately
// memory-backed: these tests never touch a real database.
type acpSpyStore struct {
	mu sync.Mutex

	inner *acpstore.MemoryStore

	loads     int
	saves     int
	deletes   int
	loadErr   error
	saveErr   error
	lastKey   acpstore.SessionKey
	lastState acp.CompressionState
	foundLast bool
}

func newACPSpyStore() *acpSpyStore {
	return &acpSpyStore{inner: acpstore.NewMemoryStore()}
}

func (s *acpSpyStore) LoadRecord(ctx context.Context, key acpstore.SessionKey) (acpstore.StateRecord, bool, error) {
	s.mu.Lock()
	s.loads++
	s.lastKey = key
	err := s.loadErr
	s.mu.Unlock()
	if err != nil {
		return acpstore.StateRecord{}, false, err
	}
	record, found, err := s.inner.LoadRecord(ctx, key)
	s.mu.Lock()
	s.foundLast = found
	if found {
		s.lastState = record.State
	}
	s.mu.Unlock()
	return record, found, err
}

func (s *acpSpyStore) SaveRecord(ctx context.Context, key acpstore.SessionKey, record acpstore.StateRecord, ttl time.Duration) (acpstore.StateRecord, error) {
	s.mu.Lock()
	s.saves++
	s.lastKey = key
	s.lastState = record.State
	err := s.saveErr
	s.mu.Unlock()
	if err != nil {
		return acpstore.StateRecord{}, err
	}
	return s.inner.SaveRecord(ctx, key, record, ttl)
}

func (s *acpSpyStore) Load(ctx context.Context, key acpstore.SessionKey) (acp.CompressionState, bool, error) {
	s.mu.Lock()
	s.loads++
	s.lastKey = key
	err := s.loadErr
	s.mu.Unlock()
	if err != nil {
		return acp.CompressionState{}, false, err
	}
	state, found, err := s.inner.Load(ctx, key)
	s.mu.Lock()
	s.foundLast = found
	s.mu.Unlock()
	return state, found, err
}

func (s *acpSpyStore) Save(ctx context.Context, key acpstore.SessionKey, state acp.CompressionState, ttl time.Duration) error {
	s.mu.Lock()
	s.saves++
	s.lastKey = key
	s.lastState = state
	err := s.saveErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.inner.Save(ctx, key, state, ttl)
}

func (s *acpSpyStore) Delete(ctx context.Context, key acpstore.SessionKey) error {
	s.mu.Lock()
	s.deletes++
	s.mu.Unlock()
	return s.inner.Delete(ctx, key)
}

func (s *acpSpyStore) counts() (loads, saves int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads, s.saves
}

func (s *acpSpyStore) savedState() (acpstore.SessionKey, acp.CompressionState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastKey, s.lastState, s.saves > 0
}

func (c *memoryLogCapture) hasMessage(msg string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, got := range c.msgs {
		if got == msg {
			return true
		}
	}
	return false
}

func (c *memoryLogCapture) fieldsForMessage(msg string) []observability.Fields {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]observability.Fields, 0, 1)
	for i, got := range c.msgs {
		if got == msg {
			out = append(out, c.records[i])
		}
	}
	return out
}

// enableACP mutates a loaded configuration into the test ACP shape. The
// configuration parser already applied the documented defaults, so this only
// flips the explicit rollout flags and optional narrow overrides.
func enableACP(shadow bool, overrides *config.ACPConfigOverrides) func(*config.Config) {
	return func(c *config.Config) {
		c.ACP.Enabled = true
		c.ACP.Shadow = shadow
		c.ACP.Store = config.StorageBackendMemory
		c.ACP.SessionHeader = "X-Roost-Session"
		c.ACP.TTL = time.Hour
		if overrides != nil {
			c.ACP.ConfigOverrides = *overrides
		}
	}
}

func acpTinyWindowOverrides() *config.ACPConfigOverrides {
	limit := 1000
	preserve := 1
	return &config.ACPConfigOverrides{
		ModelContextLimit:      &limit,
		PreserveRecentMessages: &preserve,
	}
}

// acpLargeChatBody is large enough to cross the emergency truncation wall with
// the tiny test window above: the first user message is a >1000-token text
// candidate outside the recent-message preserve zone.
func acpLargeChatBody() string {
	big := strings.Repeat("context detail ", 360)
	payload := map[string]any{
		"model":      "placeholder-chat",
		"max_tokens": 64,
		"messages": []map[string]any{
			{"role": "user", "content": big},
			{"role": "user", "content": "latest question"},
		},
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

func TestACPDisabledPathPassThroughExact(t *testing.T) {
	t.Parallel()

	bodies := make(chan []byte, 1)
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
		logger:          logger,
	})
	request := chatRequestBody(64)
	resp, _ := h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if forwarded := waitBody(t, bodies); string(forwarded) != request {
		t.Fatalf("disabled acp changed the forwarded body:\n got %s\nwant %s", forwarded, request)
	}
	if logger.hasMessage("acp_shadow") || logger.hasMessage("acp_active") {
		t.Fatal("disabled acp emitted an acp log record")
	}
}

func TestACPShadowForwardsOriginalAndLogs(t *testing.T) {
	t.Parallel()

	store := newACPSpyStore()
	bodies := make(chan []byte, 1)
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(true, acpTinyWindowOverrides()),
		acpStore:        store,
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
		logger:          logger,
	})
	request := acpLargeChatBody()
	resp, _ := h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if forwarded := waitBody(t, bodies); string(forwarded) != request {
		t.Fatalf("shadow acp changed the forwarded body:\n got %s\nwant %s", forwarded, request)
	}
	loads, saves := store.counts()
	if loads != 1 {
		t.Fatalf("shadow Load calls = %d, want 1", loads)
	}
	if saves != 0 {
		t.Fatalf("shadow Save calls = %d, want 0 (shadow must not persist state)", saves)
	}
	records := logger.fieldsForMessage("acp_shadow")
	if len(records) != 1 {
		t.Fatalf("acp_shadow records = %d, want 1", len(records))
	}
	got := records[0]
	if !got.ACPShadow {
		t.Fatal("acp_shadow log is missing the shadow marker")
	}
	if !got.ACPApplied {
		t.Fatal("expected the tiny-window body to be transformable in shadow mode")
	}
	if got.ACPBodyHash == "" {
		t.Fatal("acp_shadow log is missing the body hash")
	}
	if got.ACPTokensBefore <= 0 || got.ACPTokensSaved <= 0 {
		t.Fatalf("acp_shadow token metadata = before %d saved %d", got.ACPTokensBefore, got.ACPTokensSaved)
	}
	if got.ACPDiffBytes == 0 {
		t.Fatal("acp_shadow log is missing the body byte delta")
	}
	if got.ACPProtocol != string(acp.RelayProtocolOpenAI) {
		t.Fatalf("acp_shadow protocol = %q", got.ACPProtocol)
	}
}

func TestACPActiveTransformsAndPersists(t *testing.T) {
	t.Parallel()

	store := newACPSpyStore()
	bodies := make(chan []byte, 2)
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, acpTinyWindowOverrides()),
		acpStore:        store,
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
	})
	request := acpLargeChatBody()
	resp, _ := h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	forwarded := string(waitBody(t, bodies))
	if forwarded == request {
		t.Fatal("active acp did not replace the upstream body")
	}
	if !strings.Contains(forwarded, "[truncated for context space]") {
		t.Fatalf("transformed body is missing the truncation marker: %s", forwarded)
	}

	loads, saves := store.counts()
	if loads != 1 || saves != 1 {
		t.Fatalf("loads/saves = %d/%d, want 1/1", loads, saves)
	}
	key, state, ok := store.savedState()
	if !ok {
		t.Fatal("state was not saved")
	}
	if key.OrgID != testSubject || key.SessionID != acpTestSession {
		t.Fatalf("saved key = %+v", key)
	}
	if state.LastPassIDs == nil {
		t.Fatal("saved state does not look like a processed turn")
	}

	// A second turn for the same key must Load the persisted state before Save.
	resp, _ = h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second status = %d", resp.StatusCode)
	}
	_ = waitBody(t, bodies)
	loads, saves = store.counts()
	if loads != 2 || saves != 2 {
		t.Fatalf("second turn loads/saves = %d/%d, want 2/2", loads, saves)
	}
}

func TestACPBlankSessionPassThrough(t *testing.T) {
	t.Parallel()

	store := newACPSpyStore()
	bodies := make(chan []byte, 1)
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, acpTinyWindowOverrides()),
		acpStore:        store,
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
		logger:          logger,
	})
	request := acpLargeChatBody()
	resp, _ := h.chat(request, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if forwarded := waitBody(t, bodies); string(forwarded) != request {
		t.Fatal("blank session must pass the original body through untouched")
	}
	if loads, saves := store.counts(); loads != 0 || saves != 0 {
		t.Fatalf("blank session touched the store: loads=%d saves=%d", loads, saves)
	}
	if logger.hasMessage("acp_shadow") || logger.hasMessage("acp_active") {
		t.Fatal("blank session emitted an acp log record")
	}
}

func TestACPStoreErrorFailsOpen(t *testing.T) {
	t.Parallel()

	store := newACPSpyStore()
	store.loadErr = errors.New("database unavailable")
	bodies := make(chan []byte, 1)
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, acpTinyWindowOverrides()),
		acpStore:        store,
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
		logger:          logger,
	})
	request := acpLargeChatBody()
	resp, _ := h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fail-open)", resp.StatusCode)
	}
	if forwarded := waitBody(t, bodies); string(forwarded) != request {
		t.Fatal("store error must forward the original body untouched")
	}
	if loads, saves := store.counts(); loads != 1 || saves != 0 {
		t.Fatalf("loads/saves = %d/%d, want 1/0", loads, saves)
	}
	if !logger.hasMessage("acp state load failed") {
		t.Fatal("store error was not logged")
	}
	records := logger.fieldsForMessage("acp state load failed")
	if len(records) == 0 || records[0].ErrorCode != "acp_store_load_failed" || records[0].Status != "fail_open" {
		t.Fatalf("unexpected store-error log fields: %+v", records)
	}
}

func TestACPBypassesLegacyContextCompression(t *testing.T) {
	t.Parallel()

	request := chatCompressionBody(false)

	// Control: the legacy engine rewrites the body (it injects the hidden
	// compression tools) when acp is off.
	controlBodies := make(chan []byte, 1)
	control := newHarness(t, harnessOptions{
		contextConfig:   compressionEngineConfig(),
		upstreamHandler: captureUpstream(upstreamMock(), controlBodies),
	})
	resp, _ := control.chat(request, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("control status = %d", resp.StatusCode)
	}
	controlBody := string(waitBody(t, controlBodies))
	if controlBody == request {
		t.Fatal("control run did not exercise the legacy compression engine")
	}
	if !strings.Contains(controlBody, `"compress"`) {
		t.Fatalf("control body does not advertise the compression tool: %s", controlBody)
	}

	// With acp active for the request, the same body must reach the upstream
	// byte-for-byte: the legacy preflight/nudge lanes are bypassed.
	acpBodies := make(chan []byte, 1)
	store := newACPSpyStore()
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, nil),
		acpStore:        store,
		contextConfig:   compressionEngineConfig(),
		upstreamHandler: captureUpstream(upstreamMock(), acpBodies),
	})
	resp, _ = h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	forwarded := string(waitBody(t, acpBodies))
	if strings.Contains(forwarded, "Context compression") {
		t.Fatalf("acp active did not bypass the legacy engine: %s", forwarded)
	}
	if !strings.Contains(forwarded, "<acp") {
		t.Fatalf("acp active did not run its own transform: %s", forwarded)
	}
	if loads, _ := store.counts(); loads != 1 {
		t.Fatalf("acp active Load calls = %d, want 1", loads)
	}
}

func TestACPAllProtocolsShadowPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		path     string
		body     string
		protocol acp.RelayProtocol
	}{
		{
			name:     "chat completions",
			path:     "/v1/chat/completions",
			body:     `{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`,
			protocol: acp.RelayProtocolOpenAI,
		},
		{
			name:     "anthropic messages",
			path:     "/v1/messages",
			body:     `{"model":"placeholder-chat","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`,
			protocol: acp.RelayProtocolAnthropic,
		},
		{
			name:     "responses",
			path:     "/v1/responses",
			body:     `{"model":"placeholder-chat","max_output_tokens":64,"input":[{"role":"user","content":"hello"}]}`,
			protocol: acp.RelayProtocolResponses,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bodies := make(chan []byte, 1)
			logger := &memoryLogCapture{}
			store := newACPSpyStore()
			h := newHarness(t, harnessOptions{
				mutateConfig:    enableACP(true, nil),
				acpStore:        store,
				upstreamHandler: captureUpstream(upstreamMock(), bodies),
				logger:          logger,
			})
			resp, _ := h.postJSON(tc.path, tc.body, map[string]string{"X-Roost-Session": acpTestSession})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}
			if forwarded := waitBody(t, bodies); string(forwarded) != tc.body {
				t.Fatalf("shadow changed the %s body", tc.name)
			}
			records := logger.fieldsForMessage("acp_shadow")
			if len(records) != 1 {
				t.Fatalf("%s acp_shadow records = %d, want 1", tc.name, len(records))
			}
			if records[0].ACPProtocol != string(tc.protocol) {
				t.Fatalf("%s protocol = %q, want %q", tc.name, records[0].ACPProtocol, tc.protocol)
			}
			if loads, saves := store.counts(); loads != 1 || saves != 0 {
				t.Fatalf("%s loads/saves = %d/%d, want 1/0", tc.name, loads, saves)
			}
		})
	}
}

func TestACPActiveStoreSaveErrorFailsOpen(t *testing.T) {
	t.Parallel()

	store := newACPSpyStore()
	store.saveErr = errors.New("write failed")
	bodies := make(chan []byte, 1)
	logger := &memoryLogCapture{}
	h := newHarness(t, harnessOptions{
		mutateConfig:    enableACP(false, acpTinyWindowOverrides()),
		acpStore:        store,
		upstreamHandler: captureUpstream(upstreamMock(), bodies),
		logger:          logger,
	})
	request := acpLargeChatBody()
	resp, _ := h.chat(request, map[string]string{"X-Roost-Session": acpTestSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (fail-open)", resp.StatusCode)
	}
	forwarded := string(waitBody(t, bodies))
	if forwarded == request {
		t.Fatal("active acp should still forward the transformed body after a save error")
	}
	if loads, saves := store.counts(); loads != 1 || saves != 1 {
		t.Fatalf("loads/saves = %d/%d, want 1/1", loads, saves)
	}
	if !logger.hasMessage("acp state save failed") {
		t.Fatal("save error was not logged")
	}
}
