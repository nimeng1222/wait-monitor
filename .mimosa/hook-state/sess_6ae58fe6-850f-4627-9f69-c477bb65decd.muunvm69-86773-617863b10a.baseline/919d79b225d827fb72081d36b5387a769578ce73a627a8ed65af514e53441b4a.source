package public

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	dmonitoring "github.com/wait/wait/database/monitoring"
)

// GetPublicIncidentSummary exposes only aggregate health. It deliberately
// omits source names, IDs, node UUIDs, targets, model names, and error text.
func GetPublicIncidentSummary(c *gin.Context) {
	summary, err := dmonitoring.GetIncidentSummary(false)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to load status summary", err)
		return
	}
	api.RespondSuccess(c, gin.H{
		"open":             summary.Open,
		"critical":         summary.Critical,
		"warning":          summary.Warning,
		"info":             summary.Info,
		"last_resolved_at": summary.LastResolvedAt,
	})
}
