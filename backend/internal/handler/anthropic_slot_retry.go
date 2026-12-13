package handler

import (
	"context"
	"errors"
	"maps"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// 本地并发不足不消耗上游故障切换预算。仅首选账号可以排队，后续最多尝试两个即取槽位。
type accountSlotRetry struct {
	ids   map[int64]struct{}
	cause error
}

func isAccountCapacityError(err error) bool {
	var full *WaitQueueFullError
	var busy *ConcurrencyError
	return (errors.As(err, &full) && full.SlotType == "account") || (errors.As(err, &busy) && busy.SlotType == "account")
}

func (r *accountSlotRetry) exclude(ctx context.Context, account *service.Account, err error, locked bool) bool {
	if locked || ctx.Err() != nil || account.Platform != service.PlatformAnthropic || len(r.ids) >= 2 || !isAccountCapacityError(err) {
		return false
	}
	if _, seen := r.ids[account.ID]; seen {
		return false
	}
	if r.ids == nil {
		r.ids = make(map[int64]struct{}, 2)
	}
	r.ids[account.ID] = struct{}{}
	if r.cause == nil {
		r.cause = err
	}
	return true
}

func (r *accountSlotRetry) exclusions(failed map[int64]struct{}) map[int64]struct{} {
	if len(r.ids) == 0 {
		return failed
	}
	ids := maps.Clone(r.ids)
	maps.Copy(ids, failed)
	return ids
}

func (h *GatewayHandler) acquireMessageAccountSlot(c *gin.Context, selection *service.AccountSelectionResult, stream bool, started *bool, immediate bool) (func(), error) {
	ctx := c.Request.Context()
	id, plan := selection.Account.ID, selection.WaitPlan
	if immediate {
		release, ok, err := h.concurrencyHelper.TryAcquireAccountSlot(ctx, id, plan.MaxConcurrency)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, &ConcurrencyError{SlotType: "account"}
		}
		return release, nil
	}
	canWait, err := h.concurrencyHelper.IncrementAccountWaitCount(ctx, id, plan.MaxWaiting)
	if err == nil {
		if !canWait {
			return nil, &WaitQueueFullError{SlotType: "account"}
		}
		defer h.concurrencyHelper.DecrementAccountWaitCount(ctx, id)
	}
	return h.concurrencyHelper.AcquireAccountSlotWithWaitTimeout(c, id, plan.MaxConcurrency, plan.Timeout, stream, started)
}
