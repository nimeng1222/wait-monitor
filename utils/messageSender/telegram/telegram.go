package telegram

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wait/wait/utils/httpguard"
	"github.com/wait/wait/utils/messageSender/factory"
)

const maxTelegramResponseBytes = 64 << 10

func newTelegramClient() *http.Client {
	// review-2026-11-30 P2-1/P2-2: enforce SSRF guard, credential redirect origin check,
	// and bounded timeout; honor WAIT_ALLOW_PRIVATE_WEBHOOK for self-hosted Bot API proxies.
	client := httpguard.NewCredentialClient(30 * time.Second)
	if strings.EqualFold(os.Getenv("WAIT_ALLOW_PRIVATE_WEBHOOK"), "true") {
		client.Transport = http.DefaultTransport
	}
	return client
}

type TelegramSender struct {
	Addition
}

func (t *TelegramSender) GetName() string {
	return "telegram"
}

func (t *TelegramSender) GetConfiguration() factory.Configuration {
	return &t.Addition
}

func (t *TelegramSender) Init() error {
	// 初始化逻辑，如果需要的话
	return nil
}

func (t *TelegramSender) Destroy() error {
	// 清理逻辑，如果需要的话
	return nil
}

func (t *TelegramSender) SendTextMessage(message, title string) error {
	// review-2026-11-30 P2-9: escape HTML entities before formatting with parse_mode=HTML
	// so alert text containing <, >, & cannot inject markup or fail Telegram HTML parsing.
	escapedMessage := html.EscapeString(message)
	fullMessage := escapedMessage
	if title != "" {
		fullMessage = fmt.Sprintf("<b>%s</b>\n%s", html.EscapeString(title), escapedMessage)
	}

	if fullMessage == "" {
		return errors.New("message is empty")
	}

	endpoint := t.Addition.Endpoint + t.Addition.BotToken + "/sendMessage"

	data := url.Values{}
	data.Set("chat_id", t.Addition.ChatID)
	data.Set("text", fullMessage)
	data.Set("parse_mode", "HTML")

	// Add message_thread_id if provided
	if t.Addition.MessageThreadID != "" {
		data.Set("message_thread_id", t.Addition.MessageThreadID)
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(data.Encode()))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := newTelegramClient().Do(req)
	if err != nil {
		// review-2026-11-30 P1-6: preserve error chain with %w.
		return fmt.Errorf("failed to send message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram API returned non-OK status: %d", resp.StatusCode)
	}

	var result struct {
		Ok          bool   `json:"ok"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTelegramResponseBytes)).Decode(&result); err != nil {
		return err
	}

	if !result.Ok {
		return fmt.Errorf("telegram API error: %s", result.Description)
	}

	return nil
}

func init() {
	factory.RegisterMessageSender(func() factory.IMessageSender {
		return &TelegramSender{}
	})
}

// 确保实现了 IMessageSender 接口
var _ factory.IMessageSender = (*TelegramSender)(nil)
