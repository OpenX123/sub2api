//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGatewayService_AnthropicConversationOrgMismatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const mismatch = "This conversation can't be continued in this organization. Sign in to the other organization where it was used, use that organization's API key, or start a new conversation. If you've set an API key or token, it can override your sign-in."

	const payload = `{"type":"error","error":{"type":"permission_error","message":"` + mismatch + `"}}`
	const event = "event: error\ndata: " + payload + "\n\n"
	for _, endpoint := range []string{"oauth", "api_key_passthrough", "chat_completions", "responses"} {
		for _, tc := range []struct {
			name        string
			status      int
			body        string
			afterOutput bool
			buffered    bool
		}{
			{name: "http_403", status: http.StatusForbidden, body: payload},
			{name: "sse_before_output", status: http.StatusOK, body: event},
			{name: "sse_after_output", status: http.StatusOK, body: anthropicStreamTruncatedBeforeMessageDelta() + event, afterOutput: true},
			{name: "buffered_sse", status: http.StatusOK, body: event, buffered: true},
		} {
			// 只有兼容路径会将上游 SSE 聚合为非流式响应。
			if tc.buffered && endpoint != "chat_completions" && endpoint != "responses" {
				continue
			}
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				resp := newJSONResponse(tc.status, tc.body)
				resp.Header.Set("Content-Type", "application/json")
				if tc.status == http.StatusOK {
					resp.Header.Set("Content-Type", "text/event-stream")
				}
				rec, repo, blocker, err := forwardAnthropicOrgError(t, endpoint, resp, tc.buffered)
				require.Error(t, err)
				var failover *UpstreamFailoverError
				require.NotErrorAs(t, err, &failover)
				require.Zero(t, repo.setErrorCalls)
				require.Zero(t, repo.tempCalls)
				require.Zero(t, repo.rateLimitedCalls)
				require.Empty(t, blocker.accounts)

				// 已开始的流沿用原协议，不能再追加第二个错误或切换到 JSON。
				if tc.afterOutput || (endpoint == "api_key_passthrough" && tc.status == http.StatusOK) {
					require.Equal(t, http.StatusOK, rec.Code)
					require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
					if tc.afterOutput {
						require.Contains(t, rec.Body.String(), "second")
					}
					if marker, ok := compatStreamFailureMarkers[endpoint]; ok {
						require.Equal(t, 1, strings.Count(rec.Body.String(), marker))
						require.NotContains(t, rec.Body.String(), compatStreamTerminalMarkers[endpoint])
					} else {
						require.Equal(t, 1, strings.Count(strings.ReplaceAll(rec.Body.String(), "event: ", "event:"), "event:error"))
						require.Contains(t, rec.Body.String(), "permission_error")
					}
					return
				}

				require.Equal(t, http.StatusForbidden, rec.Code)
				require.NotEmpty(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String())
				errorKey := "error.type"
				if endpoint == "responses" {
					errorKey = "error.code"
				}
				require.Equal(t, "permission_error", gjson.GetBytes(rec.Body.Bytes(), errorKey).String())
			})
		}
	}

	for _, endpoint := range []string{"count_tokens", "count_tokens_passthrough"} {
		t.Run(endpoint, func(t *testing.T) {
			rec, repo, blocker, err := forwardAnthropicOrgError(t, endpoint, newJSONResponse(http.StatusForbidden, payload), false)
			require.Error(t, err)
			require.Zero(t, repo.setErrorCalls)
			require.Empty(t, blocker.accounts)
			require.Equal(t, http.StatusForbidden, rec.Code)
			require.Contains(t, rec.Body.String(), "start a new conversation")
		})
	}

	t.Run("account_test", func(t *testing.T) {
		repo := &rateLimitAccountRepoStub{}
		upstream := &anthropicHTTPUpstreamRecorder{resp: newJSONResponse(http.StatusForbidden, payload)}
		svc := &AccountTestService{cfg: &config.Config{}, httpUpstream: upstream, accountRepo: repo}
		c, _ := newTestContext()
		require.Error(t, svc.testClaudeAccountConnection(c, newAnthropicOAuthAccountForPartialUsageTest(), "claude-sonnet-5-6"))
		require.NotNil(t, upstream.lastReq)
		require.Zero(t, repo.setErrorCalls)
	})

	t.Run("account_policy", func(t *testing.T) {
		repo := &rateLimitAccountRepoStub{}
		limits := NewRateLimitService(repo, nil, &config.Config{}, nil, nil)
		account := newAnthropicOAuthAccountForPartialUsageTest()
		require.False(t, limits.HandleUpstreamError(context.Background(), account, http.StatusForbidden, nil, []byte(payload)))
		require.Zero(t, repo.setErrorCalls)
		require.Zero(t, repo.tempCalls)
		require.False(t, isAnthropicConversationOrgMismatch(account, http.StatusUnauthorized, []byte(payload)))
		account.Platform = PlatformOpenAI
		require.False(t, isAnthropicConversationOrgMismatch(account, http.StatusForbidden, []byte(payload)))
	})

	t.Run("ordinary_403", func(t *testing.T) {
		resp := newJSONResponse(http.StatusForbidden, `{"type":"error","error":{"type":"permission_error","message":"Your organization does not have access to this API key."}}`)
		resp.Header.Set("Content-Type", "application/json")
		_, repo, blocker, err := forwardAnthropicOrgError(t, "api_key_passthrough", resp, false)
		var failover *UpstreamFailoverError
		require.ErrorAs(t, err, &failover)
		require.True(t, failover.ShouldRetryNextAccount())
		require.Equal(t, 1, repo.setErrorCalls)
		require.Len(t, blocker.accounts, 1)
	})
}

