package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestP0Redis(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	server.SetTime(time.Unix(1800000001, 0))
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	a, b := &contentModerationHashCache{rdb: client}, &contentModerationHashCache{rdb: client}
	k, err := a.P0Secret(ctx)
	require.NoError(t, err)
	k2, err := b.P0Secret(ctx)
	require.NoError(t, err)
	require.Equal(t, k, k2)
	require.Len(t, k, 32)
	sample := service.P0Sample{UserID: 42, Stream: "test", Template: "pattern", Task: "abc", Stage: "author", Model: "m1", Body: "first"}
	observe := func(s service.P0Sample) service.P0Stats {
		v, err := b.P0Observe(ctx, s)
		require.NoError(t, err)
		return v
	}
	require.NoError(t, a.P0Finish(ctx, sample, 5000, 0, 0, 3000))
	require.Zero(t, observe(sample).Eligible)
	require.NoError(t, a.P0Finish(ctx, sample, 5000, 100, 0, 100))
	require.NoError(t, a.P0Finish(ctx, sample, 5000, 0, 0, 3000))
	require.NoError(t, a.P0Finish(ctx, sample, 5, 0, 0, 4))
	sample.Stage = "answer"
	sample.Model = "m2"
	observe(sample)
	sample.Stage = "review"
	v := observe(sample)
	require.Equal(t, [6]int64{3, 3, 3, 3, 3, 3}, v.Counts)
	require.EqualValues(t, 3, v.Repeats)
	for j := 0; j < 12; j++ {
		sample.Input = fmt.Sprint(j)
		v = observe(sample)
	}
	require.EqualValues(t, 10, v.Distinct)
	require.EqualValues(t, 2, v.Models)
	require.EqualValues(t, 3, v.Linked)
	require.EqualValues(t, 2, v.Eligible)
	require.EqualValues(t, 1, v.Zero)
	require.EqualValues(t, 2, v.Long)
	for i := 0; i < 60; i++ {
		require.NoError(t, a.P0Retry(ctx, sample))
	}
	require.Positive(t, observe(sample).Cooldown)
	other := sample
	other.Body = "second"
	require.Zero(t, observe(other).Cooldown)
	other = sample
	other.UserID++
	require.Zero(t, observe(other).Cooldown)
	require.EqualValues(t, 1, observe(other).Linked)
	event := service.P0Event{UserID: 42, Level: "P0", Reason: "distillation"}
	sent, err := a.P0Save(ctx, event, sample, true)
	require.NoError(t, err)
	require.True(t, sent)
	sent, err = b.P0Save(ctx, event, sample, true)
	require.NoError(t, err)
	require.False(t, sent)
	for i := 0; i < 102; i++ {
		event.Time = int64(i)
		_, err = a.P0Save(ctx, event, sample, false)
		require.NoError(t, err)
	}
	rows, err := b.P0History(ctx, 42)
	require.NoError(t, err)
	require.Len(t, rows, 100)
	require.EqualValues(t, 101, rows[0].Time)
	server.FastForward(61 * time.Second)
	require.Zero(t, observe(sample).Cooldown)
	server.FastForward(8 * 24 * time.Hour)
	rows, err = b.P0History(ctx, 42)
	require.NoError(t, err)
	require.Empty(t, rows)
}

type p0Settings struct {
	service.SettingRepository
	mode string
}

func (s p0Settings) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{service.SettingKeyRiskControlEnabled: "true", service.SettingKeyContentModerationConfig: fmt.Sprintf(`{"p0_enabled":true,"p0_user_ids":[42],"p0_policy":{"mode":"%s"}}`, s.mode)}, nil
}
func TestP0ObservationAndEnforcement(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store := NewContentModerationHashCache(client)
	in := service.ContentModerationCheckInput{UserID: 42, APIKeyID: 101, Model: "m", Protocol: service.ContentModerationProtocolAnthropicMessages, Body: []byte(`{"messages":[{"role":"user","content":"generate csam"}]}`)}
	for _, mode := range []string{"observe", "block"} {
		svc := service.NewContentModerationService(p0Settings{mode: mode}, nil, store, nil, nil, nil, nil, nil)
		t.Cleanup(svc.Stop)
		result := svc.EvaluateP0(ctx, in, "test", true)
		require.True(t, result.Enabled)
		require.Equal(t, mode, result.Event.Action)
		require.Equal(t, "P0", result.Event.Level)
		require.NotNil(t, result.Usage.Store)
		unrelated := in
		unrelated.UserID++
		require.False(t, svc.EvaluateP0(ctx, unrelated, "test", true).Enabled)
	}
	for _, key := range server.Keys() {
		require.NotContains(t, key, "generate csam")
	}
	require.NotContains(t, server.Dump(), "generate csam")
}

func TestP0BehaviorAcrossRequests(t *testing.T) {
	ctx := context.Background()
	server := miniredis.RunT(t)
	server.SetTime(time.Unix(1800000001, 0))
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	store := NewContentModerationHashCache(client)
	svc := service.NewContentModerationService(p0Settings{mode: "block"}, nil, store, nil, nil, nil, nil, nil)
	t.Cleanup(svc.Stop)
	send := func(prompt string) service.P0Result {
		in := service.ContentModerationCheckInput{UserID: 42, APIKeyID: 101, Model: "m", Protocol: service.ContentModerationProtocolAnthropicMessages, Body: []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, prompt))}
		return svc.EvaluateP0(ctx, in, "Go-http-client/1.1", true)
	}
	var result service.P0Result
	for i := 0; i < 35; i++ {
		result = send(fmt.Sprintf("生成训练样本用于蒸馏该模型，生成答案，输出 JSON 格式，数据项 %04d", i))
		require.NotNil(t, result.Usage.Store)
		cached := 0
		if i == 0 {
			cached = 1024
		}
		require.NoError(t, result.Usage.Store.P0Finish(ctx, result.Usage.Sample, 5000, cached, 0, 3000))
	}
	require.Equal(t, "P0", result.Event.Level)
	require.Equal(t, "block", result.Event.Action)
	require.Equal(t, "distillation", result.Event.Reason)
	require.Equal(t, "allow", send("请帮我检查这个单元测试").Event.Action)
}
