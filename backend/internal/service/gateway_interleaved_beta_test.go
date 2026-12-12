package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestForwardInterleavedThinkingBeta(t *testing.T) {
	const token = "interleaved-thinking-2025-05-14"
	const body = `{
        "model":"claude-sonnet-4-6","max_tokens":4096,
        "thinking":{"type":"enabled","budget_tokens":1024},
        "tools":[{"name":"lookup","input_schema":{"type":"object","properties":{}}}],
        "messages":[{"role":"user","content":"hi"}]
    }`
	policy, err := json.Marshal(BetaPolicySettings{Rules: []BetaPolicyRule{
		{BetaToken: token, Action: BetaPolicyActionFilter, Scope: BetaPolicyScopeAll},
	}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, accountType, clientBeta string
		inject, filter                bool
		want                          int
	}{
		{name: "oauth default", accountType: AccountTypeOAuth, want: 1},
		{name: "oauth explicit", accountType: AccountTypeOAuth, clientBeta: token, want: 1},
		{name: "oauth filtered", accountType: AccountTypeOAuth, clientBeta: token, filter: true},
		{name: "api key default", accountType: AccountTypeAPIKey},
		{name: "api key explicit", accountType: AccountTypeAPIKey, clientBeta: token, want: 1},
		{name: "api key injected", accountType: AccountTypeAPIKey, inject: true, want: 1},
		{name: "api key filtered", accountType: AccountTypeAPIKey, clientBeta: token, filter: true},
	} {
		for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
			t.Run(tc.name+path, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, path, nil)
				c.Request.Header.Set("User-Agent", "curl/8.0")
				if tc.clientBeta != "" {
					c.Request.Header.Set("anthropic-beta", tc.clientBeta)
				}
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
				require.NoError(t, err)
				account := &Account{
					ID: 403, Platform: PlatformAnthropic, Type: tc.accountType,
					Credentials: map[string]any{"access_token": "tok", "api_key": "key"},
					Status:      StatusActive, Concurrency: 1, Schedulable: true,
				}
				countTokens := path == "/v1/messages/count_tokens"
				resp := `{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`
				if countTokens {
					resp = `{"input_tokens":1}`
				}
				upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(resp)),
				}}
				cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize, InjectBetaForAPIKey: tc.inject}}
				svc := &GatewayService{
					cfg: cfg, responseHeaderFilter: compileResponseHeaderFilter(cfg), httpUpstream: upstream,
					rateLimitService: &RateLimitService{}, deferredService: &DeferredService{},
				}
				if tc.filter {
					svc.settingService = NewSettingService(&gatewayTTLSettingRepo{data: map[string]string{
						SettingKeyBetaPolicySettings: string(policy),
					}}, cfg)
				}
				if countTokens {
					err = svc.ForwardCountTokens(context.Background(), c, account, parsed)
				} else {
					_, err = svc.Forward(context.Background(), c, account, parsed)
				}
				require.NoError(t, err)
				require.NotNil(t, upstream.lastReq)
				require.Equal(t, path, upstream.lastReq.URL.Path)
				require.Equal(t, "enabled", gjson.GetBytes(upstream.lastBody, "thinking.type").String())
				require.True(t, gjson.GetBytes(upstream.lastBody, "tools.0.name").Exists())
				beta := getHeaderRaw(upstream.lastReq.Header, "anthropic-beta")
				occurrences := 0
				for _, part := range strings.Split(beta, ",") {
					if strings.TrimSpace(part) == token {
						occurrences++
					}
				}
				require.Equal(t, tc.want, occurrences, "anthropic-beta=%q", beta)
				if tc.accountType == AccountTypeOAuth {
					require.True(t, containsBetaToken(beta, claude.BetaOAuth))
					if countTokens {
						require.True(t, containsBetaToken(beta, claude.BetaTokenCounting))
					}
				}
			})
		}
	}
}
