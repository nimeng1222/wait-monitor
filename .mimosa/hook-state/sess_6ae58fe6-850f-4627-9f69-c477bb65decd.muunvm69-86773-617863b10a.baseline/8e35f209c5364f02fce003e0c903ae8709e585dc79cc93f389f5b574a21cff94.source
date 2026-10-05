package ws

import (
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func UpgradeRequest(c *gin.Context, checkOrigin func(r *http.Request) bool) (*websocket.Conn, error) {
	// 升级到ws
	if !websocket.IsWebSocketUpgrade(c.Request) {
		return nil, fmt.Errorf("require websocket upgrade")
	}
	upgrader := websocket.Upgrader{
		CheckOrigin: checkOrigin,
		// 启用 permessage-deflate 压缩（review-P2 #44）。
		// dashboard 推送的 JSON 文本帧压缩比通常 5-10x（大量重复的 key 名、浮点数），
		// 在跨地域/低带宽场景能显著降低带宽和客户端 CPU（更少的解析）。
		// gorilla 默认阈值 1KB 才压缩，小帧无开销；仅在 negotiate 协商成功时生效。
		EnableCompression: true,
	}
	// Upgrade the HTTP connection to a WebSocket connection
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return nil, err
	}
	return conn, nil
}
