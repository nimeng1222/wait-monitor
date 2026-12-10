package email

import (
	"bufio"
	"bytes"
	"mime/quotedprintable"
	"net"
	"strconv"
	"strings"
	"testing"
)

// 通知正文固定按 text/plain 发送，禁止"内容含 HTML 标记就改用 text/html"
// 的嗅探——节点名/探测目标名等字符串可能被第三方影响（review-2026-10-25 D2）。
func TestBuildEmailMessageAlwaysUsesPlainText(t *testing.T) {
	payloads := []string{
		"普通告警：节点 core-1 CPU 95%",
		`<div onclick="alert(1)">节点 22 离线</div>`,
		"<!DOCTYPE html><html><body>fake</body></html>",
		"<html><img src=x onerror=alert(1)>",
	}
	for _, body := range payloads {
		msg, err := buildEmailMessage("告警", body, "Wait <wait@example.com>", "admin@example.com", "smtp.example.com")
		if err != nil {
			t.Fatalf("build message: %v", err)
		}
		headerPart := string(bytes.SplitN(msg, []byte("\r\n\r\n"), 2)[0])
		if !strings.Contains(headerPart, "Content-Type: text/plain; charset=UTF-8") {
			t.Fatalf("payload %q produced non-plain-text content type:\n%s", body, headerPart)
		}
		if strings.Contains(strings.ToLower(headerPart), "text/html") {
			t.Fatalf("payload %q leaked text/html content type", body)
		}
		// 正文必须原样保留（quoted-printable 编码后解码仍等于原始字符串）。
		encodedBody := bytes.SplitN(msg, []byte("\r\n\r\n"), 2)[1]
		decoded, err := readQuotedPrintable(encodedBody)
		if err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if decoded != body {
			t.Fatalf("body changed: got %q want %q", decoded, body)
		}
	}
}

func readQuotedPrintable(data []byte) (string, error) {
	reader := quotedprintable.NewReader(bytes.NewReader(data))
	var out bytes.Buffer
	if _, err := out.ReadFrom(reader); err != nil {
		return "", err
	}
	return out.String(), nil
}

// TestEmailSenderRefusesPlaintextAuthWithoutSTARTTLS verifies review-2026-11-30 P2-2:
// when UseSSL=false and the server does not advertise STARTTLS, credentials must
// never be sent in plaintext over the wire.
func TestEmailSenderRefusesPlaintextAuthWithoutSTARTTLS(t *testing.T) {
	t.Setenv("WAIT_ALLOW_PRIVATE_SMTP", "true")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	authReceived := make(chan bool, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			authReceived <- false
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("220 fake.smtp ESMTP\r\n"))
		sc := bufio.NewScanner(conn)
		sawAuth := false
		for sc.Scan() {
			line := sc.Text()
			upper := strings.ToUpper(line)
			switch {
			case strings.HasPrefix(upper, "EHLO"):
				_, _ = conn.Write([]byte("250-fake.smtp\r\n250 AUTH PLAIN LOGIN\r\n"))
			case strings.HasPrefix(upper, "AUTH"):
				sawAuth = true
				_, _ = conn.Write([]byte("535 rejected\r\n"))
			case strings.HasPrefix(upper, "QUIT"):
				_, _ = conn.Write([]byte("221 bye\r\n"))
				authReceived <- sawAuth
				return
			default:
				_, _ = conn.Write([]byte("250 OK\r\n"))
			}
		}
		authReceived <- sawAuth
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	sender := &EmailSender{
		Addition: Addition{
			Host:     host,
			Port:     port,
			Username: "user@example.com",
			Password: "super-secret-password",
			Sender:   "user@example.com",
			Receiver: "dest@example.com",
			UseSSL:   false,
		},
	}

	err = sender.SendTextMessage("body", "title")
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("expected STARTTLS refusal error, got %v", err)
	}
	if <-authReceived {
		t.Fatal("SMTP client sent AUTH credentials over a plaintext connection")
	}
}

// review-2026-12-10 M-H4: SMTP sender blocks loopback/private targets by default
// for both STARTTLS and implicit TLS (465), allows them only with explicit env override,
// and scrubs raw SMTP host/banner strings from returned errors.
func TestEmailSenderBlocksPrivateTargetsAndScrubsErrors(t *testing.T) {
	t.Setenv("WAIT_ALLOW_PRIVATE_SMTP", "")
	t.Setenv("WAIT_ALLOW_PRIVATE_WEBHOOK", "")

	for _, useSSL := range []bool{false, true} {
		sender := &EmailSender{
			Addition: Addition{
				Host:     "127.0.0.1",
				Port:     465,
				Username: "user@example.com",
				Password: "secret",
				Sender:   "user@example.com",
				Receiver: "dest@example.com",
				UseSSL:   useSSL,
			},
		}
		err := sender.SendTextMessage("body", "title")
		if err == nil || !strings.Contains(err.Error(), "private/internal") {
			t.Fatalf("useSSL=%v: expected private/internal block, got %v", useSSL, err)
		}
	}

	// Verify banner scrubbing removes raw internal SMTP banner/host details.
	t.Setenv("WAIT_ALLOW_PRIVATE_SMTP", "true")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("421 internal-mx-01.corp.local ESMTP secret-banner-999\r\n"))
	}()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	sender := &EmailSender{
		Addition: Addition{
			Host:     host,
			Port:     port,
			Username: "user@example.com",
			Password: "secret",
			Sender:   "user@example.com",
			Receiver: "dest@example.com",
			UseSSL:   false,
		},
	}
	err = sender.SendTextMessage("body", "title")
	if err == nil {
		t.Fatal("expected error from rejecting SMTP banner")
	}
	if strings.Contains(err.Error(), "internal-mx-01") || strings.Contains(err.Error(), "secret-banner-999") {
		t.Fatalf("SMTP error leaked internal banner: %v", err)
	}
}
