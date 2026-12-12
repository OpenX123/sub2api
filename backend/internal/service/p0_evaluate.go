package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

type P0Result struct {
	Enabled, ObserveOnly bool
	Event                P0Event
	Usage                P0Usage
}

func (s *ContentModerationService) EvaluateP0(parent context.Context, in ContentModerationCheckInput, ua string, isHTTP bool) P0Result {
	p, ok := s.p0Scope(parent, in)
	if !ok {
		return P0Result{}
	}
	r := P0Result{Enabled: true, ObserveOnly: p.Mode == "observe"}
	text := strings.Join(strings.Fields(ExtractContentModerationText(in.Protocol, in.Body)), " ")
	reason := p0Reason(text)
	if !p.Intent && reason == "unauthorized_distillation" {
		reason = ""
	}
	var stats P0Stats
	store, _ := s.hashCache.(P0Store)
	if store != nil {
		ctx, cancel := context.WithTimeout(parent, 100*time.Millisecond)
		defer cancel()
		secret, err := store.P0Secret(ctx)
		if err == nil {
			sample := p0Extract(in, text, ua, secret)
			if !isHTTP {
				sample.Body = ""
			}
			stats, err = store.P0Observe(ctx, sample)
			if err == nil {
				r.Usage = P0Usage{Store: store, Sample: sample}
			}
		}
		if err != nil {
			slog.Debug("p0.stats_unavailable", "user_id", in.UserID)
			stats = P0Stats{}
		}
	}
	e := scoreP0(p, r.Usage.Sample, stats, p0Clone.MatchString(text))
	e.UserID = in.UserID
	e.APIKeyID = in.APIKeyID
	if reason != "" {
		e.Level = "P0"
		e.Reason = reason
		e.Points = map[string]int{"direct": 100}
		e.Score = 100
		e.Action = "block"
	} else if stats.Cooldown > 0 && e.Action != "block" {
		e.Level = "P0"
		e.Reason = "repeat_429"
		e.Action = "limit"
		e.Score = 100
		e.Points = map[string]int{"retry": 100}
	}
	if r.ObserveOnly {
		e.Action = "observe"
	}
	r.Event = e
	if store != nil && r.Usage.Store != nil {
		notify := p.Feishu && (e.Level == "P0" || e.Level == "P1")
		ctx, cancel := context.WithTimeout(parent, 60*time.Millisecond)
		defer cancel()
		send, err := store.P0Save(ctx, e, r.Usage.Sample, notify)
		if err != nil {
			slog.Debug("p0.save_unavailable", "user_id", in.UserID)
		}
		if send {
			notifyP0(e)
		}
	}
	return r
}

// Destinations are controlled by the operator, never supplied by the request.
// No prompts, API keys or webhook URLs in messages or error logs.
var p0Webhook = regexp.MustCompile(`^https://open\.feishu\.cn/open-apis/bot/v2/hook/[a-zA-Z0-9_-]+$`)
var p0Slots = make(chan struct{}, 4)

func notifyP0(e P0Event) {
	url := os.Getenv("SUB2API_P0_FEISHU_WEBHOOK")
	if !p0Webhook.MatchString(url) {
		slog.Warn("p0.feishu_not_configured")
		return
	}
	select {
	case p0Slots <- struct{}{}:
	default:
		return
	}
	go func() {
		defer func() { <-p0Slots }()
		msg := fmt.Sprintf("用户 %d  ·  %s  ·  %d 分\n原因 %s  ·  动作 %s", e.UserID, e.Level, e.Score, e.Reason, e.Action)
		b, _ := json.Marshal(map[string]any{"msg_type": "post", "content": map[string]any{"post": map[string]any{"zh_cn": map[string]any{"title": "Sub2API 风控提醒", "content": [][]map[string]string{{{"tag": "text", "text": msg}}}}}}})
		client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://open.feishu.cn/open-apis/bot/v2/hook/", bytes.NewReader(b))
		if err != nil {
			return
		}
		req.URL.Path += strings.TrimPrefix(url, "https://open.feishu.cn/open-apis/bot/v2/hook/")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			slog.Warn("p0.feishu_failed")
			return
		}
		defer func() { _ = resp.Body.Close() }()
		var status struct {
			Code *int `json:"code"`
		}
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&status) != nil || status.Code == nil || *status.Code != 0 {
			slog.Warn("p0.feishu_rejected")
		}
	}()
}
