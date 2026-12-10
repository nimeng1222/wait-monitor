package public

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/tasks"
)

type PublicPingTask struct {
	Id       uint     `json:"id"`
	Name     string   `json:"name"`
	Clients  []string `json:"clients"`
	Type     string   `json:"type"`
	Interval int      `json:"interval"`
}

func GetPublicPingTasks(c *gin.Context) {
	tasks, err := tasks.GetAllPingTasks()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Request failed", err)
		return
	}

	hiddenMap, err := loadHiddenClientMapForRequest(c)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "Failed to retrieve hidden client information", err)
		return
	}

	canViewHidden := requesterCanViewHiddenClients(c)
	publicTasks := make([]PublicPingTask, 0, len(tasks))
	for _, task := range tasks {
		visibleClients := filterVisibleClientIDs(task.Clients, hiddenMap)
		// review-2026-12-10: omit ping tasks whose non-empty client list contains
		// exclusively hidden nodes when queried by non-admin callers.
		if !canViewHidden && len(task.Clients) > 0 && len(visibleClients) == 0 {
			continue
		}
		publicTasks = append(publicTasks, PublicPingTask{
			Id:       task.Id,
			Name:     task.Name,
			Clients:  visibleClients,
			Type:     task.Type,
			Interval: task.Interval,
		})
	}

	api.RespondSuccess(c, publicTasks)
}
