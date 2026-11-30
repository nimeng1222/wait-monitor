package bark

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wait/wait/utils/httpguard"
	"github.com/wait/wait/utils/messageSender/factory"
)

const maxBarkResponseBytes = 64 << 10

func newBarkClient() *http.Client {
	// review-2026-11-30 P2-1/P2-2: SSRF protection + timeout via httpguard.NewCredentialClient.
	client := httpguard.NewCredentialClient(30 * time.Second)
	if strings.EqualFold(os.Getenv("WAIT_ALLOW_PRIVATE_WEBHOOK"), "true") {
		client.Transport = http.DefaultTransport
	}
	return client
}

type BarkSender struct {
	Addition
}

func (b *BarkSender) GetName() string {
	return "bark"
}

func (b *BarkSender) GetConfiguration() factory.Configuration {
	return &b.Addition
}

func (b *BarkSender) Init() error {
	// 验证 ServerURL 格式
	if b.Addition.ServerURL != "" {
		if _, err := url.Parse(b.Addition.ServerURL); err != nil {
			return fmt.Errorf("invalid server URL: %v", err)
		}
	}
	return nil
}

func (b *BarkSender) Destroy() error {
	return nil
}

func (b *BarkSender) SendTextMessage(message, title string) error {
	if b.Addition.DeviceKey == "" {
		return fmt.Errorf("device key is required")
	}

	if message == "" {
		return fmt.Errorf("message is empty")
	}

	// 准备请求数据
	payload := map[string]interface{}{
		"body":       message,
		"device_key": b.Addition.DeviceKey,
	}

	// 如果有标题，添加标题
	if title != "" {
		payload["title"] = title
	}

	// 添加可选参数
	if b.Addition.Icon != "" {
		payload["icon"] = b.Addition.Icon
	}

	if b.Addition.Level != "" {
		payload["level"] = b.Addition.Level
	}

	// 序列化 JSON
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal payload: %v", err)
	}

	// 构建请求 URL
	serverURL := b.Addition.ServerURL
	if serverURL == "" {
		serverURL = "https://api.day.app"
	}

	// 确保 URL 以正确的格式结尾
	serverURL = strings.TrimRight(serverURL, "/")
	requestURL := fmt.Sprintf("%s/push", serverURL)

	// 发送 HTTP POST 请求
	req, err := http.NewRequest(http.MethodPost, requestURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := newBarkClient().Do(req)
	if err != nil {
		// review-2026-11-30 P1-6: preserve error chain with %w.
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	// 检查响应状态
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bark API returned non-OK status: %d", resp.StatusCode)
	}

	// 解析响应
	var result struct {
		Code    int         `json:"code"`
		Message string      `json:"message"`
		Data    interface{} `json:"data"`
	}

	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBarkResponseBytes)).Decode(&result); err != nil {
		// 如果解析失败，认为发送成功（某些 Bark 服务器可能返回纯文本）
		return nil
	}

	// 检查 Bark API 响应
	if result.Code != 200 {
		return fmt.Errorf("bark API error (code: %d): %s", result.Code, result.Message)
	}

	return nil
}

// 确保实现了 IMessageSender 接口
var _ factory.IMessageSender = (*BarkSender)(nil)
