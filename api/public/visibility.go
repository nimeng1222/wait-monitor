package public

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	dbclients "github.com/wait/wait/database/clients"
)

func loadHiddenClientMap() (map[string]bool, error) {
	// review-2026-12-10: reuse cached hidden client set invalidated on client mutations.
	cached, err := dbclients.GetHiddenClientUUIDMapCached()
	if err != nil {
		return nil, err
	}
	hidden := make(map[string]bool, len(cached))
	for uuid := range cached {
		hidden[uuid] = true
	}
	return hidden, nil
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
