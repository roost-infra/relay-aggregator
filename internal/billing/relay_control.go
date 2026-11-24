package billing

import (
	"context"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/serviceauth"
)

type RelayPreferences struct {
	CompressionEnabled *bool `json:"compression_enabled"`
	CompressionPercent *int  `json:"compression_percent"`
	MemoryEnabled      *bool `json:"memory_enabled"`
}

type RelayPreferenceSet struct {
	Effective    RelayPreferences `json:"effective"`
	UserRevision int64            `json:"user_revision"`
	OrgRevision  int64            `json:"org_revision"`
}

type PersonalMemoryCall struct {
	OrgID        string `json:"org_id"`
	UserID       string `json:"user_id"`
	RequestID    string `json:"request_id"`
	Action       string `json:"action"`
	Text         string `json:"text,omitempty"`
	UserRevision int64  `json:"user_revision"`
	OrgRevision  int64  `json:"org_revision"`
}

type PersonalMemory struct {
	Body string `json:"body"`
}

func (c *HTTPPlatformClient) RelayPreferences(ctx context.Context, org, user string) (RelayPreferenceSet, error) {
	var result RelayPreferenceSet
	err := c.relayControl(ctx, "/v1/relay/preferences", map[string]string{"org_id": org, "user_id": user}, &result)
	return result, err
}

func (c *HTTPPlatformClient) PersonalMemory(ctx context.Context, call PersonalMemoryCall) ([]PersonalMemory, error) {
	var result []PersonalMemory
	err := c.relayControl(ctx, "/v1/relay/memory", call, &result)
	return result, err
}

func (c *HTTPPlatformClient) relayControl(ctx context.Context, path string, input, output any) error {
	endpoint, err := c.endpoint(path, nil)
	if err != nil {
		return err
	}
	status, data, err := c.callWithAuth(ctx, http.MethodPost, endpoint, c.authTimeout, input, func(request *http.Request, body []byte) error {
		nonce, err := serviceauth.Nonce()
		if err != nil {
			return err
		}
		serviceauth.Sign(request, body, c.serviceName, c.serviceToken, request.URL.RequestURI(), nonce, time.Now())
		return nil
	})
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return classifyPlatformStatus(status, data)
	}
	if err = decodePlatformResponse(data, output); err != nil {
		return invalidPlatformResult("invalid relay control response")
	}
	return nil
}
