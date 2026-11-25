package gateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
)

type requestControl struct {
	mu       sync.Mutex
	prefs    billing.RelayPreferences
	revision int64
	calls    chan billing.PersonalMemoryCall
}

func (c *requestControl) RelayPreferences(context.Context, string, string) (billing.RelayPreferenceSet, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return billing.RelayPreferenceSet{Effective: c.prefs, UserRevision: c.revision}, nil
}

func (c *requestControl) PersonalMemory(_ context.Context, call billing.PersonalMemoryCall) ([]billing.PersonalMemory, error) {
	c.calls <- call
	if call.Action == "search" {
		return []billing.PersonalMemory{{Body: "memory-test-sentinel"}}, nil
	}
	return nil, nil
}

func (c *requestControl) save(prefs billing.RelayPreferences) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prefs = prefs
	c.revision++
}

func TestRelayControlChangesNextRequest(t *testing.T) {
	control := &requestControl{calls: make(chan billing.PersonalMemoryCall, 12)}
	up := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   preflightGatewayConfig(13000),
		mutateConfig:    enableACP(false, &config.ACPConfigOverrides{}),
		upstreamHandler: up,
		relayControl:    control,
	})
	h.platform.AddKey(testAPIKey, platformmock.Credentials{
		SubjectRef: testSubject, UserID: "owner", BalanceMinor: 100000000, Currency: "CREDIT",
	})
	body := preflightChatBody(false)
	headers := map[string]string{"X-Roost-Session": "control-memory-session"}
	send := func(payload string) {
		t.Helper()
		resp, data := h.postJSON("/v1/chat/completions", payload, headers)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d: %s", resp.StatusCode, data)
		}
	}
	off, on, zero, thirty := false, true, 0, 30
	control.save(billing.RelayPreferences{CompressionEnabled: &off, MemoryEnabled: &off})
	send(body)
	control.save(billing.RelayPreferences{CompressionEnabled: &on, CompressionPercent: &zero, MemoryEnabled: &on})
	// Using the streaming endpoint exercises the response capture as well as the
	// request-side search and the disabled-compression passthrough.
	stream, err := json.Marshal(map[string]any{"model": "placeholder-chat", "max_tokens": 64, "stream": true,
		"messages": []map[string]string{{"role": "user", "content": "What should I remember?"}}})
	if err != nil {
		t.Fatal(err)
	}
	send(string(stream))
	for _, want := range []string{"start", "search", "write"} {
		select {
		case call := <-control.calls:
			if call.Action != want || call.UserID != "owner" || call.UserRevision != 2 {
				t.Fatalf("memory call = %+v; want %s for revision 2", call, want)
			}
			if call.Action == "write" && strings.Contains(call.Text, "memory-test-sentinel") {
				t.Fatal("retrieved memory echoed into a new record")
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing memory action %s", want)
		}
	}
	control.save(billing.RelayPreferences{CompressionEnabled: &on, CompressionPercent: &thirty, MemoryEnabled: &off})
	send(body)
	control.save(billing.RelayPreferences{CompressionEnabled: &off, MemoryEnabled: &off})
	send(body)

	mains := up.requestsOf("main")
	if len(mains) != 4 {
		t.Fatalf("main forwards = %d; want 4", len(mains))
	}
	if mains[0].body != body || !strings.Contains(mains[1].body, "memory-test-sentinel") ||
		strings.Contains(mains[1].body, "Folded span") || mains[3].body != body {
		t.Fatalf("unexpected main forwards: count=%d disabled=%v injected=%v folded_stream=%v disabled_again=%v", len(mains), mains[0].body == body, strings.Contains(mains[1].body, "memory-test-sentinel"), strings.Contains(mains[1].body, "Folded span"), mains[3].body == body)
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 4 {
		t.Fatalf("settlements = %d", len(plans))
	}
	for _, i := range []int{0, 1, 3} {
		if plans[i].Compression != nil || plans[i].CompressionChargeMinor != 0 {
			t.Fatalf("request %d charged for disabled compression: %+v", i, plans[i])
		}
	}
	if len(up.requestsOf("summary")) == 0 || !strings.Contains(mains[2].body, "Folded span") {
		t.Fatalf("30%% target did not use the preflight path: %d summary calls", len(up.requestsOf("summary")))
	}
	if plans[2].Compression == nil || plans[2].CompressionChargeMinor <= 0 {
		t.Fatalf("adopted summary missing accounting: %+v", plans[2])
	}
	assertCompressionContract(t, h, plans[2])
	select {
	case call := <-control.calls:
		t.Fatalf("memory disabled, unexpected call %+v", call)
	default:
	}
}

func TestRelayControlPercent100DoesNotFail(t *testing.T) {
	control := &requestControl{calls: make(chan billing.PersonalMemoryCall, 4)}
	up := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   preflightGatewayConfig(13000),
		mutateConfig:    enableACP(false, &config.ACPConfigOverrides{}),
		upstreamHandler: up,
		relayControl:    control,
	})
	h.platform.AddKey(testAPIKey, platformmock.Credentials{
		SubjectRef: testSubject, UserID: "owner", BalanceMinor: 100000000, Currency: "CREDIT",
	})
	on, off, hundred := true, false, 100
	control.save(billing.RelayPreferences{CompressionEnabled: &on, CompressionPercent: &hundred, MemoryEnabled: &off})
	body := preflightChatBody(false)
	resp, data := h.postJSON("/v1/chat/completions", body, map[string]string{"X-Roost-Session": "control-percent-100"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, data)
	}
	if len(h.recorder.settlePlans()) != 1 {
		t.Fatalf("settlements = %d", len(h.recorder.settlePlans()))
	}
}

func TestRelayControlUnattainableTargetDoesNotCharge(t *testing.T) {
	cfg := preflightGatewayConfig(13000)
	cfg.Preflight.Enabled = false
	control := &requestControl{calls: make(chan billing.PersonalMemoryCall, 4)}
	up := &preflightUpstream{}
	h := newHarness(t, harnessOptions{
		contextConfig:   cfg,
		mutateConfig:    enableACP(false, &config.ACPConfigOverrides{}),
		upstreamHandler: up,
		relayControl:    control,
	})
	h.platform.AddKey(testAPIKey, platformmock.Credentials{
		SubjectRef: testSubject, UserID: "owner", BalanceMinor: 100000000, Currency: "CREDIT",
	})
	on, off, thirty := true, false, 30
	control.save(billing.RelayPreferences{CompressionEnabled: &on, CompressionPercent: &thirty, MemoryEnabled: &off})
	body := preflightChatBody(false)
	resp, data := h.postJSON("/v1/chat/completions", body, map[string]string{"X-Roost-Session": "control-unattainable"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, data)
	}
	mains := up.requestsOf("main")
	if len(mains) != 1 || mains[0].body != body {
		t.Fatalf("unattainable target rewrote the body: %+v", mains)
	}
	if len(up.requestsOf("summary")) != 0 {
		t.Fatalf("summary calls = %d, want 0", len(up.requestsOf("summary")))
	}
	plans := h.recorder.settlePlans()
	if len(plans) != 1 || plans[0].Compression != nil || plans[0].CompressionChargeMinor != 0 {
		t.Fatalf("unattainable target charged compression: %+v", plans)
	}
}
