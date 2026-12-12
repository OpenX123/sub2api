package handler

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/securityaudit"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

const p0RetryKey = "sub2api.p0.retry"
const p0Threshold = 60

type p0Fingerprint struct {
	userID             int64
	route, model, body [sha256.Size]byte
}

type p0Window struct {
	start, until time.Time
	count        int
}

// Only final HTTP 429 responses count. Never count a local cooldown denial,
// internal account retries, or unrelated prompts. Bounded per process.
type p0Tracker struct {
	mu      sync.Mutex
	windows map[p0Fingerprint]p0Window
	fifo    [8192]p0Fingerprint
	next    int
}

var p0Retries = p0Tracker{windows: make(map[p0Fingerprint]p0Window)}

func (t *p0Tracker) cooldown(key p0Fingerprint, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.windows[key].until.Sub(now)
}

func (t *p0Tracker) record(key p0Fingerprint, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	w, ok := t.windows[key]
	if !ok {
		delete(t.windows, t.fifo[t.next])
		t.fifo[t.next] = key
		t.next = (t.next + 1) % len(t.fifo)
	}
	if now.Before(w.until) {
		return
	}
	if !ok || now.Sub(w.start) >= time.Minute {
		w = p0Window{start: now}
	}
	w.count++
	if w.count >= p0Threshold {
		w.until = now.Add(time.Minute)
	}
	t.windows[key] = w
}

func recordP0Retry(c *gin.Context) {
	if v, ok := c.Get(p0RetryKey); ok {
		if usage, ok := v.(service.P0Usage); ok {
			ctx, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
			defer cancel()
			_ = usage.Store.P0Retry(ctx, usage.Sample)
		} else if key, ok := v.(p0Fingerprint); ok {
			p0Retries.record(key, time.Now())
		}
	}
}

func checkUserP0(c *gin.Context, svc *service.ContentModerationService, in service.ContentModerationCheckInput, isHTTP bool) *securityaudit.Decision {
	result := svc.EvaluateP0(c.Request.Context(), in, c.Request.UserAgent(), isHTTP)
	if !result.Enabled {
		return nil
	}
	deny := func(reason string, status int, code, msg string) *securityaudit.Decision {
		slog.Warn("risk_control.p0_block", "user_id", in.UserID, "request_id", in.RequestID, "model", in.Model, "endpoint", in.Endpoint, "reason", reason, "status", status)
		return &securityaudit.Decision{Kind: securityaudit.DecisionBlock, HTTPStatus: status, ErrorCode: code, ClientMessage: msg,
			Legacy: &securityaudit.LegacyDecision{Blocked: true, StatusCode: status, ErrorCode: code, Message: msg, Action: "p0_block"}}
	}
	switch result.Event.Action {
	case "block":
		return deny(result.Event.Reason, http.StatusForbidden, "content_policy_violation", "Request blocked by content policy.")
	case "limit":
		c.Header("Retry-After", strconv.FormatInt(max(1, result.Event.Stats.Cooldown), 10))
		return deny(result.Event.Reason, http.StatusTooManyRequests, "rate_limit_error", "Request temporarily limited.")
	}
	if result.Usage.Store != nil {
		if isHTTP {
			c.Request = c.Request.WithContext(result.Usage.Bind(c.Request.Context()))
			if result.Usage.Sample.Body != "" && !result.ObserveOnly {
				c.Set(p0RetryKey, result.Usage)
			}
		}
		return nil
	}
	if result.ObserveOnly {
		return nil
	}
	if isHTTP && len(in.Body) > 0 {
		key := p0Fingerprint{in.UserID, sha256.Sum256([]byte(in.Endpoint)), sha256.Sum256([]byte(in.Model)), sha256.Sum256(in.Body)}
		if delay := p0Retries.cooldown(key, time.Now()); delay > 0 {
			c.Header("Retry-After", strconv.Itoa(int((delay+time.Second-1)/time.Second)))
			return deny("repeat_429", http.StatusTooManyRequests, "rate_limit_error", "Repeated request temporarily limited.")
		}
		c.Set(p0RetryKey, key)
	}
	return nil
}
