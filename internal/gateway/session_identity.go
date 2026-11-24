package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
)

// sessionHeaderCandidates are the standard session carriers coding agents send.
// They are tried after the first-party override header. Header lookups are
// case-insensitive; underscore spellings are included because codex-rs and
// opencode use them verbatim.
var sessionHeaderCandidates = []string{
	"Session-Id",
	"Thread-Id",
	"Session_id",
	"X-Session-Id",
	"X-Conversation-Id",
	"X-Opencode-Session",
}

const maxDerivedSessionLength = 200

// deriveSessionIdentity resolves a session id for analytics and cache affinity
// without requiring a Roost-specific header.
//
// Order: explicit override header > standard session headers > body fields
// (prompt_cache_key, session_id, conversation_id, metadata.*, Anthropic
// metadata.user_id). A client-provided id is always used verbatim; when none is
// present the request is left session-less (the content-prefix fallback lives in
// the ACP lane, not here).
func deriveSessionIdentity(r *http.Request, body []byte, explicitHeader string) (string, string) {
	if r != nil && strings.TrimSpace(explicitHeader) != "" {
		if v := strings.TrimSpace(r.Header.Get(explicitHeader)); v != "" {
			return clipSession(v), "header:" + explicitHeader
		}
	}
	if r != nil {
		for _, name := range sessionHeaderCandidates {
			if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
				return clipSession(v), "header:" + name
			}
		}
	}
	var doc map[string]any
	if len(body) > 0 && json.Unmarshal(body, &doc) == nil {
		if v := jsonString(doc, "prompt_cache_key"); v != "" {
			return clipSession(v), "body:prompt_cache_key"
		}
		if v := jsonString(doc, "session_id"); v != "" {
			return clipSession(v), "body:session_id"
		}
		if v := jsonString(doc, "conversation_id"); v != "" {
			return clipSession(v), "body:conversation_id"
		}
		if md, ok := doc["metadata"].(map[string]any); ok {
			if v := jsonString(md, "session_id"); v != "" {
				return clipSession(v), "metadata:session_id"
			}
			if v := jsonString(md, "conversation_id"); v != "" {
				return clipSession(v), "metadata:conversation_id"
			}
			if v := jsonString(md, "user_id"); v != "" {
				if s := sessionFromUserID(v); s != "" {
					return clipSession(s), "metadata:user_id"
				}
			}
		}
	}
	return "", "none"
}

// sessionFromUserID extracts a session id from Anthropic's metadata.user_id.
// Claude Code encodes it as user_<hash>_account_<id>_session_<uuid>; some clients
// send a JSON object instead. A plain end-user id carries no session signal and
// is deliberately not used.
func sessionFromUserID(v string) string {
	// Some clients send a JSON object instead of the Claude Code user_... string;
	// parse it first so the "session_id" key is not mistaken for the
	// "..._session_<id>" suffix form.
	if strings.HasPrefix(strings.TrimSpace(v), "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(v), &obj) == nil {
			if s := jsonString(obj, "session_id"); s != "" {
				return s
			}
		}
	}
	if i := strings.LastIndex(v, "session_"); i >= 0 {
		if s := strings.TrimSpace(v[i+len("session_"):]); len(s) >= 8 {
			return s
		}
	}
	var obj map[string]any
	if json.Unmarshal([]byte(v), &obj) == nil {
		if s := jsonString(obj, "session_id"); s != "" {
			return s
		}
	}
	return ""
}

func jsonString(doc map[string]any, key string) string {
	if v, ok := doc[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func clipSession(v string) string {
	if len(v) > maxDerivedSessionLength {
		return v[:maxDerivedSessionLength]
	}
	return v
}