func forwardAnthropicOrgError(t *testing.T, endpoint string, resp *http.Response, buffered bool) (*httptest.ResponseRecorder, *rateLimitAccountRepoStub, *runtimeBlockRecorder, error) {
	t.Helper()
	account := newAnthropicOAuthAccountForPartialUsageTest()
	path := "/v1/messages"
	body := `{"model":"claude-sonnet-4-6","stream":true,"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"continue"}]}`
	switch endpoint {
	case "api_key_passthrough", "count_tokens_passthrough":
		account = newAnthropicAPIKeyAccountForTest()
	case "chat_completions":
		path = "/v1/chat/completions"
	case "responses":
		path = "/v1/responses"
		body = `{"model":"claude-sonnet-4-6","input":"continue","stream":true}`
	}
	if strings.HasPrefix(endpoint, "count_tokens") {
		path = "/v1/messages/count_tokens"
	}
	if buffered {
		body = strings.Replace(body, `"stream":true`, `"stream":false`, 1)
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	upstream := &queuedHTTPUpstream{responses: []*http.Response{resp}}
	cfg := &config.Config{}
	repo := &rateLimitAccountRepoStub{}
	blocker := &runtimeBlockRecorder{}
	limits := NewRateLimitService(repo, nil, cfg, nil, nil)
	limits.SetAccountRuntimeBlocker(blocker)
	svc := &GatewayService{
		cfg: cfg, httpUpstream: upstream, rateLimitService: limits,
		responseHeaderFilter: compileResponseHeaderFilter(cfg), deferredService: &DeferredService{},
	}

	ctx := context.Background()
	var err error
	var result *ForwardResult
	switch endpoint {
	case "chat_completions":
		result, err = svc.ForwardAsChatCompletions(ctx, c, account, []byte(body), nil)
	case "responses":
		result, err = svc.ForwardAsResponses(ctx, c, account, []byte(body), nil)
	default:
		parsed, parseErr := ParseGatewayRequest(NewRequestBodyRef([]byte(body)), PlatformAnthropic)
		require.NoError(t, parseErr)
		if path == "/v1/messages/count_tokens" {
			err = svc.ForwardCountTokens(ctx, c, account, parsed)
		} else {
			result, err = svc.Forward(ctx, c, account, parsed)
		}
	}
	if strings.Contains(rec.Body.String(), "second") {
		require.NotNil(t, result)
		require.Positive(t, result.Usage.InputTokens)
	}
	require.Len(t, upstream.requests, 1)
	return rec, repo, blocker, err
}
