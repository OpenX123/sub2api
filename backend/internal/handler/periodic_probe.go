package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// Single observed signature. Never broaden this to all short prompts or all CLI traffic.
const periodicModel = "claude-haiku-5-5"
const periodicUA = "claude-cli/2.1.224 (external, cli)"
const periodicIntervals = 5

type periodicStats struct {
	Candidates   int64 `json:"candidates"`
	Hits         int64 `json:"hits"`
	Verified     int64 `json:"verified"`
	LastVerified int64 `json:"last_verified"`
}

type periodicProbe struct {
	adminMu sync.Mutex
	scope   service.PeriodicProbeScope
	secret  [32]byte
	now     func() time.Time

	mu         sync.Mutex
	policy     service.PeriodicProbePolicy
	stats      periodicStats
	generation uint64
	digest     [32]byte
	last       time.Time
	streak     int
	cached     *periodicReply
}

type periodicReply struct {
	account     int64
	revision    [32]byte
	expires     time.Time
	contentType string
	data        []byte
}

func configuredPeriodicProbe(settings *service.SettingService) *periodicProbe {
	if settings == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Explicitly empty environment configuration also disables a stored scope.
	raw, specified := os.LookupEnv("SUB2API_PERIODIC_PROBE")
	if !specified {
		var err error
		raw, err = settings.GetPeriodicProbeBinding(ctx)
		if err != nil {
			zap.L().Warn("gateway.periodic_probe_binding_unavailable")
			return nil
		}
	}
	if raw == "" {
		return nil
	}
	var scope service.PeriodicProbeScope
	if !probeFields(gjson.Parse(raw), "user_id", "key_id", "group_id") ||
		json.Unmarshal([]byte(raw), &scope) != nil || scope.UserID < 1 || scope.KeyID < 1 || scope.GroupID < 1 {
		zap.L().Warn("gateway.periodic_probe_invalid_scope")
		return nil
	}
	p, err := settings.GetPeriodicProbePolicy(ctx, scope)
	if err != nil {
		zap.L().Warn("gateway.periodic_probe_policy_unavailable")
		p = service.PeriodicProbePolicy{Mode: "off", Seconds: 300}
	}
	g := &periodicProbe{scope: scope, policy: p, now: time.Now}
	_, _ = rand.Read(g.secret[:])
	return g
}

func (g *periodicProbe) resetLocked() {
	g.generation++
	g.last = time.Time{}
	g.streak = 0
	g.cached = nil
}

// Keep complete request bytes in the keyed digest only. No request text, raw
// authorization, cookie, response id or prompt fingerprint goes into logs.
func periodicBody(body []byte) bool {
	if len(body) > 4096 || !gjson.ValidBytes(body) {
		return false
	}
	v := gjson.ParseBytes(body)
	if !probeFields(v, "model", "stream", "max_tokens", "messages", "temperature", "top_p", "system", "metadata") ||
		v.Get("stream").Type != gjson.True || v.Get("model").Str != periodicModel {
		return false
	}
	n := v.Get("max_tokens")
	if n.Type != gjson.Number || n.Int() < 1 || n.Int() > 32 || n.Float() != float64(n.Int()) {
		return false
	}
	if m := v.Get("metadata"); m.Exists() && (!probeFields(m, "user_id") || m.Get("user_id").Type != gjson.String) {
		return false
	}
	msgs := v.Get("messages")
	if !msgs.IsArray() || len(msgs.Array()) != 1 {
		return false
	}
	msg := msgs.Get("0")
	if !probeFields(msg, "role", "content") || msg.Get("role").Str != "user" {
		return false
	}
	text := msg.Get("content")
	if text.IsArray() && len(text.Array()) == 1 {
		part := text.Get("0")
		if !probeFields(part, "type", "text") || part.Get("type").Str != "text" {
			return false
		}
		text = part.Get("text")
	}
	return text.Type == gjson.String && len(text.Str) <= 96 && strings.TrimSpace(text.Str) != ""
}

