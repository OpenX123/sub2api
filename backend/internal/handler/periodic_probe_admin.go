package handler

import (
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

type periodicProbeStatus struct {
	service.PeriodicProbeScope
	service.PeriodicProbePolicy
	periodicStats
	Model string `json:"model"`
	Ready bool   `json:"ready"`
}

func (g *periodicProbe) status() periodicProbeStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	return periodicProbeStatus{
		PeriodicProbeScope: g.scope, PeriodicProbePolicy: g.policy, periodicStats: g.stats, Model: periodicModel,
		Ready: g.cached != nil && g.now().Before(g.cached.expires) && g.now().Sub(g.last) <= 70*time.Second,
	}
}

func (h *GatewayHandler) GetPeriodicProbe(c *gin.Context) {
	if h == nil || h.periodicProbe == nil {
		response.Success(c, gin.H{"configured": false})
		return
	}
	response.Success(c, h.periodicProbe.status())
}

func (h *GatewayHandler) UpdatePeriodicProbe(c *gin.Context) {
	if h == nil || h.periodicProbe == nil || h.settingService == nil {
		response.NotFound(c, "Periodic probe is not configured")
		return
	}
	var input struct {
		service.PeriodicProbeScope
		service.PeriodicProbePolicy
		Clear bool `json:"clear"`
	}
	g := h.periodicProbe
	if c.ShouldBindJSON(&input) != nil || input.PeriodicProbeScope != g.scope || (!input.Clear && !input.Valid()) {
		response.BadRequest(c, "Invalid probe scope or policy")
		return
	}
	// Serialize admin saves independently of the hot path. Clearing never changes policy.
	g.adminMu.Lock()
	defer g.adminMu.Unlock()
	if !input.Clear {
		if err := h.settingService.SetPeriodicProbePolicy(c.Request.Context(), g.scope, input.PeriodicProbePolicy); err != nil {
			response.Error(c, http.StatusInternalServerError, "Cannot persist probe policy")
			return
		}
	}
	g.mu.Lock()
	if !input.Clear {
		g.policy = input.PeriodicProbePolicy
	}
	g.resetLocked()
	g.mu.Unlock()
	response.Success(c, g.status())
}
