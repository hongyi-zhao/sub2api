//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// nativeCodexTestHeaders are headers a Codex Responses request carries, apart from the
// transport and credential headers.
var nativeCodexTestHeaders = map[string]string{
	"User-Agent":                             "codex_exec/0.177.4 (Ubuntu 24.4.0; x86_64) xterm-256color",
	"originator":                             "codex_exec",
	"session-id":                             "019b2c4e-0000-7000-8000-000000000001",
	"thread-id":                              "019b2c4e-0000-7000-8000-000000000001",
	"x-client-request-id":                    "019b2c4e-0000-7000-8000-000000000001",
	"x-codex-window-id":                      "019b2c4e-0000-7000-8000-000000000001:0",
	"x-codex-turn-metadata":                  `{"turn_id":"019b2c4e-0000-7000-8000-000000000002"}`,
	"x-codex-beta-features":                  "remote_compaction_v2",
	"x-codex-exclude":                        "true",
	"x-codex-exclude-stream-fields":          "true",
	"x-openai-internal-codex-responses-lite": "true",
	"accept":                                 "text/event-stream",
	"content-type":                           "application/json",
}

const nativeCodexTestBody = `{"model":"gpt-6.3-astra","input":[` +
	`{"type":"additional_tools","id":"at_01a27706-4346-7513-9ab7-a85f09bad7ef","role":"developer","tools":[{"type":"web_search"}]},` +
	`{"type":"message","id":"msg_1","role":"user","content":[{"type":"input_text","text":"hi"}],"internal_chat_message_metadata_passthrough":{"turn":1}},` +
	`{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q"}}],` +
	`"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"max","context":"all_turns"},"store":false,"stream":true,` +
	`"include":["reasoning.encrypted_content"],"prompt_cache_key":"019b2c4e-0000-7000-8000-000000000001","text":{"verbosity":"low"},` +
	`"client_metadata":{"session_id":"019b2c4e-0000-7000-8000-000000000001","x-codex-installation-id":"install-1"}}`

// TestNativeCodexPassthroughForwardsRequestAsSent checks that a native Codex request on
// a passthrough account reaches the upstream as sent: the same body bytes and every
// header except the transport, proxy and credential ones, which the account's replace.
func TestNativeCodexPassthroughForwardsRequestAsSent(t *testing.T) {
	for _, oauth := range []bool{true, false} {
		t.Run(map[bool]string{true: "oauth", false: "apikey"}[oauth], func(t *testing.T) {
			s := newAstraOAuthSetup(t, true)
			if !oauth {
				s.account.Type = AccountTypeAPIKey
				s.account.Credentials = map[string]any{"api_key": "sk-upstream"}
			}
			for name, value := range nativeCodexTestHeaders {
				s.c.Request.Header.Set(name, value)
			}
			dropped := []string{"Authorization", "Cookie", "X-Api-Key", "Proxy-Authorization", "X-Forwarded-For", "X-Real-Ip"}
			for _, name := range dropped {
				s.c.Request.Header.Set(name, "inbound")
			}
			s.upstream.resp = &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(codexCompletedSSE(
					`{"id":"resp_1","model":"gpt-6.3-astra","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))),
			}

			_, err := s.svc.Forward(context.Background(), s.c, s.account, []byte(nativeCodexTestBody))
			require.NoError(t, err)
			require.NotNil(t, s.upstream.lastReq)
			require.Equal(t, nativeCodexTestBody, string(s.upstream.lastBody))
			got := s.upstream.lastReq.Header
			for name, value := range nativeCodexTestHeaders {
				require.Equal(t, value, got.Get(name), name)
			}
			for _, name := range append(dropped[1:], "Version", "Session_id", "Conversation_id") {
				require.Empty(t, got.Get(name), name)
			}
			if oauth {
				require.Equal(t, "Bearer oauth-token", got.Get("Authorization"))
				require.Equal(t, "chatgpt-acc", got.Get("chatgpt-account-id"))
				require.Equal(t, "model=gpt-6.3-astra", got.Get("x-codex-routing-hint"))
			} else {
				require.Equal(t, "Bearer sk-upstream", got.Get("Authorization"))
			}
		})
	}
}
