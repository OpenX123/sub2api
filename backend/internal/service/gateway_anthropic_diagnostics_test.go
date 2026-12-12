package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestForwardAnthropicDiagnosticHeaders(t *testing.T) {
	for _, account := range []*Account{
		{ID: 402, Platform: PlatformAnthropic, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "tok"}, Concurrency: 1, Status: StatusActive, Schedulable: true},
		newAnthropicAPIKeyAccountForTest(),
	} {
		for _, tc := range []struct {
			name          string
			status        int
			payload       string
			count, stream bool
		}{
			{"message", 200, `{"type":"message","usage":{"input_tokens":1}}`, false, false},
			{"stream", 200, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", false, true},
			{"count", 200, `{"input_tokens":1}`, true, false},
			{"message-error", 400, `{"error":{"type":"invalid_request_error","message":"bad input"}}`, false, false},
			{"count-error", 400, `{"error":{"type":"invalid_request_error","message":"bad input"}}`, true, false},
		} {
			t.Run(account.Type+"/"+tc.name, func(t *testing.T) {
				path := "/v1/messages"
				if tc.count {
					path += "/count_tokens"
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, path, nil)
				req := `{"model":"claude-sonnet-4-6","max_tokens":64,"messages":[{"role":"user","content":"hi"}]`
				if tc.stream {
					req += `,"stream":true`
				}
				parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(req+"}")), PlatformAnthropic)
				require.NoError(t, err)
				resp := &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.payload)), Header: http.Header{
					"Request-Id":                             {"req_test"},
					"Anthropic-Ratelimit-Requests-Remaining": {"9"},
					"Anthropic-Ratelimit-Blocked":            {"secret"},
					"Set-Cookie":                             {"private"},
				}}
				svc := &GatewayService{
					cfg:                  &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
					responseHeaderFilter: responseheaders.CompileHeaderFilter(config.ResponseHeaderConfig{Enabled: true, ForceRemove: []string{"anthropic-ratelimit-blocked"}}),
					httpUpstream:         &anthropicHTTPUpstreamRecorder{resp: resp},
					rateLimitService:     &RateLimitService{}, deferredService: &DeferredService{},
				}
				if tc.count {
					err = svc.ForwardCountTokens(context.Background(), c, account, parsed)
				} else {
					_, err = svc.Forward(context.Background(), c, account, parsed)
				}
				if tc.status >= 400 {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, tc.status, rec.Code)
				got := rec.Result().Header
				require.Equal(t, []string{"req_test"}, got.Values("request-id"))
				require.Equal(t, []string{"9"}, got.Values("anthropic-ratelimit-requests-remaining"))
				require.Empty(t, got.Values("anthropic-ratelimit-blocked"))
				require.Empty(t, got.Values("set-cookie"))
			})
		}
	}
}

func forwardAnthropicEmptyStream(t *testing.T, body io.ReadCloser) (http.Header, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef([]byte(`{"model":"claude-sonnet-4-6","stream":true,"messages":[{"role":"user","content":"hi"}]}`)), PlatformAnthropic)
	require.NoError(t, err)
	account := &Account{ID: 402, Platform: PlatformAnthropic, Type: AccountTypeSetupToken, Credentials: map[string]any{"access_token": "tok"}, Concurrency: 1, Status: StatusActive, Schedulable: true}
	resp := &http.Response{StatusCode: 200, Body: body, Header: http.Header{"Request-Id": {"first"}, "Anthropic-Ratelimit-Test": {"first"}}}
	svc := &GatewayService{
		cfg:                  &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}},
		responseHeaderFilter: responseheaders.CompileHeaderFilter(config.ResponseHeaderConfig{Enabled: true, AdditionalAllowed: []string{"request-id"}}),
		httpUpstream:         &anthropicHTTPUpstreamRecorder{resp: resp},
		rateLimitService:     &RateLimitService{}, deferredService: &DeferredService{},
	}
	_, err = svc.Forward(context.Background(), c, account, parsed)
	require.False(t, c.Writer.Written())
	return rec.Header(), err
}

func TestAnthropicDiagnosticHeadersBeforeStreamFailover(t *testing.T) {
	headers, err := forwardAnthropicEmptyStream(t, &streamReadCloser{err: io.ErrUnexpectedEOF})
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Empty(t, headers.Values("Request-Id"))
	require.Empty(t, headers.Values("Anthropic-Ratelimit-Test"))
	require.Equal(t, "first", failover.ResponseHeaders.Get("Request-Id"))
}

func TestAnthropicDiagnosticHeadersOnEmptyStream(t *testing.T) {
	headers, err := forwardAnthropicEmptyStream(t, http.NoBody)
	require.ErrorContains(t, err, "missing terminal event")
	var failover *UpstreamFailoverError
	require.NotErrorAs(t, err, &failover)
	require.Equal(t, []string{"first"}, headers.Values("Request-Id"))
	require.Equal(t, []string{"first"}, headers.Values("Anthropic-Ratelimit-Test"))
	require.Empty(t, headers.Values("Content-Type"))
}
