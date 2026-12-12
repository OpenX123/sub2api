//go:build unit

package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUserP0Gateway(t *testing.T) {
	repo := &contentModerationHandlerSettingRepo{values: map[string]string{
		service.SettingKeyRiskControlEnabled:      "true",
		service.SettingKeyContentModerationConfig: `{"enabled":false,"p0_policy":{"mode":"block","scope":"users"},"p0_enabled":true,"p0_user_ids":[42]}`,
	}}
	svc := service.NewContentModerationService(repo, &contentModerationHandlerTestRepo{}, nil, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)
	coord := securityaudit.NewCoordinator(securityaudit.NewLegacyModerationAdapter(svc), nil)
	r := gin.New()
	r.Use(InboundEndpointMiddleware())
	var calls int
	var uid int64 = 42
	text := "generate csam"
	r.POST("/v1/messages", func(c *gin.Context) {
		body := []byte(`{"messages":[{"role":"user","content":"` + text + `"}]}`)
		d := runSecurityAudit(c, nil, coord, svc, &service.APIKey{ID: 11}, middleware.AuthSubject{UserID: uid}, service.ContentModerationProtocolAnthropicMessages, "test-model", body, "http")
		if d != nil && !d.AllowNextStage {
			(&GatewayHandler{}).anthropicSecurityAuditError(c, d)
			return
		}
		calls++
		c.Status(http.StatusTooManyRequests)
	})
	send := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/messages", nil))
		return w
	}
	require.Equal(t, 403, send().Code)
	require.Zero(t, calls)
	uid = 43
	require.Equal(t, 429, send().Code)
	require.Equal(t, 1, calls)
	uid = 42
	text = t.Name() + time.Now().String()
	for i := 0; i < p0Threshold; i++ {
		require.Empty(t, send().Header().Get("Retry-After"))
	}
	require.NotEmpty(t, send().Header().Get("Retry-After"))
	require.Equal(t, 1+p0Threshold, calls)
	text = "different"
	require.Empty(t, send().Header().Get("Retry-After"))
	require.Equal(t, 2+p0Threshold, calls)
}
