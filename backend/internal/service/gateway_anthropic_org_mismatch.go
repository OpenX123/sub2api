package service

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const conversationOrgHint = "This conversation can't be continued in this organization. Use the original organization or start a new conversation."

var errConversationOrgMismatch = errors.New("conversation belongs to another organization")

// A conversation is scoped to its original organization. Retrying it on other
// accounts cannot establish ownership and must not affect their health.
func isAnthropicConversationOrgMismatch(account *Account, status int, body []byte) bool {
	if status != http.StatusForbidden || account == nil || !account.IsAnthropic() ||
		(!account.IsOAuth() && account.Type != AccountTypeAPIKey) {
		return false
	}
	return isConversationOrgMessage(extractUpstreamErrorMessage(body))
}

func isConversationOrgMessage(message string) bool {
	const prefix = "this conversation can't be continued in this organization"
	msg := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(message)), "’", "'")
	return msg == prefix || strings.HasPrefix(msg, prefix+".")
}

func isConversationOrgStreamError(raw string) bool {
	body := []byte(raw)
	return anthropicPassthroughStreamErrorStatus(body) == http.StatusForbidden &&
		isConversationOrgMessage(extractUpstreamErrorMessage(body))
}

// readRetryOrFailoverBody is shared by the native and passthrough Messages
// paths. Check the body before either retry policy runs, including when a
// previous request correction produced a 403 on the final attempt.
func (s *GatewayService) readRetryOrFailoverBody(c *gin.Context, account *Account, resp *http.Response) ([]byte, error) {
	body, _ := s.readUpstreamErrorBody(resp)
	_ = resp.Body.Close()
	if isAnthropicConversationOrgMismatch(account, resp.StatusCode, body) {
		s.writeNativeAnthropicDiagnostics(c, account, resp)
		return nil, rejectConversationOrgMismatch(c, account, resp, writeGatewayErrorResponse)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

// The compatibility stream writers may already have emitted the terminal
// event. In that case only record the failure, without writing a second frame.
func rejectConversationOrgMismatch(c *gin.Context, account *Account, resp *http.Response, writeError func(*gin.Context, int, string, string)) error {
	kind := "http_error"
	if resp.StatusCode == http.StatusOK {
		kind = "stream_error"
	}
	setOpsUpstreamError(c, http.StatusForbidden, conversationOrgHint, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: http.StatusForbidden, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Kind: kind, Message: conversationOrgHint, Passthrough: c.GetBool("anthropic_passthrough"),
	})
	if writeError != nil {
		MarkResponseCommitted(c)
		writeError(c, http.StatusForbidden, "permission_error", conversationOrgHint)
	}
	return errConversationOrgMismatch
}
