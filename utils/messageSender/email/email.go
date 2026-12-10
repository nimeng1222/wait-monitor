package email

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wait/wait/utils/httpguard"
	"github.com/wait/wait/utils/messageSender/factory"
)

const (
	// review-2026-11-30 P2-2: bound SMTP dial and session I/O timeouts.
	smtpDialTimeout = 15 * time.Second
	smtpIOTimeout   = 30 * time.Second
)

// allowPrivateSMTP permits private/loopback SMTP servers only when explicitly
// opted in via WAIT_ALLOW_PRIVATE_SMTP=true or WAIT_ALLOW_PRIVATE_WEBHOOK=true.
// review-2026-12-10 M-H4
func allowPrivateSMTP() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("WAIT_ALLOW_PRIVATE_SMTP")), "true") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("WAIT_ALLOW_PRIVATE_WEBHOOK")), "true")
}

// scrubSMTPError removes raw SMTP hostnames, IPs, and server banners from
// returned errors so internal service banners cannot leak into audit logs.
// review-2026-12-10 M-H4
func scrubSMTPError(stage string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "private/internal addresses are not allowed") {
		return fmt.Errorf("%s: requests to private/internal addresses are not allowed", stage)
	}
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		return fmt.Errorf("%s: SMTP server returned code %d", stage, tpErr.Code)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Errorf("%s: connection timed out", stage)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Errorf("%s: DNS resolution failed", stage)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return fmt.Errorf("%s: network error", stage)
	}
	return fmt.Errorf("%s", stage)
}

type EmailSender struct {
	Addition
}

// loginAuth 是一个更宽松的 SMTP 认证实现,支持更多 SMTP 服务器
// 它不会严格验证服务器主机名,从而兼容微软邮箱、网易邮箱等服务
type loginAuth struct {
	username string
	password string
	host     string
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", []byte{}, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		switch string(fromServer) {
		case "Username:", "User Name":
			return []byte(a.username), nil
		case "Password:", "password:":
			return []byte(a.password), nil
		default:
			// 某些服务器可能发送 base64 编码的提示
			// 尝试返回用户名或密码
			prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
			if strings.Contains(prompt, "user") {
				return []byte(a.username), nil
			}
			return []byte(a.password), nil
		}
	}
	return nil, nil
}

// plainAuthWithoutCheck 是一个不检查主机名的 PlainAuth 实现
// 用于解决某些 SMTP 服务器主机名与配置不匹配的问题
type plainAuthWithoutCheck struct {
	identity string
	username string
	password string
	host     string
}

func (a *plainAuthWithoutCheck) Start(server *smtp.ServerInfo) (string, []byte, error) {
	resp := []byte(a.identity + "\x00" + a.username + "\x00" + a.password)
	return "PLAIN", resp, nil
}

func (a *plainAuthWithoutCheck) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return nil, fmt.Errorf("unexpected server challenge")
	}
	return nil, nil
}

func (e *EmailSender) GetName() string {
	return "email"
}

func (e *EmailSender) GetConfiguration() factory.Configuration {
	return &e.Addition
}

func (e *EmailSender) Init() error {
	return nil
}

func (e *EmailSender) Destroy() error {
	return nil
}

