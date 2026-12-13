package handler

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/maphash"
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

// Configuration is opt-in. Only explicitly listed user/key pairs share this
// instance's probe budget. No prompts, authorization headers or IPs are logged.
type probeConfig struct {
	Mode    string `json:"mode"`
	Targets []struct {
		User int64 `json:"user"`
		Key  int64 `json:"key"`
	} `json:"targets"`
	Templates    []string `json:"templates"`
	PerKey       int      `json:"per_key"`
	PerUser      int      `json:"per_user"`
	Global       int      `json:"global"`
	RPM          int      `json:"rpm"`
	WaitMS       int      `json:"wait_ms"`
	CacheSeconds int      `json:"cache_seconds"`
}

type probeGuard struct {
	seed    maphash.Seed
	cfg     probeConfig
	mu      sync.Mutex
	active  map[[32]byte]*probeCall
	history map[int64][]time.Time
	cache   map[[32]byte]*probeReply
}

func newProbeGuard(raw string) *probeGuard {
	if raw == "" {
		return nil
	}
	cfg := probeConfig{PerKey: 1, PerUser: 2, Global: 3, RPM: 6, WaitMS: 500, CacheSeconds: 30}
	if json.Unmarshal([]byte(raw), &cfg) != nil ||
		(cfg.Mode != "observe" && cfg.Mode != "enforce") || len(cfg.Targets) == 0 ||
		cfg.Global < 1 || cfg.Global > 100 || cfg.PerUser < 1 || cfg.PerKey < 1 ||
		cfg.RPM < 1 || cfg.RPM > 600 || cfg.WaitMS < 0 || cfg.WaitMS > 3000 ||
		cfg.CacheSeconds < 0 || cfg.CacheSeconds > 60 {
		zap.L().Warn("gateway.probe_config_invalid")
		return nil
	}
	return &probeGuard{seed: maphash.MakeSeed(), cfg: cfg, active: make(map[[32]byte]*probeCall), history: make(map[int64][]time.Time), cache: make(map[[32]byte]*probeReply)}
}

func configuredProbeGuard() *probeGuard { return newProbeGuard(os.Getenv("SUB2API_PROBE_GUARD")) }

// Strict shape. Reject duplicate/unknown properties, tools, system context,
// history and multimodal requests even when the last message looks like a ping.
func probeText(body []byte) string {
	if len(body) > 2048 || !gjson.ValidBytes(body) {
		return ""
	}
	root := gjson.ParseBytes(body)
	if !probeFields(root, "model", "stream", "max_tokens", "messages", "temperature", "top_p") {
		return ""
	}
	if n := root.Get("max_tokens"); n.Exists() && (n.Type != gjson.Number || n.Float() < 1 || n.Float() > 32) {
		return ""
	}
	msgs := root.Get("messages")
	if !msgs.IsArray() || len(msgs.Array()) != 1 {
		return ""
	}
	msg := msgs.Get("0")
	if !probeFields(msg, "role", "content") || msg.Get("role").Str != "user" {
		return ""
	}
	v := msg.Get("content")
	if v.IsArray() && len(v.Array()) == 1 {
		part := v.Get("0")
		if !probeFields(part, "type", "text") || part.Get("type").Str != "text" {
			return ""
		}
		v = part.Get("text")
	}
	if v.Type != gjson.String || len(v.Str) > 96 {
		return ""
	}
	return strings.TrimSpace(v.Str)
}

func probeFields(v gjson.Result, names ...string) bool {
	if !v.IsObject() {
		return false
	}
	seen := map[string]bool{}
	ok := true
	v.ForEach(func(k, _ gjson.Result) bool {
		for _, name := range names {
			if k.Str == name && !seen[name] {
				seen[name] = true
				return true
			}
		}
		ok = false
		return false
	})
	return ok
}

type probeReply struct {
	account     int64
	revision    time.Time
	expires     time.Time
	data        []byte
	contentType string
}

