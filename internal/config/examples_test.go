package config

import (
	"path/filepath"
	"testing"
)

// TestFYTExampleConfigLoads keeps the FYT integration example loadable by the
// same strict validator as every other configuration.
func TestFYTExampleConfigLoads(t *testing.T) {
	t.Parallel()
	cfg, err := LoadFile(filepath.Join("..", "..", "configs", "fyt.example.yaml"))
	if err != nil {
		t.Fatalf("load fyt example: %v", err)
	}
	if len(cfg.Upstreams) != 1 || cfg.Upstreams[0].ID != "fyt" {
		t.Fatalf("upstreams = %+v", cfg.Upstreams)
	}
	if cfg.Upstreams[0].BaseURL != "https://api.fytapi.com/v1" {
		t.Fatalf("base_url = %q", cfg.Upstreams[0].BaseURL)
	}
	if cfg.Upstreams[0].SecretRef != "secret://env/FYT_API_KEY" {
		t.Fatalf("secret_ref = %q", cfg.Upstreams[0].SecretRef)
	}
	if cfg.Storage.Backend != StorageBackendMemory {
		t.Fatalf("storage backend = %q, want memory", cfg.Storage.Backend)
	}
	for _, model := range cfg.Upstreams[0].Models {
		if model.Currency != "USD" {
			t.Fatalf("model %s currency = %q, want USD", model.PublicName, model.Currency)
		}
	}
	if len(cfg.Models) != 4 {
		t.Fatalf("downstream models = %d, want 4", len(cfg.Models))
	}
}
