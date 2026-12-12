package handler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUserP0RetryIsolation(t *testing.T) {
	tracker := p0Tracker{windows: make(map[p0Fingerprint]p0Window)}
	now := time.Unix(123, 0)
	key := p0Fingerprint{userID: 42}
	for i := 1; i < p0Threshold; i++ {
		tracker.record(key, now)
	}
	require.LessOrEqual(t, tracker.cooldown(key, now), time.Duration(0))
	tracker.record(key, now)
	require.Equal(t, time.Minute, tracker.cooldown(key, now))
	other := key
	other.body[0] = 1
	require.LessOrEqual(t, tracker.cooldown(other, now), time.Duration(0))
	require.LessOrEqual(t, tracker.cooldown(p0Fingerprint{userID: 43}, now), time.Duration(0))
	tracker.record(key, now.Add(30*time.Second))
	require.Zero(t, tracker.cooldown(key, now.Add(time.Minute)))
	tracker.record(key, now.Add(time.Minute))
	require.LessOrEqual(t, tracker.cooldown(key, now.Add(time.Minute)), time.Duration(0))
}