type probeCall struct {
	g            *probeGuard
	id           [32]byte
	user, key    int64
	done         chan struct{}
	reply        *probeReply
	capture      *probeWriter
	stream, chat bool
}

func (g *probeGuard) candidate(c *gin.Context, key *service.APIKey, body []byte, session string, mapping service.ChannelMappingResult, stream, chat bool, log *zap.Logger) *probeCall {
	if g == nil || key == nil || key.Group == nil || key.Group.Platform != service.PlatformAnthropic || c.Writer.Written() || !strings.HasPrefix(c.Request.UserAgent(), "Go-http-client/") {
		return nil
	}
	for _, t := range g.cfg.Targets {
		if t.User != key.UserID || t.Key != key.ID || t.Key <= 0 || t.User <= 0 {
			continue
		}
		txt := probeText(body)
		if txt == "" {
			return nil
		}
		sum := maphash.String(g.seed, txt)
		template := -1
		for i, s := range g.cfg.Templates {
			if txt == s {
				template = i
				break
			}
		}
		if g.cfg.Mode == "observe" || template < 0 {
			log.Info("gateway.probe_observe", zap.Int("template_index", template), zap.Int("length", len(txt)), zap.String("shape", fmt.Sprintf("%016x", sum)))
			return nil
		}
		// Include every header (also beta flags and session identifiers), but
		// retain only the digest. Different request IDs may reduce hit rate.
		h := sha256.New()
		fmt.Fprintf(h, "%d/%d/%d/%d/%t/%t/%q/%q/%#v/", key.UserID, key.ID, key.Group.ID, key.Group.UpdatedAt.UnixNano(), chat, stream, session, c.Request.URL.RequestURI(), mapping)
		_ = c.Request.Header.Write(h)
		_, _ = h.Write(body)
		p := &probeCall{user: key.UserID, key: key.ID, g: g, done: make(chan struct{}), stream: stream, chat: chat}
		copy(p.id[:], h.Sum(nil))
		return p
	}
	return nil
}

// Only a leader consumes an upstream budget. Waiters wait for publication
// before entering scheduling and must independently pass current route gates.
func (p *probeCall) admit(c *gin.Context, log *zap.Logger) bool {
	if p == nil {
		return true
	}
	g := p.g
	g.mu.Lock()
	now := time.Now()
	for id, r := range g.cache {
		if !now.Before(r.expires) {
			delete(g.cache, id)
		}
	}
	if r := g.cache[p.id]; r != nil {
		p.reply = r
		g.mu.Unlock()
		log.Info("gateway.probe_cache_candidate")
		return true
	}
	if other := g.active[p.id]; other != nil {
		g.mu.Unlock()
		timer := time.NewTimer(time.Duration(g.cfg.WaitMS) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-c.Request.Context().Done():
			return false
		case <-timer.C:
		case <-other.done:
			p.reply = other.reply
		}
		if p.reply != nil {
			log.Info("gateway.probe_join")
			return true
		}
		return p.reject(c, 1, log)
	}
	user, key := 0, 0
	for _, q := range g.active {
		if q.user == p.user {
			user++
		}
		if q.key == p.key {
			key++
		}
	}
	hits := g.history[p.key]
	for len(hits) > 0 && now.Sub(hits[0]) >= time.Minute {
		hits = hits[1:]
	}
	if len(hits) >= g.cfg.RPM {
		delay := 1 + int((time.Minute-now.Sub(hits[0]))/time.Second)
		g.mu.Unlock()
		return p.reject(c, delay, log)
	}
	if len(g.active) >= g.cfg.Global || user >= g.cfg.PerUser || key >= g.cfg.PerKey {
		g.mu.Unlock()
		return p.reject(c, 1, log)
	}
	g.history[p.key] = append(hits, now)
	g.active[p.id] = p
	g.mu.Unlock()
	log.Info("gateway.probe_forward")
	return true
}

