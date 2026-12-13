package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRewriteSystemKeepsInstructionsAfterClaudeCodeIdentity(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"暗号是什么"}]}`)
	tests := []struct {
		name       string
		system     any
		wantSecret string
	}{
		{"similar prefix", "You are Claude Code, Anthropic's official CLI for ClaudeX BLUE-42", "You are Claude Code, Anthropic's official CLI for ClaudeX BLUE-42"},
		{"ordinary", "暗号是 BLUE-42", "暗号是 BLUE-42"},
		{"next line", "You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK.\n暗号是 BLUE-42", "暗号是 BLUE-42"},
		{"separate blocks with client billing block", []any{
			map[string]any{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.0.abc; cc_entrypoint=cli;"},
			map[string]any{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude."},
			map[string]any{"type": "text", "text": "暗号是 BLUE-42"},
		}, "暗号是 BLUE-42"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := rewriteSystemForNonClaudeCodeWithPromptBlocks(body, tt.system, "", "")
			msgs := gjson.GetBytes(out, "messages").Array()
			require.Len(t, msgs, 3)
			text := msgs[0].Get("content.0.text").String()
			require.Equal(t, "[System Instructions]\n"+tt.wantSecret, text)
			require.NotContains(t, gjson.GetBytes(out, "messages").Raw, "x-anthropic-billing-header")
		})
	}

	// 只有身份句时没有需要保留的内容，不注入消息对。
	out := rewriteSystemForNonClaudeCodeWithPromptBlocks(body, "You are Claude Code, Anthropic's official CLI for Claude.", "", "")
	require.Len(t, gjson.GetBytes(out, "messages").Array(), 1)
}

func TestForwardCountTokensPreservesClientInputOnMimicPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const identity = "You are Claude Code, Anthropic's official CLI for Claude."
	for _, tt := range []struct {
		name, system string
	}{
		{"bare", ""},
		{"ordinary", `"You are a helpful assistant."`},
		{"hello", `"` + identity + ` hello"`},
		{"identity", `"` + identity + `"`},
		{"string with instructions", `"` + identity + `\n暗号是 BLUE-42"`},
		{"cached blocks", `[{"type":"text","text":"` + identity + `","cache_control":{"type":"ephemeral"}},{"type":"text","text":"暗号是 BLUE-42"}]`},
		{"literal OpenCode sentence", `[{"type":"text","text":"` + identity + `"},{"type":"text","text":"You are OpenCode, the best coding agent on the planet."}]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reqBody := `{"model":"claude-sonnet-4-6","max_tokens":64,"top_p":0.5,"messages":[{"role":"user","content":"hi"}]}`
			if tt.system != "" {
				reqBody = reqBody[:len(reqBody)-1] + `,"system":` + tt.system + "}"
			}
			account := &Account{
				ID: 402, Name: "mimic-consistency", Platform: PlatformAnthropic, Type: AccountTypeSetupToken,
				Concurrency: 1, Credentials: map[string]any{"access_token": "tok"}, Status: StatusActive, Schedulable: true,
			}
			cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}

			send := func(path, respBody string, call func(*GatewayService, *gin.Context, *ParsedRequest) error) []byte {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, path, nil)
				c.Request.Header.Set("User-Agent", "curl/8.0")
				c.Request.Header.Set("anthropic-beta", "custom-beta")
				c.Request.Header.Add("anthropic-beta", "mcp-client-2026-09-15,mcp-client-2026-09-15")
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(reqBody)), PlatformAnthropic)
				require.NoError(t, err)
				upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(respBody)),
				}}
				svc := &GatewayService{
					cfg: cfg, responseHeaderFilter: compileResponseHeaderFilter(cfg), httpUpstream: upstream,
					rateLimitService: &RateLimitService{}, deferredService: &DeferredService{},
				}
				require.NoError(t, call(svc, c, parsed))
				beta := getHeaderRaw(upstream.lastReq.Header, "anthropic-beta")
				require.True(t, containsBetaToken(beta, "custom-beta"))
				require.Equal(t, 1, strings.Count(beta, "mcp-client-2026-09-15"))
				return upstream.lastBody
			}

			messagesBody := send("/v1/messages",
				`{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":37,"output_tokens":1}}`,
				func(s *GatewayService, c *gin.Context, p *ParsedRequest) error {
					result, err := s.Forward(context.Background(), c, account, p)
					require.NoError(t, err)
					require.Equal(t, 37, result.Usage.InputTokens)
					return err
				})
			countBody := send("/v1/messages/count_tokens", `{"input_tokens":37}`,
				func(s *GatewayService, c *gin.Context, p *ParsedRequest) error {
					return s.ForwardCountTokens(context.Background(), c, account, p)
				})

			require.Equal(t, tt.system, gjson.GetBytes(countBody, "system").Raw)
			require.JSONEq(t, gjson.Get(reqBody, "messages").Raw, gjson.GetBytes(countBody, "messages").Raw)
			require.False(t, gjson.GetBytes(countBody, "tools").Exists())
			require.False(t, gjson.GetBytes(messagesBody, "temperature").Exists())
			require.Equal(t, 0.5, gjson.GetBytes(messagesBody, "top_p").Float())
			require.True(t, gjson.GetBytes(messagesBody, "system").IsArray())
			if tt.name == "hello" {
				require.Equal(t, "[System Instructions]\nhello", gjson.GetBytes(messagesBody, "messages.0.content.0.text").String())
			}
			if strings.Contains(tt.system, "BLUE-42") {
				require.Equal(t, 1, strings.Count(string(messagesBody), "BLUE-42"))
			}
		})
	}
}

