package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

func memoryOnlyStack(t *testing.T) *stack {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	client, err := memory.NewClient(memory.ClientConfig{
		MCPURL:          server.URL,
		RetrieveTimeout: time.Second,
		WriteTimeout:    time.Second,
	}, memory.WithTokenSource(memory.StaticTokenSource{TokenValue: "cm_test"}))
	if err != nil {
		t.Fatalf("memory.NewClient: %v", err)
	}
	return &stack{memoryClient: client}
}

func modelDecidedMemoryConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Memory.Enabled = true
	cfg.Memory.Mode = config.MemoryModeModelDecided
	cfg.Memory.RequireSession = true
	return cfg
}

func TestInitToolsRegistersMemoryProviderWithoutAnyOtherProvider(t *testing.T) {
	cfg := modelDecidedMemoryConfig()
	s := memoryOnlyStack(t)
	s.initTools(context.Background(), cfg, observability.NewNopLogger())
	if s.tools == nil || !s.tools.Enabled() {
		t.Fatal("memory-only registry was not built")
	}
	names := s.tools.ToolNames()
	want := memory.ToolNames()
	if len(names) != len(want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("tools = %v, want %v", names, want)
		}
		if !s.tools.IsFree(names[i]) {
			t.Fatalf("memory tool %q is not free", names[i])
		}
	}
}

func TestInitToolsKeepsMemoryWhenDeepSeekProviderIsUnavailable(t *testing.T) {
	cfg := modelDecidedMemoryConfig()
	// Missing secret ref makes the DeepSeek provider unavailable. The memory
	// provider must still be registered; startup must not bail out.
	cfg.Tools.Enabled = true
	cfg.Tools.Providers.DeepSeek.SecretRef = ""
	s := memoryOnlyStack(t)
	s.initTools(context.Background(), cfg, observability.NewNopLogger())
	if s.tools == nil || !s.tools.Enabled() {
		t.Fatal("memory provider was lost when DeepSeek was unavailable")
	}
	if _, ok := s.tools.ProviderFor(memory.ToolMemorySearch); !ok {
		t.Fatal("memory_search is not registered")
	}
}

func TestInitToolsSkipsMemoryProviderInAutoMode(t *testing.T) {
	cfg := &config.Config{}
	cfg.Memory.Enabled = true
	cfg.Memory.Mode = config.MemoryModeAuto
	cfg.Memory.RequireSession = false
	s := memoryOnlyStack(t)
	s.initTools(context.Background(), cfg, observability.NewNopLogger())
	if s.tools != nil {
		t.Fatalf("auto mode built a memory tool registry: %v", s.tools.ToolNames())
	}
}
