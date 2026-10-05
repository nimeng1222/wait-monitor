package public

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	dbclients "github.com/wait/wait/database/clients"
)

func loadHiddenClientMap() (map[string]bool, error) {
	return dbclients.GetHiddenClientUUIDMap()
}

func requesterCanViewHiddenClients(c *gin.Context) bool {
	return api.GetRole(c) == api.RoleAdmin
}

func loadHiddenClientMapForRequest(c *gin.Context) (map[string]bool, error) {
	if requesterCanViewHiddenClients(c) {
		return map[string]bool{}, nil
	}
	return loadHiddenClientMap()
}

func filterVisibleClientIDs(clientIDs []string, hiddenMap map[string]bool) []string {
	if len(clientIDs) == 0 {
		return nil
	}

	visible := make([]string, 0, len(clientIDs))
	for _, clientID := range clientIDs {
		if hiddenMap[clientID] {
			continue
		}
		visible = append(visible, clientID)
	}

	return visible
}
