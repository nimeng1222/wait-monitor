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
		api.RespondError(c, http.StatusInternalServerError, err.Error())
		return
	}

	hiddenMap, err := loadHiddenClientMapForRequest(c)
	if err != nil {
		api.RespondError(c, http.StatusInternalServerError, "Failed to retrieve hidden client information: "+err.Error())
		return
	}

	publicTasks := make([]PublicPingTask, len(tasks))
	for i, task := range tasks {
		publicTasks[i] = PublicPingTask{
			Id:       task.Id,
			Name:     task.Name,
			Clients:  filterVisibleClientIDs(task.Clients, hiddenMap),
			Type:     task.Type,
			Interval: task.Interval,
		}
	}

	api.RespondSuccess(c, publicTasks)
}
