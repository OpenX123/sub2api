//go:build unit

package handler

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const probeSettings = `{"mode":"enforce","targets":[{"user":4,"key":3}],"templates":["ping"]}`
const pingBody = `{"model":"claude-sonnet-4-5","max_tokens":8,"messages":[{"role":"user","content":"ping"}]}`

func testProbeRequest(chat bool) (*gin.Context, *httptest.ResponseRecorder, *service.APIKey) {
	group := &service.Group{ID: 1, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive}
	key := &service.APIKey{ID: 3, UserID: 4, GroupID: &group.ID, Group: group, Status: service.StatusActive, User: &service.User{ID: 4, Concurrency: 10, Balance: 100}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	path := "/v1/messages"
	if chat {
		path = "/v1/chat/completions"
	}
	req := httptest.NewRequest("POST", path, strings.NewReader(pingBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Go-http-client/1.1")
	c.Request = req.WithContext(context.WithValue(req.Context(), ctxkey.Group, group))
	c.Set(string(middleware.ContextKeyAPIKey), key)
	c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 4, Concurrency: 10})
	return c, rec, key
}
func TestProbeGuardHandlersRejectBeforeAccountSelection(t *testing.T) {
	for _, chat := range []bool{false, true} {
		c, rec, key := testProbeRequest(chat)
		h, cleanup := newTestGatewayHandler(t, key.Group, nil)
		h.probeGuard = newProbeGuard(strings.Replace(probeSettings, "{", `{"rpm":1,`, 1))
		h.probeGuard.history[3] = []time.Time{time.Now()}
		if chat {
			h.ChatCompletions(c)
		} else {
			h.Messages(c)
		}
		cleanup()
		require.Equal(t, 429, rec.Code, rec.Body.String())
		require.NotEmpty(t, rec.Header().Get("Retry-After"))
		require.Contains(t, rec.Body.String(), "Probe capacity")
		_, selected := c.Get(opsAccountIDKey)
		require.False(t, selected)
	}
}
func TestProbeGuardRecognition(t *testing.T) {
	c, _, key := testProbeRequest(false)
	match := func(raw, body string) *probeCall {
		return newProbeGuard(raw).candidate(c, key, []byte(body), "s", service.ChannelMappingResult{}, false, false, zap.NewNop())
	}
	for _, cfg := range []string{"", "{", strings.Replace(probeSettings, "enforce", "observe", 1), strings.Replace(probeSettings, "4", "5", 1), strings.Replace(probeSettings, "3", "2", 1)} {
		require.Nil(t, match(cfg, pingBody))
	}
	require.NotNil(t, match(probeSettings, pingBody))
	require.NotNil(t, match(probeSettings, strings.Replace(pingBody, `"ping"`, `[{"type":"text","text":"ping"}]`, 1)))
	for _, body := range []string{
		strings.Replace(pingBody, "ping", "hi", 1), strings.Replace(pingBody, "user", "assistant", 1),
		strings.Replace(pingBody, "8", "100", 1), strings.Replace(pingBody, "[", `[{"role":"user","content":"a"},`, 1),
		strings.Replace(pingBody, "{", `{"tools":[],`, 1), strings.Replace(pingBody, "{", `{"system":"s",`, 1),
		strings.Replace(pingBody, "{", `{"model":"other",`, 1), strings.Replace(pingBody, `"ping"`, `[{"type":"image","text":"ping"}]`, 1),
	} {
		require.Nil(t, match(probeSettings, body), body)
	}
	c.Request.Header.Set("User-Agent", "claude-cli")
	require.Nil(t, match(probeSettings, pingBody))
}
func TestProbeGuardReplay(t *testing.T) {
	log := zap.NewNop()
	for _, chat := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			c, _, k := testProbeRequest(chat)
			g := newProbeGuard(probeSettings)
			makeCall := func(c *gin.Context) *probeCall {
				return g.candidate(c, k, []byte(pingBody), "s", service.ChannelMappingResult{}, stream, chat, log)
			}
			a := &service.Account{ID: 8, Platform: service.PlatformAnthropic, Status: service.StatusActive, Schedulable: true}
			leader := makeCall(c)
			require.True(t, leader.admit(c, log))
			follower, rec, _ := testProbeRequest(chat)
			f := makeCall(follower)
			done := make(chan bool, 1)
			go func() { done <- f.admit(follower, log) }()
			leader.start(c)
			ct := "application/json"
			data := `{"type":"message","content":[]}`
			if chat {
				data = `{"choices":[{"message":{}}]}`
			}
			if stream {
				ct = "text/event-stream"
				data = "data: {\"type\":\"message_start\"}\n\ndata: {\"type\":\"message_stop\"}\n\n"
				if chat {
					data = "data: {\"choices\":[{}]}\n\ndata: [DONE]\n\n"
				}
			}
			c.Header("X-Private", "secret")
			c.Data(200, ct, []byte(data))
			leader.complete(c, a, true)
			leader.finish()
			require.True(t, <-done)
			require.True(t, f.replay(follower, a, log))
			f.finish()
			require.Equal(t, data, rec.Body.String())
			require.Empty(t, rec.Header().Get("X-Private"))
			require.Len(t, g.history[3], 1)
			require.Empty(t, g.active)
			r, rr, _ := testProbeRequest(chat)
			cached := makeCall(r)
			require.True(t, cached.admit(r, log))
			require.NotNil(t, cached.reply)
			a.ID++
			require.True(t, cached.replay(r, a, log))
			require.Equal(t, 429, rr.Code)
			r, _, _ = testProbeRequest(chat)
			r.Request.Header.Set("Anthropic-Beta", "other")
			require.NotEqual(t, cached.id, makeCall(r).id)
			require.Empty(t, g.cache)
			g.cache[cached.id] = &probeReply{expires: time.Now().Add(-time.Minute)}
			c, _, _ = testProbeRequest(chat)
			next := makeCall(c)
			require.True(t, next.admit(c, log))
			require.Nil(t, next.reply)
			next.finish()
		}
	}
}
func TestProbeGuardFailureAndLimits(t *testing.T) {
	log := zap.NewNop()
	g := newProbeGuard(probeSettings)
	makeCall := func(session string, user, key int64) *probeCall {
		return &probeCall{g: g, done: make(chan struct{}), id: [32]byte{session[0]}, user: user, key: key}
	}
	c, _, _ := testProbeRequest(false)
	p := makeCall("a", 4, 3)
	require.True(t, p.admit(c, log))
	for _, v := range []struct {
		s    string
		u, k int64
		ok   bool
	}{{"b", 4, 3, false}, {"c", 4, 5, true}, {"d", 4, 6, false}, {"e", 7, 7, true}, {"f", 8, 8, false}} {
		ctx, _, _ := testProbeRequest(false)
		require.Equal(t, v.ok, makeCall(v.s, v.u, v.k).admit(ctx, log))
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	cancel()
	c.Request = c.Request.WithContext(ctx)
	require.False(t, makeCall("a", 4, 3).admit(c, log))
	p.finish()
	require.Empty(t, g.cache)
	for _, data := range []string{"data: {\"type\":\"message_start\"}\n", "data: {\"error\":{}}\n\ndata: [DONE]\n\n", strings.Repeat("x", probeMaxBytes+1)} {
		require.False(t, completeProbeStream([]byte(data), false))
	}
	for _, ok := range []bool{false, true} {
		ctx, _, _ := testProbeRequest(false)
		call := makeCall("a", 4, 3)
		require.True(t, call.admit(ctx, log))
		call.start(ctx)
		body := []byte(`{"type":"message"}`)
		if ok {
			body = append(body, bytes.Repeat([]byte(" "), probeMaxBytes)...)
		}
		ctx.Data(200, "application/json", body)
		call.complete(ctx, &service.Account{Platform: service.PlatformAnthropic}, ok)
		call.finish()
		require.Empty(t, g.cache)
	}
}

func TestProbeGuardBurst(t *testing.T) {
	g := newProbeGuard(probeSettings)
	log := zap.NewNop()
	leader := &probeCall{g: g, key: 3, user: 4, done: make(chan struct{})}
	c, _, _ := testProbeRequest(false)
	require.True(t, leader.admit(c, log))
	const total = 64
	ready := make(chan struct{}, total)
	result := make(chan bool, total)
	for range total {
		ctx, _, _ := testProbeRequest(false)
		go func() {
			p := &probeCall{g: g, key: 3, user: 4, done: make(chan struct{})}
			ready <- struct{}{}
			ok := p.admit(ctx, log)
			result <- ok && p.reply != nil
			p.finish()
		}()
	}
	for range total {
		<-ready
	}
	leader.reply = &probeReply{expires: time.Now().Add(time.Minute)}
	leader.finish()
	for range total {
		require.True(t, <-result)
	}
	require.Len(t, g.history[3], 1)
	require.Empty(t, g.active)
}

func TestProbeGuardTimeout(t *testing.T) {
	g := newProbeGuard(probeSettings)
	g.cfg.WaitMS = 1
	log := zap.NewNop()
	c, rec, _ := testProbeRequest(false)
	p := &probeCall{g: g, key: 3, user: 4, done: make(chan struct{})}
	require.True(t, p.admit(c, log))
	waiter := &probeCall{g: g, key: 3, user: 4, done: make(chan struct{})}
	require.False(t, waiter.admit(c, log))
	require.Equal(t, 429, rec.Code)
	require.Equal(t, "1", rec.Header().Get("Retry-After"))
	require.Len(t, g.active, 1)
	p.finish()
	require.Empty(t, g.active)
}