func (p *probeCall) reject(c *gin.Context, seconds int, log *zap.Logger) bool {
	log.Info("gateway.probe_throttled", zap.Int("retry_after", seconds))
	c.Header("Retry-After", strconv.Itoa(seconds))
	e := gin.H{"type": "rate_limit_error", "message": "Probe capacity exceeded, retry later"}
	out := gin.H{"error": e}
	if !p.chat {
		out["type"] = "error"
	}
	c.JSON(http.StatusTooManyRequests, out)
	return false
}

func (p *probeCall) finish() {
	if p == nil {
		return
	}
	g := p.g
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active[p.id] != p {
		return
	}
	delete(g.active, p.id)
	if p.reply != nil && g.cfg.CacheSeconds > 0 && len(g.cache) < 256 {
		g.cache[p.id] = p.reply
	}
	close(p.done)
}

func (p *probeCall) replay(c *gin.Context, a *service.Account, log *zap.Logger) bool {
	if p == nil || p.reply == nil {
		return false
	}
	r := p.reply
	if (p.g.cfg.CacheSeconds > 0 && !time.Now().Before(r.expires)) || a.ID != r.account || !a.UpdatedAt.Equal(r.revision) || !a.IsSchedulable() || c.Writer.Written() {
		p.g.mu.Lock()
		if p.g.cache[p.id] == r {
			delete(p.g.cache, p.id)
		}
		p.g.mu.Unlock()
		p.reject(c, 1, log)
		return true
	}
	log.Info("gateway.probe_replay", zap.Int64("account_id", a.ID))
	c.Header("Cache-Control", "no-store")
	c.Data(200, r.contentType, r.data)
	return true
}

const probeMaxBytes = 32 << 10

type probeWriter struct {
	gin.ResponseWriter
	buf     bytes.Buffer
	invalid bool
}

func (w *probeWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if err != nil || n != len(b) || w.buf.Len()+len(b) > probeMaxBytes {
		w.invalid = true
	}
	if !w.invalid {
		_, _ = w.buf.Write(b)
	}
	return n, err
}

func (w *probeWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func (p *probeCall) start(c *gin.Context) {
	if p == nil || c.Writer.Written() {
		return
	}
	p.capture = &probeWriter{ResponseWriter: c.Writer}
	c.Writer = p.capture
}

func (p *probeCall) complete(c *gin.Context, a *service.Account, success bool) {
	if p == nil || p.capture == nil {
		return
	}
	w := p.capture
	c.Writer = w.ResponseWriter
	p.capture = nil
	if !success || w.Status() != 200 || w.invalid || c.Request.Context().Err() != nil || w.Header().Get("Content-Encoding") != "" || a.Platform != service.PlatformAnthropic {
		return
	}
	b := w.buf.Bytes()
	ct := w.Header().Get("Content-Type")
	if p.stream {
		if !strings.HasPrefix(ct, "text/event-stream") || !completeProbeStream(b, p.chat) {
			return
		}
	} else if !strings.HasPrefix(ct, "application/json") || !gjson.ValidBytes(b) || gjson.GetBytes(b, "error").Exists() ||
		(!p.chat && (gjson.GetBytes(b, "type").Str != "message" || !gjson.GetBytes(b, "content").IsArray())) ||
		(p.chat && !gjson.GetBytes(b, "choices.0.message").IsObject()) {
		return
	}
	p.reply = &probeReply{account: a.ID, revision: a.UpdatedAt, expires: time.Now().Add(time.Duration(p.g.cfg.CacheSeconds) * time.Second), data: b, contentType: ct}
}

func completeProbeStream(b []byte, chat bool) bool {
	terminal, started := false, false
	for _, line := range bytes.Split(b, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		if chat && string(data) == "[DONE]" {
			terminal = true
			continue
		}
		if !gjson.ValidBytes(data) || gjson.GetBytes(data, "error").Exists() {
			return false
		}
		kind := gjson.GetBytes(data, "type").Str
		if kind == "error" {
			return false
		}
		if chat {
			started = started || gjson.GetBytes(data, "choices.0").Exists()
		} else {
			started = started || kind == "message_start"
			terminal = terminal || kind == "message_stop"
		}
	}
	return started && terminal
}
