package service

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// These errors describe the upstream account and must not be attributed to the client request.
var accountLevelUpstreamErrorKeywords = []string{
	"organization has been disabled",
	"credit balance",
	"identity verification",
}

// IsClientPassthroughUpstreamError identifies errors eligible for client-request attribution in Ops.
func IsClientPassthroughUpstreamError(statusCode int, body []byte) bool {
	if statusCode < 400 || statusCode == 401 || statusCode == 403 {
		return false
	}
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return false
	}
	errType := strings.TrimSpace(gjson.GetBytes(body, "error.type").String())
	msg := strings.TrimSpace(gjson.GetBytes(body, "error.message").String())
	if errType == "" || msg == "" {
		return false
	}
	switch errType {
	case "authentication_error", "permission_error", "billing_error":
		return false
	}
	if isClaudeCodeCredentialScopeError(msg) {
		return false
	}
	lower := strings.ToLower(msg)
	for _, kw := range accountLevelUpstreamErrorKeywords {
		if strings.Contains(lower, kw) {
			return false
		}
	}
	return true
}

func preserveAnthropicHTTPError(account *Account, status int) bool {
	return account.Platform == PlatformAnthropic && (status == http.StatusBadRequest || status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable)
}

// WriteAnthropicUpstreamError preserves the terminal upstream HTTP error. After
// a streaming response has started, deliver the error in an Anthropic SSE frame.
func WriteAnthropicUpstreamError(c *gin.Context, status int, body []byte, streamStarted bool) {
	markOpsClientRequestUpstreamError(c, status, body)
	if !streamStarted {
		contentType := "application/json"
		if !gjson.ValidBytes(body) {
			contentType = "text/plain; charset=utf-8"
		}
		if !c.Writer.Written() {
			c.Header("Content-Type", contentType)
		}
		c.Data(status, contentType, body)
		return
	}
	errType := gjson.GetBytes(body, "error.type").String()
	if errType == "" {
		errType = "upstream_error"
	}
	message := extractUpstreamErrorMessage(body)
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" {
		message = http.StatusText(status)
	}
	message = sanitizeUpstreamErrorMessage(message)
	MarkOpsStreamError(c, errType, message, status)
	c.SSEvent("error", gin.H{"type": "error", "error": gin.H{"type": errType, "message": message}})
	c.Writer.Flush()
}

// clientRequestUpstreamErrorTypes 是由请求内容本身决定的上游错误类型：换账号重试结果相同，
// 与号池健康无关。
var clientRequestUpstreamErrorTypes = map[string]struct{}{
	"invalid_request_error": {},
	"request_too_large":     {},
	"not_found_error":       {},
}

// markOpsClientRequestUpstreamError 把由请求内容导致的上游错误（如 thinking 签名非法、参数错误）
// 在 ops 中归因到客户端，而不是上游/号池；账号级错误（余额、组织停用、凭证范围）不受影响。
func markOpsClientRequestUpstreamError(c *gin.Context, statusCode int, body []byte) {
	if c == nil || !IsClientPassthroughUpstreamError(statusCode, body) {
		return
	}
	errType := strings.TrimSpace(gjson.GetBytes(body, "error.type").String())
	if _, ok := clientRequestUpstreamErrorTypes[errType]; !ok {
		return
	}
	MarkOpsRequestScopedError(c, errType)
}
