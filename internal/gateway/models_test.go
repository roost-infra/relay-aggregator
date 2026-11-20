package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

func TestModelsListsConfiguredPublicNames(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{PublicName: "claude-haiku-5-5"}, {PublicName: "deepseek-v4-pro"}}}
	h := &Handler{deps: Deps{Config: cfg}}
	rec := httptest.NewRecorder()
	h.handleModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var got modelList
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Object != "list" || len(got.Data) != 2 || got.Data[0].ID != "claude-haiku-5-5" || got.Data[0].Object != "model" {
		t.Fatalf("unexpected list: %+v", got)
	}
}

func TestModelsSingleAndUnknown(t *testing.T) {
	cfg := &config.Config{Models: []config.ModelConfig{{PublicName: "m1"}}}
	h := &Handler{deps: Deps{Config: cfg}}

	req := httptest.NewRequest(http.MethodGet, "/v1/models/m1", nil)
	req.SetPathValue("model", "m1")
	rec := httptest.NewRecorder()
	h.handleModel(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("known model status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/models/nope", nil)
	req.SetPathValue("model", "nope")
	rec = httptest.NewRecorder()
	h.handleModel(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown model status = %d", rec.Code)
	}
}