type periodicAttempt struct {
	g          *periodicProbe
	generation uint64
	reply      *periodicReply
	capture    *probeWriter
	done       bool
}

func (g *periodicProbe) invalidate() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resetLocked()
}

func (p *periodicAttempt) finish() {
	if p.done {
		return
	}
	g := p.g
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.generation == p.generation {
		g.resetLocked()
	}
}

func (g *periodicProbe) begin(c *gin.Context, key *service.APIKey, subject int64, body []byte, session string, mapping service.ChannelMappingResult) *periodicAttempt {
	if g == nil || key == nil || subject != g.scope.UserID || key.UserID != subject || key.ID != g.scope.KeyID ||
		key.GroupID == nil || *key.GroupID != g.scope.GroupID || key.Group == nil || key.Group.ID != g.scope.GroupID ||
		!key.IsActive() || !key.Group.IsActive() || !key.Group.ClaudeCodeOnly || key.Group.Platform != service.PlatformAnthropic || mapping.MappedModel != periodicModel ||
		c.Writer.Written() || c.Request.Method != http.MethodPost || c.Request.URL.Path != "/v1/messages" || c.Request.UserAgent() != periodicUA ||
		!service.IsClaudeCodeClient(c.Request.Context()) || service.ExtractClientSessionID(c) != "" || !periodicBody(body) {
		return nil
	}

	h := hmac.New(sha256.New, g.secret[:])
	fmt.Fprintf(h, "%d/%d/%d/%d/%q/%q/%q/%#v/", subject, key.ID, key.Group.ID, key.Group.UpdatedAt.UnixNano(), c.Request.URL.RequestURI(), session, c.Request.Host, mapping)
	for _, name := range []string{"Anthropic-Beta", "Anthropic-Version", "X-App", "Content-Type", "Accept", "Anthropic-Dangerous-Direct-Browser-Access"} {
		fmt.Fprintf(h, "%q/", c.Request.Header.Values(name))
	}
	_, _ = h.Write(body)
	var digest [32]byte
	h.Sum(digest[:0])

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.policy.Mode == "off" {
		return nil
	}
	now := g.now()
	gap := now.Sub(g.last)
	if digest != g.digest || gap < 60*time.Second || gap > 70*time.Second {
		g.resetLocked()
	}
	g.digest = digest
	g.last = now
	g.stats.Candidates++
	g.generation++
	if g.cached != nil && !now.Before(g.cached.expires) {
		g.cached = nil
	}
	return &periodicAttempt{g: g, generation: g.generation, reply: g.cached}
}

func (p *periodicAttempt) replay(c *gin.Context, svc *service.GatewayService, a *service.Account, log *zap.Logger) bool {
	if p == nil || p.reply == nil || c.Writer.Written() {
		return false
	}
	r, g := p.reply, p.g
	usable := svc.CanReplayPeriodicProbe(c.Request.Context(), c.Request.Header, g.scope.GroupID, periodicModel, a, r.account, r.revision)
	g.mu.Lock()
	now := g.now()
	if g.generation != p.generation || g.cached != r || g.policy.Mode != "cache" || c.Request.Context().Err() != nil {
		g.mu.Unlock()
		return false
	}
	// An unavailable source is always a real miss, never a cached success or an artificial 429.
	if !usable || !now.Before(r.expires) {
		g.cached = nil
		g.mu.Unlock()
		return false
	}
	p.done = true
	g.stats.Hits++
	age := int((time.Duration(g.policy.Seconds)*time.Second - r.expires.Sub(now)) / time.Second)
	g.mu.Unlock()
	c.Header("Cache-Control", "no-store")
	c.Header("X-Probe-Cache", "HIT")
	c.Header("Age", strconv.Itoa(age))
	c.Header("X-Accel-Buffering", "no")
	c.Data(http.StatusOK, r.contentType, r.data)
	log.Info("gateway.periodic_probe_hit", zap.Int("age_seconds", age))
	return true
}