func TestNativeMessagesPreserveSamplingAndSystem(t *testing.T) {
	for _, params := range []string{"", `,"temperature":0`, `,"top_p":0.5`, `,"top_k":10`, `,"temperature":0.2,"top_p":0.7`} {
		body := []byte(`{"model":"claude-sonnet-4-6","messages":[],"system":"You are OpenCode, the best coding agent on the planet."` + params + "}")
		out, _ := normalizeClaudeOAuthRequestBody(body, "claude-sonnet-4-6", claudeOAuthNormalizeOptions{nativeMessages: true})
		for _, key := range []string{"temperature", "top_p", "top_k", "system"} {
			require.Equal(t, gjson.GetBytes(body, key).Raw, gjson.GetBytes(out, key).Raw, "%s %s", params, key)
		}
	}
}

func TestClientAnthropicBetaHeaderCasing(t *testing.T) {
	for _, key := range []string{"Anthropic-Beta", "anthropic-beta", "ANTHROPIC-BETA"} {
		headers := http.Header{key: {"first", "second"}}
		require.Equal(t, "first,second", clientAnthropicBeta(headers))
	}
	require.Empty(t, clientAnthropicBeta(nil))
}

func TestMCPBetaForwardingStreamAndNonStream(t *testing.T) {
	const beta = "mcp-client-2026-09-15"
	for _, stream := range []bool{false, true} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Request.Header.Set("anthropic-beta", beta+",filtered-beta")
		c.Set(betaPolicyFilterSetKey, map[string]struct{}{"filtered-beta": {}})
		account := &Account{ID: 402, Platform: PlatformAnthropic, Type: AccountTypeOAuth}
		body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":8,"mcp_servers":[{"type":"url","url":"https://example.com/mcp","name":"demo"}],"messages":[{"role":"user","content":"hi"}]}`)
		svc := &GatewayService{cfg: &config.Config{}}
		req, _, err := svc.buildUpstreamRequest(context.Background(), c, account, body, "tok", "oauth", "claude-sonnet-4-6", stream, true)
		require.NoError(t, err)
		header := getHeaderRaw(req.Header, "anthropic-beta")
		require.True(t, containsBetaToken(header, beta))
		require.False(t, containsBetaToken(header, "filtered-beta"))
		sent, err := io.ReadAll(req.Body)
		require.NoError(t, err)
		require.JSONEq(t, gjson.GetBytes(body, "mcp_servers").Raw, gjson.GetBytes(sent, "mcp_servers").Raw)
	}
}
