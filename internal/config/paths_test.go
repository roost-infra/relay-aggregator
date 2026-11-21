package config

import (
	"strings"
	"testing"
)

func TestUpstreamEndpointPathDefaults(t *testing.T) {
	t.Parallel()
	var upstream UpstreamConfig
	cases := []struct {
		protocol Protocol
		want     string
	}{
		{ProtocolChat, DefaultUpstreamChatPath},
		{"", DefaultUpstreamChatPath},
		{ProtocolMessages, DefaultUpstreamMessagesPath},
		{ProtocolResponses, DefaultUpstreamResponsesPath},
	}
	for _, tc := range cases {
		if got := upstream.EndpointPath(tc.protocol); got != tc.want {
			t.Errorf("EndpointPath(%q) = %q, want %q", tc.protocol, got, tc.want)
		}
	}
	if got := upstream.CountTokensPath(); got != DefaultUpstreamCountTokensPath {
		t.Errorf("CountTokensPath() = %q, want %q", got, DefaultUpstreamCountTokensPath)
	}
}

func TestParseAppliesUpstreamPathDefaults(t *testing.T) {
	t.Parallel()
	cfg := mustParse(t, minimalValidYAML)
	for i, upstream := range cfg.Upstreams {
		if upstream.Paths.Chat != DefaultUpstreamChatPath {
			t.Errorf("upstreams[%d].paths.chat = %q, want %q", i, upstream.Paths.Chat, DefaultUpstreamChatPath)
		}
		if upstream.Paths.Messages != DefaultUpstreamMessagesPath {
			t.Errorf("upstreams[%d].paths.messages = %q, want %q", i, upstream.Paths.Messages, DefaultUpstreamMessagesPath)
		}
		if upstream.Paths.Responses != DefaultUpstreamResponsesPath {
			t.Errorf("upstreams[%d].paths.responses = %q, want %q", i, upstream.Paths.Responses, DefaultUpstreamResponsesPath)
		}
		if upstream.Paths.CountTokens != DefaultUpstreamCountTokensPath {
			t.Errorf("upstreams[%d].paths.count_tokens = %q, want %q", i, upstream.Paths.CountTokens, DefaultUpstreamCountTokensPath)
		}
	}
}

func TestParseUpstreamPaths(t *testing.T) {
	t.Parallel()
	custom := replaceOnce(t, minimalValidYAML,
		`    secret_ref: "secret://placeholder/upstream-a"`,
		`    secret_ref: "secret://placeholder/upstream-a"
    paths:
      chat: "/custom/chat"
      messages: "/custom/messages"
      responses: "/custom/responses"
      count_tokens: "/custom/count-tokens"`)
	cfg := mustParse(t, custom)
	upstream := cfg.Upstreams[0]
	if got := upstream.EndpointPath(ProtocolChat); got != "/custom/chat" {
		t.Errorf("chat path = %q", got)
	}
	if got := upstream.EndpointPath(ProtocolMessages); got != "/custom/messages" {
		t.Errorf("messages path = %q", got)
	}
	if got := upstream.EndpointPath(ProtocolResponses); got != "/custom/responses" {
		t.Errorf("responses path = %q", got)
	}
	if got := upstream.CountTokensPath(); got != "/custom/count-tokens" {
		t.Errorf("count_tokens path = %q", got)
	}
	// The second upstream did not configure paths and keeps every default.
	second := cfg.Upstreams[1]
	if got := second.EndpointPath(ProtocolMessages); got != DefaultUpstreamMessagesPath {
		t.Errorf("defaulted messages path = %q, want %q", got, DefaultUpstreamMessagesPath)
	}
}

func TestValidateUpstreamPaths(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		path string
	}{
		{"missing leading slash", `messages: "v1/messages"`},
		{"protocol relative", `messages: "//host/v1/messages"`},
		{"query string", `messages: "/v1/messages?beta=1"`},
		{"fragment", `messages: "/v1/messages#frag"`},
		{"whitespace", `messages: "/v1/messages v2"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			document := replaceOnce(t, minimalValidYAML,
				`    secret_ref: "secret://placeholder/upstream-a"`,
				"    secret_ref: \"secret://placeholder/upstream-a\"\n    paths:\n      "+tc.path)
			_, err := Parse([]byte(document))
			if err == nil {
				t.Fatalf("Parse() accepted invalid paths.%s", tc.path)
			}
			if !strings.Contains(err.Error(), "upstreams[0].paths") {
				t.Fatalf("Parse() error = %q, want it to mention upstreams[0].paths", err)
			}
		})
	}
}

func TestRoostConfigDeclaresNativePaths(t *testing.T) {
	t.Parallel()
	cfg, err := LoadFile(roostConfigPath)
	if err != nil {
		t.Fatalf("LoadFile(%q) error = %v", roostConfigPath, err)
	}
	if len(cfg.Upstreams) == 0 {
		t.Fatal("roost config has no upstreams")
	}
	upstream := cfg.Upstreams[0]
	for protocol, want := range map[Protocol]string{
		ProtocolChat:      DefaultUpstreamChatPath,
		ProtocolMessages:  DefaultUpstreamMessagesPath,
		ProtocolResponses: DefaultUpstreamResponsesPath,
	} {
		if got := upstream.EndpointPath(protocol); got != want {
			t.Errorf("roost %s path = %q, want %q", protocol, got, want)
		}
	}
	if got := upstream.CountTokensPath(); got != DefaultUpstreamCountTokensPath {
		t.Errorf("roost count_tokens path = %q, want %q", got, DefaultUpstreamCountTokensPath)
	}
}
