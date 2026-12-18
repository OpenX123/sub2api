//go:build unit

package handler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	middleware "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const periodicTestBody = `{"model":"claude-haiku-5-5","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"test ping"}]}`
const periodicTestSSE = `event: message_start
data: {"type":"message_start","message":{"id":"test","content":[]}}

event: content_block_start
data: {"type":"content_block_start","content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"OK"}}

event: content_block_stop
data: {"type":"content_block_stop"}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"}}

event: message_stop
data: {"type":"message_stop"}

`

func periodicRequest() (*gin.Context, *httptest.ResponseRecorder, *service.APIKey) {
	c, w, k := testProbeRequest(false)
	k.Group.ClaudeCodeOnly = true
	c.Request.Header.Set("User-Agent", periodicUA)
	c.Request = c.Request.WithContext(service.SetClaudeCodeClient(c.Request.Context(), true))
	return c, w, k
}

func periodicFixture(t *testing.T) (*periodicProbe, *GatewayHandler, *service.Account, *time.Time) {
	t.Helper()
	now := time.Now()
	_, _, k := periodicRequest()
	g := &periodicProbe{scope: service.PeriodicProbeScope{UserID: 4, KeyID: 3, GroupID: 1}, policy: service.PeriodicProbePolicy{Mode: "cache", Seconds: 300}, now: func() time.Time { return now }}
	a := &service.Account{ID: 8, GroupIDs: []int64{1}, Platform: service.PlatformAnthropic, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Concurrency: 10, UpdatedAt: now}
	h, cleanup := newTestGatewayHandler(t, k.Group, []*service.Account{a})
	h.periodicProbe = g
	t.Cleanup(cleanup)
	return g, h, a, &now
}

func periodicReal(t *testing.T, g *periodicProbe, a *service.Account, now *time.Time, session string, body string, u service.ClaudeUsage) {
	t.Helper()
	c, w, k := periodicRequest()
	p := g.begin(c, k, 4, []byte(body), session, service.ChannelMappingResult{MappedModel: periodicModel})
	require.NotNil(t, p)
	require.Nil(t, p.reply)
	defer p.finish()
	original := c.Writer
	p.start(c, a)
	c.Header("X-Private", "not-replayed")
	c.Data(200, "text/event-stream", []byte(periodicTestSSE))
	p.complete(c, a, &service.ForwardResult{Stream: true, Usage: u}, nil, zap.NewNop())
	require.Same(t, original, c.Writer)
	require.Equal(t, periodicTestSSE, w.Body.String())
	*now = now.Add(65 * time.Second)
}

func primePeriodic(t *testing.T, g *periodicProbe, a *service.Account, now *time.Time, session string) {
	t.Helper()
	for range periodicIntervals {
		periodicReal(t, g, a, now, session, periodicTestBody, service.ClaudeUsage{InputTokens: 10, OutputTokens: 8})
	}
}

func TestPeriodicProbeIsolation(t *testing.T) {
	g, _, a, now := periodicFixture(t)
	primePeriodic(t, g, a, now, "s")
	for _, alter := range []func(*gin.Context, *service.APIKey){
		func(_ *gin.Context, k *service.APIKey) { k.UserID++ },
		func(_ *gin.Context, k *service.APIKey) { k.ID++ },
		func(_ *gin.Context, k *service.APIKey) { k.Group.ID++ },
		func(_ *gin.Context, k *service.APIKey) { k.Group.ClaudeCodeOnly = false },
		func(_ *gin.Context, k *service.APIKey) { k.Status = "disabled" },
		func(c *gin.Context, _ *service.APIKey) { c.Request.URL.Path = "/v1/messages/count_tokens" },
		func(c *gin.Context, _ *service.APIKey) { c.Request.Header.Set("User-Agent", "other") },
		func(c *gin.Context, _ *service.APIKey) {
			c.Request.Header.Set("X-Claude-Code-Session-Id", "real-session")
		},
		func(c *gin.Context, _ *service.APIKey) {
			c.Request = c.Request.WithContext(service.SetClaudeCodeClient(c.Request.Context(), false))
		},
	} {
		c, _, k := periodicRequest()
		alter(c, k)
		require.Nil(t, g.begin(c, k, 4, []byte(periodicTestBody), "s", service.ChannelMappingResult{MappedModel: periodicModel}))
	}
	c, _, k := periodicRequest()
	require.Nil(t, g.begin(c, k, 77, []byte(periodicTestBody), "s", service.ChannelMappingResult{MappedModel: periodicModel}))
	for _, bad := range []string{
		strings.Replace(periodicTestBody, periodicModel, "claude-fable-5-2", 1),
		strings.Replace(periodicTestBody, "true", "false", 1),
		strings.Replace(periodicTestBody, "[", "[{},", 1),
		strings.Replace(periodicTestBody, "{", `{"tools":[],`, 1),
		strings.Replace(periodicTestBody, "{", `{"stream":true,`, 1),
		strings.Replace(periodicTestBody, "test ping", strings.Repeat("x", 97), 1),
		strings.Replace(periodicTestBody, `"test ping"`, `[{"type":"image","text":"test ping"}]`, 1),
		strings.Replace(periodicTestBody, `"max_tokens":1`, `"max_tokens":1024`, 1),
	} {
		require.Nil(t, g.begin(c, k, 4, []byte(bad), "s", service.ChannelMappingResult{MappedModel: periodicModel}), bad)
	}
	require.EqualValues(t, 5, g.status().Candidates)
	require.True(t, g.status().Ready)
}

func TestPeriodicProbeRotationExpiryAndStaleSource(t *testing.T) {
	g, h, a, now := periodicFixture(t)
	primePeriodic(t, g, a, now, "s")
	second := *a
	second.ID++
	a.UpdatedAt = a.UpdatedAt.Add(time.Second) // last-used write must not destroy the cached result
	for i := 1; i <= 4; i++ {
		c, w, k := periodicRequest()
		p := g.begin(c, k, 4, []byte(periodicTestBody), "s", service.ChannelMappingResult{MappedModel: periodicModel})
		require.True(t, p.replay(c, h.gatewayService, &second, zap.NewNop()))
		p.finish()
		require.Equal(t, periodicTestSSE, w.Body.String())
		require.Equal(t, "HIT", w.Header().Get("X-Probe-Cache"))
		require.Equal(t, fmt.Sprint(i*65), w.Header().Get("Age"))
		require.Empty(t, w.Header().Get("X-Private"))
		*now = now.Add(65 * time.Second)
	}
	require.EqualValues(t, 4, g.stats.Hits)
	periodicReal(t, g, a, now, "s", periodicTestBody, service.ClaudeUsage{InputTokens: 10, OutputTokens: 8})
	a.Schedulable = false
	c, w, k := periodicRequest()
	p := g.begin(c, k, 4, []byte(periodicTestBody), "s", service.ChannelMappingResult{MappedModel: periodicModel})
	require.NotNil(t, p.reply)
	require.False(t, p.replay(c, h.gatewayService, &second, zap.NewNop()))
	p.finish()
	require.Empty(t, w.Body.String())
	require.False(t, g.status().Ready)
}

func TestPeriodicProbeFallback(t *testing.T) {
	for _, tc := range []string{"body", "route", "session", "time", "source revision", "expired token", "cooldown", "clear", "observe", "beta", "usage", "disconnect", "unavailable"} {
		t.Run(tc, func(t *testing.T) {
			g, h, a, now := periodicFixture(t)
			if tc == "observe" {
				g.policy.Mode = "observe"
			}
			primePeriodic(t, g, a, now, "s")
			c, w, k := periodicRequest()
			session, body, route := "s", periodicTestBody, service.ChannelMappingResult{MappedModel: periodicModel}
			switch tc {
			case "body":
				body = strings.Replace(body, "test ping", "hello", 1)
			case "time":
				*now = now.Add(10 * time.Second)
			case "route":
				route.ChannelID++
			case "session":
				session = "another"
			case "source revision":
				a.Credentials = map[string]any{"_token_version": int64(5)}
			case "expired token":
				a.Credentials = map[string]any{"expires_at": "1000"}
				g.cached.revision = a.PeriodicProbeRevision(periodicModel)
			case "cooldown":
				until := time.Now().Add(time.Minute)
				a.TempUnschedulableUntil = &until
			case "beta":
				c.Request.Header.Add("Anthropic-Beta", "changed")
			case "usage", "disconnect":
				g.cached = nil
			}
			p := g.begin(c, k, 4, []byte(body), session, route)
			require.NotNil(t, p)
			if tc == "clear" {
				g.invalidate()
			}
			if tc == "unavailable" {
				p.finish()
			}
			require.False(t, p.replay(c, h.gatewayService, a, zap.NewNop()))
			require.Empty(t, w.Body.String())
			if tc == "usage" || tc == "disconnect" {
				p.start(c, a)
				c.Data(200, "text/event-stream", []byte(periodicTestSSE))
				p.complete(c, a, &service.ForwardResult{Stream: true, Usage: service.ClaudeUsage{InputTokens: 10, OutputTokens: 9}, ClientDisconnect: tc == "disconnect"}, nil, zap.NewNop())
			}
			p.finish()
			require.False(t, g.status().Ready)
		})
	}
}

func TestPeriodicProbeStream(t *testing.T) {
	require.True(t, periodicStream([]byte(periodicTestSSE)))
	for _, bad := range []string{
		"", strings.ReplaceAll(periodicTestSSE, "text_delta", "input_json_delta"),
		strings.ReplaceAll(periodicTestSSE, "message_stop", "error"),
		strings.ReplaceAll(periodicTestSSE, "message_start", "content_block_stop"),
		periodicTestSSE + "data: {bad}\n", periodicTestSSE + "event: error\n",
		strings.Split(periodicTestSSE, "event: message_stop")[0],
		strings.ReplaceAll(periodicTestSSE, `"OK"`, `""`),
	} {
		require.False(t, periodicStream([]byte(bad)))
	}
}

type testProbeSettingsStore struct {
	service.SettingRepository
	binding string
	value   string
	fail    bool
}

func (s *testProbeSettingsStore) GetValue(_ context.Context, key string) (string, error) {
	if key == "periodic_probe_scope_v1" {
		if s.fail {
			return "", errors.New("read failed")
		}
		if s.binding == "" {
			return "", service.ErrSettingNotFound
		}
		return s.binding, nil
	}
	if s.value == "" {
		return "", service.ErrSettingNotFound
	}
	return s.value, nil
}
func (s *testProbeSettingsStore) Set(_ context.Context, _ string, value string) error {
	if s.fail {
		return errors.New("save failed")
	}
	s.value = value
	return nil
}

func TestPeriodicProbeHotUpdateBinding(t *testing.T) {
	const env = "SUB2API_PERIODIC_PROBE"
	t.Setenv(env, "")
	require.NoError(t, os.Unsetenv(env))
	store := &testProbeSettingsStore{}
	settings := service.NewSettingService(store, nil)
	for _, raw := range []string{"", "{", `{"user_id":4,"key_id":3}`, `{"user_id":4,"key_id":3,"group_id":1,"all":true}`, `{"user_id":4,"key_id":3,"group_id":1,"user_id":2}`} {
		store.binding = raw
		require.Nil(t, configuredPeriodicProbe(settings))
	}
	store.binding = `{"user_id":4,"key_id":3,"group_id":1}`
	store.fail = true
	require.Nil(t, configuredPeriodicProbe(settings))
	store.fail = false
	g := configuredPeriodicProbe(settings)
	require.NotNil(t, g)
	require.Equal(t, service.PeriodicProbeScope{UserID: 4, KeyID: 3, GroupID: 1}, g.scope)
	require.Equal(t, service.PeriodicProbePolicy{Mode: "cache", Seconds: 300}, g.policy)
	store.value = `{"mode":"off","seconds":120}`
	require.Equal(t, "off", configuredPeriodicProbe(settings).policy.Mode)
	for _, raw := range []string{"", "invalid"} {
		t.Setenv(env, raw)
		require.Nil(t, configuredPeriodicProbe(settings))
	}
	t.Setenv(env, `{"user_id":7,"key_id":6,"group_id":5}`)
	require.Equal(t, service.PeriodicProbeScope{UserID: 7, KeyID: 6, GroupID: 5}, configuredPeriodicProbe(settings).scope)
}

func TestPeriodicProbeAdmin(t *testing.T) {
	store := &testProbeSettingsStore{}
	h := &GatewayHandler{settingService: service.NewSettingService(store, nil)}
	for _, raw := range []string{"", "{", `{"user_id":4,"key_id":3,"group_id":0}`} {
		t.Setenv("SUB2API_PERIODIC_PROBE", raw)
		require.Nil(t, configuredPeriodicProbe(h.settingService))
	}
	t.Setenv("SUB2API_PERIODIC_PROBE", `{"user_id":4,"key_id":3,"group_id":1}`)
	h.periodicProbe = configuredPeriodicProbe(h.settingService)
	require.Equal(t, "cache", h.periodicProbe.status().Mode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	h.GetPeriodicProbe(c)
	require.Contains(t, w.Body.String(), `"user_id":4`)
	require.Contains(t, w.Body.String(), `"verified":0`)
	require.NotContains(t, w.Body.String(), "secret")
	save := func(body string, status int) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
		h.UpdatePeriodicProbe(c)
		require.Equal(t, status, w.Code, w.Body.String())
	}
	body := `{"user_id":4,"key_id":3,"group_id":1,"mode":"off","seconds":300}`
	save(strings.Replace(body, "300", "301", 1), 400)
	save(strings.Replace(body, "4", "7", 1), 400)
	store.fail = true
	save(body, 500)
	require.Equal(t, "cache", h.periodicProbe.status().Mode)
	store.fail = false
	save(body, 200)
	require.Equal(t, "off", configuredPeriodicProbe(h.settingService).status().Mode)
	save(`{"user_id":4,"key_id":3,"group_id":1,"clear":true}`, 200)
	require.Equal(t, "off", h.periodicProbe.status().Mode)
}

func (s *testProbeSettingsStore) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func TestPeriodicProbeThroughMessages(t *testing.T) {
	g, _, a, now := periodicFixture(t)
	a.Credentials = map[string]any{"access_token": "synthetic-test-token"}
	a.GroupIDs = []int64{41011}
	g.scope = service.PeriodicProbeScope{UserID: 41013, KeyID: 41012, GroupID: 41011}
	fixture := newCompositePoolMessagesHarness(t, []*service.Account{a})
	fixture.group.Platform = service.PlatformAnthropic
	fixture.group.ClaudeCodeOnly = true
	fixture.handler.periodicProbe = g
	fixture.handler.settingService = service.NewSettingService(&testProbeSettingsStore{}, nil)
	fixture.gwUpstream.respond = func(_ compositePoolUpstreamCall, index int) *http.Response {
		data := strings.Replace(periodicTestSSE, `"id":"test"`, fmt.Sprintf(`"id":"test_%d","model":"claude-haiku-5-5","usage":{"input_tokens":10,"output_tokens":0}`, index), 1)
		data = strings.Replace(data, `"type":"message_delta"`, `"type":"message_delta","usage":{"output_tokens":8}`, 1)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {fmt.Sprint(index)}}, Body: io.NopCloser(strings.NewReader(data))}
	}
	run := func(other bool, body string) *httptest.ResponseRecorder {
		c, w := fixture.newRequest(t, "/v1/messages", body)
		c.Request.Header.Set("User-Agent", periodicUA)
		if other {
			k, _ := middleware.GetAPIKeyFromContext(c)
			k.UserID++
			k.ID++
			k.User.ID = k.UserID
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: k.UserID, Concurrency: 10})
		}
		fixture.handler.Messages(c)
		require.Equal(t, 200, w.Code, w.Body.String())
		return w
	}
	for i := 0; i < 5; i++ {
		w := run(false, periodicTestBody)
		require.Empty(t, w.Header().Get("X-Probe-Cache"))
		*now = now.Add(65 * time.Second)
	}
	require.EqualValues(t, 5, g.stats.Verified)
	require.True(t, g.status().Ready)
	require.Empty(t, run(true, periodicTestBody).Header().Get("X-Probe-Cache"))
	c, otherKey := fixture.newRequest(t, "/v1/messages", periodicTestBody)
	c.Request.Header.Set("User-Agent", periodicUA)
	k, _ := middleware.GetAPIKeyFromContext(c)
	k.ID++
	fixture.handler.Messages(c)
	require.Equal(t, 200, otherKey.Code)
	require.Empty(t, otherKey.Header().Get("X-Probe-Cache"))
	hit := run(false, periodicTestBody)
	require.Equal(t, "HIT", hit.Header().Get("X-Probe-Cache"))
	require.Contains(t, hit.Body.String(), "test_4")
	require.Equal(t, "65", hit.Header().Get("Age"))
	require.Len(t, fixture.gwUpstream.snapshot(), 7)
	require.Len(t, fixture.usageRepo.snapshot(), 7)
	*now = now.Add(65 * time.Second)
	require.Empty(t, run(false, strings.Replace(periodicTestBody, "test ping", "hello", 1)).Header().Get("X-Probe-Cache"))
	require.Len(t, fixture.gwUpstream.snapshot(), 8)
	require.Len(t, fixture.usageRepo.snapshot(), 8)
}

func TestPeriodicProbeNoResurrectionOnConcurrentClear(t *testing.T) {
	g, _, a, now := periodicFixture(t)
	primePeriodic(t, g, a, now, "s")
	*now = now.Add(5 * time.Minute)
	c, _, k := periodicRequest()
	p := g.begin(c, k, 4, []byte(periodicTestBody), "s", service.ChannelMappingResult{MappedModel: periodicModel})
	require.NotNil(t, p)
	p.start(c, a)
	c.Data(200, "text/event-stream", []byte(periodicTestSSE))
	g.invalidate()
	p.complete(c, a, &service.ForwardResult{Stream: true, Usage: service.ClaudeUsage{InputTokens: 10, OutputTokens: 8}}, nil, zap.NewNop())
	p.finish()
	require.False(t, g.status().Ready)
	require.Zero(t, g.streak)
}