func (p *periodicAttempt) start(c *gin.Context, a *service.Account) {
	if p == nil || p.done || c.Writer.Written() || a.Platform != service.PlatformAnthropic || a.Type != service.AccountTypeOAuth || a.ParentAccountID != nil || a.GetMappedModel(periodicModel) != periodicModel {
		return
	}
	p.capture = &probeWriter{ResponseWriter: c.Writer}
	c.Writer = p.capture
}

// Validate the observed usage signature on real forwards only. Any failed,
// incomplete, different or unconfirmed call breaks the consecutive sequence.
func (p *periodicAttempt) complete(c *gin.Context, a *service.Account, result *service.ForwardResult, err error, log *zap.Logger) {
	if p == nil || p.capture == nil {
		return
	}
	w := p.capture
	p.done = true
	c.Writer = w.ResponseWriter
	p.capture = nil
	ct := w.Header().Get("Content-Type")
	ok := err == nil && result != nil && !result.ClientDisconnect && result.Stream && !result.UpstreamResponseModelConflict &&
		(result.UpstreamModel == "" || result.UpstreamModel == periodicModel) && (result.UpstreamResponseModel == "" || result.UpstreamResponseModel == periodicModel) &&
		result.Usage.InputTokens == 10 && result.Usage.OutputTokens == 8 && result.Usage.CacheCreationInputTokens == 0 && result.Usage.CacheReadInputTokens == 0 &&
		w.Status() == 200 && !w.invalid && c.Request.Context().Err() == nil && w.Header().Get("Content-Encoding") == "" &&
		strings.HasPrefix(ct, "text/event-stream") && periodicStream(w.buf.Bytes())
	g := p.g
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.generation != p.generation {
		return
	}
	if !ok {
		g.resetLocked()
		log.Info("gateway.periodic_probe_unverified")
		return
	}
	now := g.now()
	g.stats.Verified++
	g.stats.LastVerified = now.Unix()
	if g.streak < periodicIntervals {
		g.streak++
	}
	log.Info("gateway.periodic_probe_verified", zap.Int("streak", g.streak))
	if g.streak >= periodicIntervals && g.policy.Mode == "cache" {
		g.cached = &periodicReply{account: a.ID, revision: a.PeriodicProbeRevision(periodicModel), expires: now.Add(time.Duration(g.policy.Seconds) * time.Second), contentType: ct, data: bytes.Clone(w.buf.Bytes())}
	}
}

// Only complete, single text responses can be replayed. Never store tool
// calls, thinking, truncated streams, embedded errors or arbitrary SSE events.
func periodicStream(data []byte) bool {
	state := 0
	text := false
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || bytes.HasPrefix(line, []byte(":")) {
			continue
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			if bytes.Contains(line, []byte("error")) {
				return false
			}
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			return false
		}
		raw := bytes.TrimSpace(line[5:])
		if !gjson.ValidBytes(raw) {
			return false
		}
		v := gjson.ParseBytes(raw)
		if v.Get("error").Exists() {
			return false
		}
		switch v.Get("type").Str {
		case "ping":
			continue
		case "message_start":
			if state != 0 || len(v.Get("message.content").Array()) != 0 {
				return false
			}
			state = 1
		case "content_block_start":
			if state != 1 || v.Get("content_block.type").Str != "text" {
				return false
			}
			text = v.Get("content_block.text").Str != ""
			state = 2
		case "content_block_delta":
			if state != 2 || v.Get("delta.type").Str != "text_delta" {
				return false
			}
			text = text || v.Get("delta.text").Str != ""
		case "content_block_stop":
			if state != 2 || !text {
				return false
			}
			state = 3
		case "message_delta":
			if state != 3 {
				return false
			}
			state = 4
		case "message_stop":
			if state != 4 {
				return false
			}
			state = 5
		default:
			return false
		}
	}
	return state == 5
}
