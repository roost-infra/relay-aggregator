package gateway

import (
	"encoding/json"
	"fmt"
)

// rewriteTopLevelModel replaces the top-level "model" field in a JSON request
// body while leaving every nested value as a raw message. It is used only when
// an upstream model alias differs from the public model name.
func rewriteTopLevelModel(body []byte, upstreamModel string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, fmt.Errorf("body is not a JSON object: %w", err)
	}
	raw, err := json.Marshal(upstreamModel)
	if err != nil {
		return nil, err
	}
	obj["model"] = raw
	return json.Marshal(obj)
}
