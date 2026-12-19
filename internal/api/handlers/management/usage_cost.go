package management

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagecost"
)

// GetUsageCost returns the API-equivalent cost report for ?days=N (default 7).
func (h *Handler) GetUsageCost(c *gin.Context) {
	if h == nil || h.usageCost == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage cost unavailable"})
		return
	}
	days, _ := strconv.Atoi(c.Query("days"))
	maxDays := int(usagecost.Retention / (24 * time.Hour))
	if days <= 0 {
		days = 7
	}
	days = min(days, maxDays)
	var keyNames map[string]string
	if cfg := h.configSnapshot(); cfg != nil {
		keyNames = cfg.APIKeyNames
	}
	c.JSON(http.StatusOK, h.usageCost.QueryFiltered(time.Now().Truncate(time.Hour).Add(-time.Duration(days*24-1)*time.Hour), keyNames, c.Query("provider"), c.Query("key_id")))
}