func (e *EmailSender) SendTextMessage(message, title string) error {

	if e.Addition.Host == "" || e.Addition.Sender == "" || e.Addition.Username == "" || e.Addition.Password == "" || e.Addition.Receiver == "" {
		return fmt.Errorf("email sending is not fully configured")
	}

	// 使用更宽松的认证方式,优先尝试 PLAIN,如果失败则尝试 LOGIN
	// 这样可以兼容更多的 SMTP 服务器,包括微软邮箱、网易邮箱等
	var auth smtp.Auth
	if e.Addition.UseLoginAuth {
		// 使用 LOGIN 认证(适用于某些旧的或特殊的 SMTP 服务器)
		auth = &loginAuth{
			username: e.Addition.Username,
			password: e.Addition.Password,
			host:     e.Addition.Host,
		}
	} else {
		// 使用不检查主机名的 PLAIN 认证(适用于大多数现代 SMTP 服务器)
		auth = &plainAuthWithoutCheck{
			identity: "",
			username: e.Addition.Username,
			password: e.Addition.Password,
			host:     e.Addition.Host,
		}
	}

	// Parse sender address (for MAIL FROM and header)
	var senderAddr string
	var senderHeader string
	if addr, err := mail.ParseAddress(e.Addition.Sender); err == nil {
		senderAddr = addr.Address
		senderHeader = addr.String()
	} else {
		// Fallback: use raw string
		senderAddr = e.Addition.Sender
		senderHeader = e.Addition.Sender
	}

	// Parse recipients (support comma-separated list)
	var rcptList []string
	var rcptHeaderParts []string
	if addrs, err := mail.ParseAddressList(e.Addition.Receiver); err == nil {
		for _, a := range addrs {
			rcptList = append(rcptList, a.Address)
			rcptHeaderParts = append(rcptHeaderParts, a.String())
		}
	} else {
		// Fallback simple split
		parts := strings.Split(e.Addition.Receiver, ",")
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if a, err := mail.ParseAddress(p); err == nil {
				rcptList = append(rcptList, a.Address)
				rcptHeaderParts = append(rcptHeaderParts, a.String())
			} else {
				rcptList = append(rcptList, p)
				rcptHeaderParts = append(rcptHeaderParts, p)
			}
		}
	}
	if len(rcptList) == 0 {
		return fmt.Errorf("no valid recipient address parsed")
	}

	fullMsg, err := buildEmailMessage(title, message, senderHeader, strings.Join(rcptHeaderParts, ", "), e.Addition.Host)
	if err != nil {
		return err
	}

	addr := net.JoinHostPort(e.Addition.Host, strconv.Itoa(e.Addition.Port))
	// review-2026-12-10 M-H4: dial SMTP through httpguard.NewDialContext to block
	// SSRF against private/loopback/metadata endpoints by default.
	dialContext := httpguard.NewDialContext(allowPrivateSMTP(), smtpDialTimeout)
	tlsCfg := &tls.Config{ServerName: e.Addition.Host, MinVersion: tls.VersionTLS12}

	sendOverClient := func(c *smtp.Client) error {
		if err = c.Auth(auth); err != nil {
			return scrubSMTPError("failed to authenticate", err)
		}
		if err = c.Mail(senderAddr); err != nil {
			return scrubSMTPError("failed to set sender", err)
		}
		for _, rcpt := range rcptList {
			if err = c.Rcpt(rcpt); err != nil {
				return scrubSMTPError("failed to add recipient", err)
			}
		}
		w, err := c.Data()
		if err != nil {
			return scrubSMTPError("failed to get data writer", err)
		}
		if _, err = w.Write(fullMsg); err != nil {
			return scrubSMTPError("failed to write message", err)
		}
		if err = w.Close(); err != nil {
			return scrubSMTPError("failed to close data writer", err)
		}
		if err = c.Quit(); err != nil {
			return scrubSMTPError("failed to quit SMTP session", err)
		}
		return nil
	}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), smtpDialTimeout)
	defer dialCancel()

	// review-2026-11-30 P2-2 / review-2026-12-10 M-H4: apply SSRF-safe dial + I/O
	// deadlines on all SMTP paths and refuse plaintext auth without active TLS.
	if e.Addition.UseSSL && e.Addition.Port == 465 {
		// Implicit TLS (SMTPS): dial SSRF-validated TCP connection first, then handshake TLS.
		rawConn, err := dialContext(dialCtx, "tcp", addr)
		if err != nil {
			return scrubSMTPError("failed to establish implicit TLS connection", err)
		}
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			_ = rawConn.Close()
			return scrubSMTPError("failed to establish implicit TLS connection", err)
		}
		defer tlsConn.Close()
		_ = tlsConn.SetDeadline(time.Now().Add(smtpIOTimeout))

		c, err := smtp.NewClient(tlsConn, e.Addition.Host)
		if err != nil {
			return scrubSMTPError("failed to create SMTP client over TLS", err)
		}
		defer c.Close()

		return sendOverClient(c)
	}

	rawConn, err := dialContext(dialCtx, "tcp", addr)
	if err != nil {
		return scrubSMTPError("failed to dial SMTP server", err)
	}
	defer rawConn.Close()
	_ = rawConn.SetDeadline(time.Now().Add(smtpIOTimeout))

	c, err := smtp.NewClient(rawConn, e.Addition.Host)
	if err != nil {
		return scrubSMTPError("failed to create SMTP client", err)
	}
	defer c.Close()

	if e.Addition.UseSSL {
		if err = c.StartTLS(tlsCfg); err != nil {
			return scrubSMTPError("failed to start TLS", err)
		}
	} else {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return fmt.Errorf("refusing plaintext SMTP authentication without TLS: server does not support STARTTLS")
		}
		if err = c.StartTLS(tlsCfg); err != nil {
			return scrubSMTPError("failed to upgrade SMTP connection with STARTTLS before authentication", err)
		}
	}
	if _, tlsActive := c.TLSConnectionState(); !tlsActive {
		return fmt.Errorf("refusing plaintext SMTP authentication without active TLS")
	}
	return sendOverClient(c)
}

// 确保实现了 IMessageSender 接口
var _ factory.IMessageSender = (*EmailSender)(nil)

// buildEmailMessage 组装完整的 MIME 消息。
//
// 正文固定按 text/plain 发送，不做"内容包含 <html>/<div> 就按 HTML 发"的
// 嗅探：通知正文包含节点名、探测目标名等可被第三方影响的字符串，嗅探会让
// 这些字符串被邮件客户端当作标记渲染（HTML 注入/钓鱼）。需要 HTML 排版时
// 应使用白名单模板并对所有变量转义，而不是放开原始正文。
// review-2026-10-25 D2
func buildEmailMessage(title, message, senderHeader, receiverHeader, host string) ([]byte, error) {
	// RFC 2047 encode subject if non-ASCII
	encodedSubject := mime.QEncoding.Encode("UTF-8", title)

	// Encode body as quoted-printable to be safe with UTF-8 on servers lacking 8BITMIME
	var bodyBuf bytes.Buffer
	qp := quotedprintable.NewWriter(&bodyBuf)
	if _, err := qp.Write([]byte(message)); err != nil {
		return nil, fmt.Errorf("failed to encode body: %w", err)
	}
	if err := qp.Close(); err != nil {
		return nil, fmt.Errorf("failed to finalize body encoding: %w", err)
	}

	now := time.Now()
	headers := []string{
		"To: " + receiverHeader,
		"From: " + senderHeader,
		"Subject: " + encodedSubject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"Content-Transfer-Encoding: quoted-printable",
		"Date: " + now.Format(time.RFC1123Z),
		fmt.Sprintf("Message-ID: <%d@%s>", now.UnixNano(), host),
	}

	return []byte(strings.Join(headers, "\r\n") + "\r\n\r\n" + bodyBuf.String()), nil
}
