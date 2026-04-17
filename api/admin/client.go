package admin

import (
	"encoding/json"
	"net/http"
	"runtime"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/ws"
)

func AddClient(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Name == "" {
		uuid, token, err := clients.CreateClient()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "success", "uuid": uuid, "token": token})
		return
	}
	uuid, token, err := clients.CreateClientWithName(req.Name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": err.Error()})
		return
	}
	user_uuid, _ := c.Get("uuid")
	auditlog.Log(c.ClientIP(), user_uuid.(string), "create client:"+uuid, "info")
	c.JSON(http.StatusOK, gin.H{"status": "success", "uuid": uuid, "token": token, "message": ""})
}

func EditClient(c *gin.Context) {
	var req = make(map[string]interface{})
	uuid := c.Param("uuid")
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": err.Error()})
		return
	}
	if uuid == "" {
		c.JSON(http.StatusBadRequest, gin.H{"status": "error", "message": "Invalid or missing UUID"})
		return
	}
	req["uuid"] = uuid
	err := clients.SaveClient(req)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": err.Error()})
		return
	}
	user_uuid, _ := c.Get("uuid")
	auditlog.Log(c.ClientIP(), user_uuid.(string), "edit client:"+uuid, "info")
	c.JSON(http.StatusOK, gin.H{"status": "success"})
}

func RemoveClient(c *gin.Context) {
	uuid := c.Param("uuid")
	err := clients.DeleteClient(uuid)
	if err != nil {
		c.JSON(500, gin.H{
			"status": "error",
			"error":  "Failed to delete client" + err.Error(),
		})
		return
	}
	user_uuid, _ := c.Get("uuid")
	auditlog.Log(c.ClientIP(), user_uuid.(string), "delete client:"+uuid, "warn")
	c.JSON(200, gin.H{"status": "success"})
	ws.DeleteConnectedClients(uuid)
	ws.DeleteLatestReport(uuid)
}

// ForceRemoveClient sends an uninstall command to the agent, then removes it from the database.
func ForceRemoveClient(c *gin.Context) {
	uuid := c.Param("uuid")
	if uuid == "" {
		c.JSON(400, gin.H{"status": "error", "message": "Invalid or missing UUID"})
		return
	}

	// Try to uninstall from online agent first
	if client := ws.GetConnectedClients()[uuid]; client != nil {
		uninstallScript := buildUninstallScript()
		taskId := utils.GenerateRandomString(16)
		send := struct {
			Message string `json:"message"`
			Command string `json:"command"`
			TaskId  string `json:"task_id"`
		}{
			Message: "exec",
			Command: uninstallScript,
			TaskId:  taskId,
		}
		payload, _ := json.Marshal(send)
		_ = client.WriteMessage(websocket.TextMessage, payload)
	}

	// Remove from database regardless of online status
	err := clients.DeleteClient(uuid)
	if err != nil {
		c.JSON(500, gin.H{
			"status": "error",
			"error":  "Failed to delete client: " + err.Error(),
		})
		return
	}
	user_uuid, _ := c.Get("uuid")
	auditlog.Log(c.ClientIP(), user_uuid.(string), "force remove client:"+uuid, "warn")
	ws.DeleteConnectedClients(uuid)
	ws.DeleteLatestReport(uuid)
	c.JSON(200, gin.H{"status": "success"})
}

func buildUninstallScript() string {
	if runtime.GOOS == "windows" {
		// Windows uninstall script (PowerShell)
		return `stop-service wait-agent -ErrorAction SilentlyContinue; sc.exe delete wait-agent; Remove-Item -Path "C:\wait" -Recurse -Force -ErrorAction SilentlyContinue`
	}
	// Linux/Unix uninstall script (shell)
	return `systemctl stop wait-agent 2>/dev/null; systemctl disable wait-agent 2>/dev/null; rm -f /etc/systemd/system/wait-agent.service; systemctl daemon-reload 2>/dev/null; rc-service wait-agent stop 2>/dev/null; rc-update del wait-agent default 2>/dev/null; rm -f /etc/init.d/wait-agent; /etc/init.d/wait-agent stop 2>/dev/null; /etc/init.d/wait-agent disable 2>/dev/null; launchctl bootout system /Library/LaunchDaemons/com.wait.wait-agent.plist 2>/dev/null; rm -f /Library/LaunchDaemons/com.wait.wait-agent.plist; rm -rf /opt/wait`
}

func ClearRecord(c *gin.Context) {
	if err := records.DeleteAll(); err != nil {
		c.JSON(500, gin.H{
			"status":  "error",
			"message": "Failed to delete Record" + err.Error(),
		})
		return
	}
	user_uuid, _ := c.Get("uuid")
	auditlog.Log(c.ClientIP(), user_uuid.(string), "clear records", "warn")
	c.JSON(200, gin.H{"status": "success"})
}

func GetClient(c *gin.Context) {
	uuid := c.Param("uuid")
	if uuid == "" {
		c.JSON(400, gin.H{
			"status":  "error",
			"message": "Invalid or missing UUID",
		})
		return
	}

	result, err := clients.GetClientByUUID(uuid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"status":  "error",
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, result)
}

func ListClients(c *gin.Context) {
	cls, err := clients.GetAllClientBasicInfo()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": err.Error()})
		return
	}

	c.JSON(http.StatusOK, cls)
}

func GetClientToken(c *gin.Context) {
	uuid := c.Param("uuid")
	if uuid == "" {
		c.JSON(400, gin.H{
			"status":  "error",
			"message": "Invalid or missing UUID",
		})
		return
	}

	token, err := clients.GetClientTokenByUUID(uuid)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "success", "token": token, "message:": ""})
}
