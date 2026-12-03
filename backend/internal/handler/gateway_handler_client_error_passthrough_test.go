package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHandleFailoverExhausted_AnthropicClientErrorPassthroughRaw(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"Unexpected value(s) for the anthropic-beta header. Please consult our documentation at docs.claude.com"}}`)
	h := &GatewayHandler{}
	h.handleFailoverExhausted(c, &service.UpstreamFailoverError{StatusCode: http.StatusBadRequest, ResponseBody: body}, service.PlatformAnthropic, false)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, string(body), w.Body.String())
}

func TestHandleFailoverExhausted_AnthropicClientErrorStreamStartedKeepsOriginalMessage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	_, err := c.Writer.Write([]byte(": ping\n\n"))
	require.NoError(t, err)

	body := []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	h := &GatewayHandler{}
	h.handleFailoverExhausted(c, &service.UpstreamFailoverError{StatusCode: 529, ResponseBody: body}, service.PlatformAnthropic, true)

	assert.Contains(t, w.Body.String(), `"type":"overloaded_error"`)
	assert.Contains(t, w.Body.String(), `"message":"Overloaded"`)
}

func TestHandleFailoverExhausted_AnthropicAuthErrorPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := []byte(`{"type":"error","error":{"type":"authentication_error","message":"OAuth access token has been revoked."}}`)
	h := &GatewayHandler{}
	h.handleFailoverExhausted(c, &service.UpstreamFailoverError{StatusCode: http.StatusUnauthorized, ResponseBody: body}, service.PlatformAnthropic, false)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, string(body), w.Body.String())
}

func TestHandleFailoverExhausted_AnthropicPlain503(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	body := []byte("service temporarily unavailable")
	(&GatewayHandler{}).handleFailoverExhausted(c, &service.UpstreamFailoverError{
		StatusCode: http.StatusServiceUnavailable, ResponseBody: body,
	}, service.PlatformAnthropic, false)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Equal(t, string(body), w.Body.String())
}

func TestAnthropicCompatFailoverReturnsOriginalHTTPError(t *testing.T) {
	h := &GatewayHandler{}
	for _, handle := range []func(*gin.Context, *service.UpstreamFailoverError, bool){h.handleResponsesFailoverExhausted, h.handleCCFailoverExhausted} {
		for _, status := range []int{400, 429, 503} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			body := []byte(`{"type":"error","error":{"message":"original"},"request_id":"req_test"}`)
			handle(c, &service.UpstreamFailoverError{
				AnthropicHTTPError: true,
				StatusCode:         status,
				ResponseBody:       body,
				ResponseHeaders:    http.Header{"Retry-After": {"7"}},
			}, false)
			require.Equal(t, status, w.Code)
			require.Equal(t, body, w.Body.Bytes())
			if status == http.StatusTooManyRequests {
				require.Equal(t, "7", w.Header().Get("Retry-After"))
			}
		}
	}
}
