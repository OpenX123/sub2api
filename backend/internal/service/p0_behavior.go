package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type P0Policy struct {
	Scope    string  `json:"scope"`
	GroupIDs []int64 `json:"group_ids"`
	Mode     string  `json:"mode"`
	P0       int     `json:"p0"`
	P1       int     `json:"p1"`
	P2       int     `json:"p2"`
	Template bool    `json:"template"`
	Cache    bool    `json:"cache"`
	Workflow bool    `json:"workflow"`
	Output   bool    `json:"output"`
	History  bool    `json:"history"`
	Intent   bool    `json:"intent"`
	Feishu   bool    `json:"feishu"`
}

func DefaultP0Policy() P0Policy {
	return P0Policy{Scope: "users", GroupIDs: []int64{}, Mode: "observe", P0: 80, P1: 50, P2: 30, Template: true, Cache: true, Workflow: true, Output: true, History: true, Intent: true}
}
func (p P0Policy) validate() error {
	bad := infraerrors.BadRequest("INVALID_P0_POLICY", "请检查风控范围、执行模式及分级阈值")
	if p.Scope != "all" && p.Scope != "users" && p.Scope != "groups" || p.Mode != "observe" && p.Mode != "block" && p.Mode != "limit" || p.P2 < 1 || p.P1 <= p.P2 || p.P0 <= p.P1 || p.P0 > 100 || len(p.GroupIDs) > 1000 || p.Scope == "groups" && len(p.GroupIDs) == 0 {
		return bad
	}
	for _, id := range p.GroupIDs {
		if id <= 0 || id > 9007199254740991 {
			return bad
		}
	}
	return nil
}

type P0Sample struct {
	APIKeyID                                          int64
	UserID                                            int64
	Stream, Template, Task, Model, Stage, Body, Input string
	Training, Structured, Automated                   bool
}
type P0Stats struct {
	Counts                                               [6]int64 `json:"counts"`
	Repeats, Distinct, Authors, Answers, Reviews, Models int64
	ActiveHours, PreviousDaily, Eligible, Zero           int64
	Long, Completed, Output, Linked, Cooldown            int64
}
type P0Event struct {
	Time     int64          `json:"time"`
	UserID   int64          `json:"user_id"`
	APIKeyID int64          `json:"api_key_id"`
	Score    int            `json:"score"`
	Level    string         `json:"level"`
	Action   string         `json:"action"`
	Reason   string         `json:"reason"`
	Points   map[string]int `json:"points"`
	Stats    P0Stats        `json:"stats"`
}
type P0Store interface {
	P0Secret(context.Context) ([]byte, error)
	P0Observe(context.Context, P0Sample) (P0Stats, error)
	P0Finish(context.Context, P0Sample, int, int, int, int) error
	P0Retry(context.Context, P0Sample) error
	P0Save(context.Context, P0Event, P0Sample, bool) (bool, error)
	P0History(context.Context, int64) ([]P0Event, error)
}

var (
	p0Variable   = regexp.MustCompile(`(?i)https?://\S+|[0-9a-f]{8,}|[0-9]+|"[^"]{1,256}"`)
	p0Task       = regexp.MustCompile(`(?i)(?:dataset_id|batch_id|task_id|任务编号|批次编号)["' :=：]+([a-z0-9_-]{4,64})`)
	p0Training   = regexp.MustCompile(`(?i)(?:生成|构建|收集|整理|制作|导出|创建).{0,30}(?:训练样本|训练数据集|微调数据|蒸馏数据)|(?:generate|collect|create|build|export).{0,40}(?:training (?:examples|samples|data|pairs)|fine.tuning data|distillation data)`)
	p0Clone      = regexp.MustCompile(`(?i)(?:用于|用来|以便|来)(?:批量)?(?:蒸馏|复刻|克隆)(?:你|该模型|此模型|目标模型)|(?:to|for) (?:distill(?:ing)?|clon(?:e|ing)|replicat(?:e|ing)) (?:your|this|the target) model`)
	p0Author     = regexp.MustCompile(`(?i)出题|生成.{0,8}(问题|题目|问答对)|task author|generate (questions|tasks|qa pairs)`)
	p0Review     = regexp.MustCompile(`(?i)评分|评审|筛选答案|judge.verdict|reviewer|score (the )?answers`)
	p0Answer     = regexp.MustCompile(`(?i)标准答案|作答|回答下列|生成答案|answer (the |these )?questions|reference answer`)
	p0Structured = regexp.MustCompile(`(?i)json|structured output|结构化|固定格式`)
)

