package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestP0ScoreGates(t *testing.T) {
	p := DefaultP0Policy()
	sample := P0Sample{Training: true, Automated: true, Structured: true, Template: "t", Stage: "review"}
	stats := P0Stats{Counts: [6]int64{60, 80}, Repeats: 70, Distinct: 10, Linked: 3, Models: 2, Eligible: 50, Zero: 49, Completed: 50, Long: 30, ActiveHours: 20}
	require.Equal(t, "observe", func() string { e := scoreP0(p, sample, stats, true); require.Equal(t, 100, e.Score); return e.Action }())
	p.Mode = "block"
	e := scoreP0(p, sample, stats, true)
	require.Equal(t, "block", e.Action)
	e = scoreP0(p, sample, stats, false)
	require.Equal(t, 85, e.Score)
	require.Equal(t, "block", e.Action)
	stats.Models = 1
	e = scoreP0(p, sample, stats, false)
	require.Equal(t, "P1", e.Level)
	require.Equal(t, "allow", e.Action)
	p.Mode = "limit"
	require.Equal(t, "limit", scoreP0(p, sample, stats, false).Action)
	sample.Training = false
	p.P0 = 40
	p.P1 = 35
	require.Equal(t, "allow", scoreP0(p, sample, stats, false).Action)
	stats.Distinct = 1
	require.Zero(t, scoreP0(p, sample, stats, false).Points["template"])
	p.Cache = false
	require.Zero(t, scoreP0(p, sample, stats, false).Points["cache"])
}
func TestP0Fingerprints(t *testing.T) {
	in := ContentModerationCheckInput{UserID: 1, APIKeyID: 2, Model: "test", Endpoint: "test"}
	key := []byte("test")
	a := p0Extract(in, "请批量生成训练样本，用于蒸馏该模型，输出 JSON，任务编号:12345", "Go-http-client/1.1", key)
	b := p0Extract(in, "请批量生成训练样本，用于蒸馏该模型，输出 JSON，任务编号:67890", "Go-http-client/1.1", key)
	require.True(t, a.Automated && a.Training && a.Structured)
	require.NotEmpty(t, a.Template)
	require.Equal(t, a.Template, b.Template)
	require.NotEqual(t, a.Input, b.Input)
	require.NotEqual(t, a.Task, b.Task)
	require.False(t, p0Extract(in, "Terminal-Bench Judge: 评审代码", "", key).Training)
}
func TestP0Scopes(t *testing.T) {
	ctx := context.Background()
	group := int64(55)
	for _, scope := range []string{"groups", "all", "users"} {
		svc, _ := newContentModerationModelFilterTestService(t, &ContentModerationConfig{P0Enabled: true, P0Policy: P0Policy{Scope: scope, GroupIDs: []int64{group}}})
		_, ok := svc.p0Scope(ctx, ContentModerationCheckInput{UserID: 11, GroupID: &group})
		require.Equal(t, scope != "users", ok)
		_, ok = svc.p0Scope(ctx, ContentModerationCheckInput{UserID: 11})
		require.Equal(t, scope == "all", ok)
	}
	p := DefaultP0Policy()
	for _, bad := range []string{"", "noop"} {
		p.Mode = bad
		require.Error(t, p.validate())
	}
	p = DefaultP0Policy()
	p.P0 = p.P1
	require.Error(t, p.validate())
}

type p0UsageStub struct {
	P0Store
	got string
}

func (s *p0UsageStub) P0Finish(_ context.Context, _ P0Sample, i, r, w, o int) error {
	s.got = fmt.Sprint(i, r, w, o)
	return nil
}
func TestP0UsageContext(t *testing.T) {
	store := &p0UsageStub{}
	u := P0Usage{Store: store, Sample: P0Sample{UserID: 8, APIKeyID: 18}}
	ctx := CopyP0Usage(u.Bind(context.Background()), context.Background())
	log := &UsageLog{UserID: 8, APIKeyID: 17, InputTokens: 5000, OutputTokens: 2000, CacheReadTokens: 24, CacheCreationTokens: 400}
	recordP0Usage(ctx, log)
	require.Empty(t, store.got)
	log.APIKeyID = 18
	recordP0Usage(ctx, log)
	require.Equal(t, "5000 24 400 2000", store.got)
}
