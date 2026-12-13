package handler

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type slotRetryCache struct {
	helperConcurrencyCacheStub
	waits, done int
	allowed     bool
}

func (s *slotRetryCache) IncrementAccountWaitCount(context.Context, int64, int) (bool, error) {
	s.waits++
	return s.allowed, nil
}
func (s *slotRetryCache) DecrementAccountWaitCount(context.Context, int64) error {
	s.done++
	return nil
}

func TestAnthropicAccountSlotReselect(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		cache := &slotRetryCache{allowed: allowed}
		h := &GatewayHandler{concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(cache), SSEPingFormatNone, time.Second)}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
		sel := &service.AccountSelectionResult{Account: &service.Account{ID: 1, Platform: service.PlatformAnthropic}, WaitPlan: &service.AccountWaitPlan{MaxConcurrency: 1, MaxWaiting: 1, Timeout: 10 * time.Millisecond}}
		var started bool
		var retry accountSlotRetry
		_, err := h.acquireMessageAccountSlot(c, sel, false, &started, false)
		require.Error(t, err)
		require.True(t, retry.exclude(c.Request.Context(), sel.Account, err, false))
		require.False(t, retry.exclude(c.Request.Context(), sel.Account, err, false))
		orig := map[int64]struct{}{99: {}}
		require.Len(t, retry.exclusions(orig), 2)
		require.Len(t, orig, 1)
		sel.Account.ID = 2
		_, err = h.acquireMessageAccountSlot(c, sel, false, &started, true)
		require.True(t, retry.exclude(c.Request.Context(), sel.Account, err, false))
		sel.Account.ID = 3
		require.False(t, retry.exclude(c.Request.Context(), sel.Account, err, false))
		cache.accountSeq = []bool{true}
		release, err := h.acquireMessageAccountSlot(c, sel, false, &started, true)
		require.NoError(t, err)
		release()
		require.Equal(t, 1, cache.accountReleaseCalls)
		require.Equal(t, 1, cache.waits)
		require.Equal(t, allowed, cache.done == 1)
	}
}
func TestAnthropicAccountSlotRetryGuards(t *testing.T) {
	var r accountSlotRetry
	ctx, cancel := context.WithCancel(context.Background())
	a := &service.Account{ID: 1, Platform: service.PlatformAnthropic}
	err := &ConcurrencyError{SlotType: "account"}
	require.False(t, r.exclude(ctx, a, err, true))
	require.False(t, r.exclude(ctx, a, &ConcurrencyError{SlotType: "user"}, false))
	require.False(t, r.exclude(ctx, a, context.Canceled, false))
	require.False(t, r.exclude(ctx, &service.Account{Platform: service.PlatformOpenAI}, err, false))
	cancel()
	require.False(t, r.exclude(ctx, a, err, false))
	require.Empty(t, r.ids)
}
func TestAnthropicLongContextExhaustedResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	h := &GatewayHandler{}
	h.handleFailoverExhausted(c, &service.UpstreamFailoverError{StatusCode: 429, ResponseBody: []byte(`{"error":{"message":"Usage credits are required for long context requests."}}`)}, service.PlatformAnthropic, false)
	require.Equal(t, 429, rec.Code)
	require.Contains(t, rec.Body.String(), "Usage credits are required for long context requests.")
}
