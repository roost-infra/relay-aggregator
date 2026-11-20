package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// chatCompletionRequest is the subset of the OpenAI chat completion request the
// gateway inspects. The full body is forwarded upstream unchanged.
type chatCompletionRequest struct {
	Model               string        `json:"model"`
	Stream              bool          `json:"stream"`
	MaxTokens           *int64        `json:"max_tokens"`
	MaxCompletionTokens *int64        `json:"max_completion_tokens"`
	Messages            []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// readRequestBody reads the request body with a hard size limit. It is shared
// by every downstream protocol.
func readRequestBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, *apiError) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, &apiError{status: http.StatusRequestEntityTooLarge, code: CodeRequestTooLarge, message: "request body exceeds max_body_bytes"}
		}
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "cannot read request body"}
	}
	return body, nil
}

// parseChatRequest parses and sanity checks the request body.
func parseChatRequest(body []byte) (*chatCompletionRequest, *apiError) {
	var req chatCompletionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "request body is not valid JSON"}
	}
	if strings.TrimSpace(req.Model) == "" {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "model is required"}
	}
	if len(req.Messages) == 0 {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "messages is required"}
	}
	for _, m := range req.Messages {
		if strings.TrimSpace(m.Role) == "" {
			return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "message role is required"}
		}
	}
	return &req, nil
}

// estimateInputTokens is the input-token upper-bound estimator used only for
// reservations. It is deliberately simple and explainable: four bytes per
// token, four tokens of per-message overhead and three tokens of request
// overhead. The provider's usage is the source of truth for charging.
func estimateInputTokens(req *chatCompletionRequest) int64 {
	total := int64(3)
	for _, m := range req.Messages {
		total += 4
		total += (int64(len(m.Content)) + 3) / 4
	}
	return total
}

// bearerToken extracts a Bearer token from the Authorization header.
func bearerToken(header string) (string, *apiError) {
	header = strings.TrimSpace(header)
	if header == "" {
		return "", &apiError{status: http.StatusUnauthorized, code: CodeUnauthorized, message: "missing Authorization header"}
	}
	const prefix = "bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", &apiError{status: http.StatusUnauthorized, code: CodeUnauthorized, message: "Authorization header must use the Bearer scheme"}
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" {
		return "", &apiError{status: http.StatusUnauthorized, code: CodeUnauthorized, message: "empty Bearer token"}
	}
	return token, nil
}