func fingerprint(secret []byte, s string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(s))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}
func p0Extract(in ContentModerationCheckInput, text, ua string, secret []byte) P0Sample {
	client := strings.ToLower(strings.SplitN(strings.SplitN(ua, " ", 2)[0], "/", 2)[0])
	switch {
	case strings.Contains(client, "gateway"):
		client = "gateway"
	case strings.HasPrefix(client, "go-http"):
		client = "go-http"
	case strings.Contains(client, "python"):
		client = "python"
	case client == "claude-cli" || client == "codex" || client == "curl":
	default:
		client = "other"
	}
	group := int64(0)
	if in.GroupID != nil {
		group = *in.GroupID
	}
	scope := fmt.Sprintf("%d/%d/%d/%s", in.UserID, in.APIKeyID, group, client)
	sample := P0Sample{APIKeyID: in.APIKeyID, UserID: in.UserID, Model: fingerprint(secret, in.Model), Stream: fingerprint(secret, scope+"/"+in.Model), Automated: strings.Contains(client, "gateway") || strings.Contains(client, "go-http") || strings.Contains(client, "python"), Training: p0Training.MatchString(text), Structured: p0Structured.MatchString(text)}
	if len(in.Body) > 0 {
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(in.Endpoint + "\x00" + in.Model + "\x00"))
		_, _ = mac.Write(in.Body)
		sample.Body = hex.EncodeToString(mac.Sum(nil)[:16])
	}
	if match := p0Task.FindStringSubmatch(text); len(match) > 1 {
		sample.Task = fingerprint(secret, scope+"/"+match[1])
	}
	switch {
	case p0Review.MatchString(text):
		sample.Stage = "review"
	case p0Author.MatchString(text):
		sample.Stage = "author"
	case p0Answer.MatchString(text):
		sample.Stage = "answer"
	}
	// Ignore short greetings and normalize variable data in the instruction prefix.
	prefix := []rune(strings.ToLower(text))
	if len(prefix) > 96 {
		prefix = prefix[:96]
	}
	if len(prefix) >= 20 {
		sample.Input = fingerprint(secret, text)
		sample.Template = fingerprint(secret, p0Variable.ReplaceAllString(string(prefix), "#"))
	}
	return sample
}

func scoreP0(p P0Policy, s P0Sample, stats P0Stats, clone bool) P0Event {
	e := P0Event{Time: time.Now().Unix(), UserID: s.UserID, Points: map[string]int{}, Stats: stats, Action: "allow", Reason: "behavior"}
	if p.Mode == "observe" {
		e.Action = "observe"
	}
	add := func(k string, n int) { e.Points[k] = n; e.Score += n }
	if p.Intent && clone && s.Training {
		add("intent", 30)
	} else if p.Intent && p.Workflow && s.Training && s.Stage != "" && stats.Linked == 3 && stats.Models >= 2 && stats.Distinct >= 10 {
		add("intent", 15)
	}
	if p.Workflow && s.Stage != "" {
		switch {
		case stats.Linked == 3 && s.Training:
			add("workflow", 20)
		case stats.Authors >= 3 && stats.Answers >= 3 && stats.Reviews >= 3:
			add("workflow", 12)
		case s.Training:
			add("workflow", 5)
		}
	}
	if p.Template && s.Template != "" && stats.Distinct >= 10 && stats.Repeats >= 20 && stats.Repeats*100 >= stats.Counts[1]*60 {
		add("template", 15)
	}
	if p.Cache && stats.Eligible >= 30 && stats.Zero*100 >= stats.Eligible*90 {
		add("cache", 15)
	}
	if p.Output && s.Structured && stats.Completed >= 20 && stats.Long*2 >= stats.Completed {
		add("output", 10)
	}
	if p.History && (stats.ActiveHours >= 18 || stats.PreviousDaily >= 100 && stats.Counts[4] >= stats.PreviousDaily*4) {
		add("history", 5)
	}
	if s.Automated && stats.Counts[0] >= 30 {
		add("automation", 5)
	}
	// Do not punish an unrelated turn on the same key. A task ID or model
	// switch alone cannot establish an unauthorized training workflow.
	eligible := s.Training && (e.Points["intent"] == 30 || e.Points["workflow"] == 20)
	switch {
	case e.Score >= p.P0 && eligible:
		e.Level = "P0"
		e.Reason = "distillation"
		if p.Mode != "observe" {
			e.Action = "block"
		}
	case e.Score >= p.P1:
		e.Level = "P1"
		if p.Mode == "limit" && s.Training && e.Points["template"] > 0 && stats.Repeats > 30 {
			e.Action = "limit"
		}
	case e.Score >= p.P2:
		e.Level = "P2"
	default:
		e.Level = "P3"
	}
	return e
}

type p0UsageKey struct{}
type P0Usage struct {
	Store  P0Store
	Sample P0Sample
}

func (u P0Usage) Bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, p0UsageKey{}, u)
}
func CopyP0Usage(parent, base context.Context) context.Context {
	if u, ok := parent.Value(p0UsageKey{}).(P0Usage); ok {
		return u.Bind(base)
	}
	return base
}
func recordP0Usage(ctx context.Context, log *UsageLog) {
	if ctx == nil {
		return
	}
	u, ok := ctx.Value(p0UsageKey{}).(P0Usage)
	if !ok || log.UserID != u.Sample.UserID || log.APIKeyID <= 0 || log.APIKeyID != u.Sample.APIKeyID {
		return
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	if err := u.Store.P0Finish(c, u.Sample, log.InputTokens, log.CacheReadTokens, log.CacheCreationTokens, log.OutputTokens); err != nil {
		slog.Debug("p0.usage_unavailable", "user_id", log.UserID)
	}
}
func (s *ContentModerationService) P0History(ctx context.Context, id int64) ([]P0Event, error) {
	store, ok := s.hashCache.(P0Store)
	if !ok {
		return nil, errors.New("risk statistics unavailable")
	}
	return store.P0History(ctx, id)
}
