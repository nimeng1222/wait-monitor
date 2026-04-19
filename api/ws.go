package api

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/common"
	"github.com/wait/wait/config"
	dbclients "github.com/wait/wait/database/clients"
	"github.com/wait/wait/ws"
)

var (
	hiddenClientMapLoader = dbclients.GetHiddenClientUUIDMap
	hiddenClientMapNow    = time.Now
	hiddenClientMapTTL    = 30 * time.Second

	hiddenClientMapCacheMu        sync.RWMutex
	hiddenClientMapCache          map[string]bool
	hiddenClientMapCacheExpiresAt time.Time
)

func cloneHiddenClientMap(input map[string]bool) map[string]bool {
	if len(input) == 0 {
		return map[string]bool{}
	}
	cloned := make(map[string]bool, len(input))
	for key, value := range input {
		cloned[key] = value
	}
	return cloned
}

func getHiddenClientUUIDMapCached() (map[string]bool, error) {
	now := hiddenClientMapNow()

	hiddenClientMapCacheMu.RLock()
	if hiddenClientMapCache != nil && now.Before(hiddenClientMapCacheExpiresAt) {
		cached := cloneHiddenClientMap(hiddenClientMapCache)
		hiddenClientMapCacheMu.RUnlock()
		return cached, nil
	}
	hiddenClientMapCacheMu.RUnlock()

	loaded, err := hiddenClientMapLoader()
	if err != nil {
		return nil, err
	}
	cloned := cloneHiddenClientMap(loaded)

	hiddenClientMapCacheMu.Lock()
	hiddenClientMapCache = cloneHiddenClientMap(cloned)
	hiddenClientMapCacheExpiresAt = now.Add(hiddenClientMapTTL)
	hiddenClientMapCacheMu.Unlock()

	return cloned, nil
}

func sanitizeClientReport(report *common.Report) common.Report {
	if report == nil {
		return common.Report{}
	}

	sanitized := *report
	if report.GPU != nil {
		gpuCopy := *report.GPU
		if report.GPU.DetailedInfo != nil {
			gpuCopy.DetailedInfo = append([]common.GPUDeviceInfo(nil), report.GPU.DetailedInfo...)
		}
		sanitized.GPU = &gpuCopy
	}

	sanitized.UUID = ""
	if sanitized.CPU.Usage == 0 {
		sanitized.CPU.Usage = 0.01
	}

	return sanitized
}

func GetClients(c *gin.Context) {
	// 升级到ws
	if !websocket.IsWebSocketUpgrade(c.Request) {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Require WebSocket upgrade"})
		return
	}

	hiddenMap := map[string]bool{}
	isAdmin := GetRole(c) == RoleAdmin
	if !isAdmin {
		var err error
		hiddenMap, err = getHiddenClientUUIDMapCached()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "error": "Failed to retrieve hidden client information: " + err.Error()})
			return
		}
	}

	AllowCors, _ := config.GetAs[bool](config.AllowCorsKey, false)
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			if AllowCors {
				return true
			}
			return ws.CheckOrigin(r)
		},
	}
	// Upgrade the HTTP connection to a WebSocket connection
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "error": "Failed to upgrade to WebSocket." + err.Error()})
		return
	}
	defer conn.Close()

	// 请求
	for {
		var resp struct {
			Online []string                 `json:"online"` // 已建立连接的客户端uuid列表
			Data   map[string]common.Report `json:"data"`   // 最后上报的数据
		}

		resp.Online = []string{}
		resp.Data = map[string]common.Report{}

		_, data, err := conn.ReadMessage()
		if err != nil {
			//log.Println("Error reading message:", err)
			return
		}
		message := string(data)
		currentHiddenMap := hiddenMap
		if !isAdmin {
			currentHiddenMap, err = getHiddenClientUUIDMapCached()
			if err != nil {
				conn.WriteJSON(gin.H{"status": "error", "error": "Failed to retrieve hidden client information: " + err.Error()})
				return
			}
			hiddenMap = currentHiddenMap
		}

		uuID := ""
		if message != "get" { // 非请求全部内容
			if strings.HasPrefix(message, "get ") {
				uuID = strings.TrimSpace(strings.TrimPrefix(message, "get "))
			} else {
				conn.WriteJSON(gin.H{"status": "error", "error": "Invalid message"})
				continue
			}
		}

		// 在线客户端uuid列表（WebSocket 与非 WebSocket）
		for _, key := range ws.GetAllOnlineUUIDs() {
			if currentHiddenMap[key] {
				continue
			}
			if uuID != "" && key != uuID {
				continue
			}
			resp.Online = append(resp.Online, key)
		}

		//过往节点数据信息
		for key, report := range ws.GetLatestReport() {
			if currentHiddenMap[key] {
				continue
			}
			if uuID != "" && key != uuID {
				continue
			}

			resp.Data[key] = sanitizeClientReport(report)
		}

		err = conn.WriteJSON(gin.H{"status": "success", "data": resp})
		if err != nil {
			return
		}
	}
}
