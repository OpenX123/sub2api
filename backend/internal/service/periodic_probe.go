package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// PeriodicProbeScope is a single deployment binding, never a wildcard or list.
// A mode change must never migrate to a different key or group.
type PeriodicProbeScope struct {
	UserID  int64 `json:"user_id"`
	KeyID   int64 `json:"key_id"`
	GroupID int64 `json:"group_id"`
}

func (s PeriodicProbeScope) settingKey() string {
	return fmt.Sprintf("periodic_probe_v1:%d:%d:%d", s.UserID, s.KeyID, s.GroupID)
}

// Existing installations can opt in before a binary-only hot update. No
// implicit scope, automatic settings write or scan of user records on startup.
func (s *SettingService) GetPeriodicProbeBinding(ctx context.Context) (string, error) {
	if s == nil || s.settingRepo == nil {
		return "", nil
	}
	raw, err := s.settingRepo.GetValue(ctx, "periodic_probe_scope_v1")
	if errors.Is(err, ErrSettingNotFound) {
		return "", nil
	}
	return raw, err
}

type PeriodicProbePolicy struct {
	Mode    string `json:"mode"`
	Seconds int    `json:"seconds"`
}

func (p PeriodicProbePolicy) Valid() bool {
	return (p.Mode == "off" || p.Mode == "observe" || p.Mode == "cache") && p.Seconds >= 120 && p.Seconds <= 300
}

func (s *SettingService) GetPeriodicProbePolicy(ctx context.Context, scope PeriodicProbeScope) (PeriodicProbePolicy, error) {
	var p PeriodicProbePolicy
	raw, err := s.settingRepo.GetValue(ctx, scope.settingKey())
	if errors.Is(err, ErrSettingNotFound) {
		return PeriodicProbePolicy{Mode: "cache", Seconds: 300}, nil
	}
	if err != nil {
		return p, err
	}
	if json.Unmarshal([]byte(raw), &p) != nil || !p.Valid() {
		return p, errors.New("invalid periodic probe policy")
	}
	return p, nil
}

func (s *SettingService) SetPeriodicProbePolicy(ctx context.Context, scope PeriodicProbeScope, p PeriodicProbePolicy) error {
	if !p.Valid() {
		return errors.New("invalid periodic probe policy")
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return s.settingRepo.Set(ctx, scope.settingKey(), string(data))
}

// The last-used batch also updates updated_at. Use authentication and route
// identity so ordinary usage neither invalidates a hit nor hides a rotation.
func (a *Account) PeriodicProbeRevision(model string) [32]byte {
	var proxy int64
	if a.ProxyID != nil {
		proxy = *a.ProxyID
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d/%d/%q/%q/%q/%q/%d/", a.ID, proxy, a.Type, a.GetMappedModel(model), a.GetBaseURL(), a.GetCredential("expires_at"), a.GetCredentialAsInt64("_token_version"))
	_, _ = h.Write([]byte(a.GetCredential("access_token")))
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// CanReplayPeriodicProbe runs after normal scheduling and admission. The current
// route may rotate OAuth accounts. The original source must also still be usable.
func (s *GatewayService) CanReplayPeriodicProbe(ctx context.Context, headers http.Header, groupID int64, model string, selected *Account, sourceID int64, revision [32]byte) bool {
	if s == nil || selected == nil || selected.Platform != PlatformAnthropic || selected.Type != AccountTypeOAuth || selected.ParentAccountID != nil ||
		!selected.IsSchedulableForModelWithContext(ctx, model) || !selected.matchesSchedulingGroup(&groupID) ||
		selected.GetMappedModel(model) != model ||
		s.evaluateBetaPolicy(ctx, clientAnthropicBeta(headers), selected, model).blockErr != nil {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var source *Account
	var err error
	if s.accountRepo != nil {
		source, err = s.accountRepo.GetByID(checkCtx, sourceID)
	} else if s.schedulerSnapshot != nil {
		source, err = s.schedulerSnapshot.GetAccount(checkCtx, sourceID)
	}
	if err != nil || source == nil || source.ID != sourceID || source.Platform != PlatformAnthropic ||
		source.Type != AccountTypeOAuth || source.ParentAccountID != nil || !source.matchesSchedulingGroup(&groupID) ||
		!source.IsSchedulableForModelWithContext(checkCtx, model) || !source.IsModelSupported(model) ||
		source.PeriodicProbeRevision(model) != revision || s.isStickyAccountUpstreamRestricted(checkCtx, &groupID, source, model) {
		return false
	}
	// Never apply a threshold or pause an account as a side effect of reading cache health.
	now := time.Now()
	if expiry := source.GetCredentialAsTime("expires_at"); expiry != nil && !expiry.After(now) {
		return false
	}
	if s.settingService != nil && EvaluateAccountSchedulingThreshold(source, s.settingService.GetAccountSchedulingThresholds(checkCtx), now).ShouldPause {
		return false
	}
	return checkCtx.Err() == nil
}
