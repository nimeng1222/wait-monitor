package config

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
)

// waitForConfigSubscribers waits for async config event subscribers to finish.
// StoreAPIKey publishes a config event whose subscriber resets the API key
// cache asynchronously; without waiting, that reset can land after the first
// ValidateAPIKey call and cause an extra DB query (observed as 2 instead of 1).
func waitForConfigSubscribers(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		subscriberWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for config subscribers")
	}
}

// review-2026-12-10: verify API key & auto-discovery key strength validators,
// configured status helpers, and thread-safe api_key_hash caching + invalidation.
func TestAPIKeyStrengthConfiguredAndCache(t *testing.T) {
	if err := ValidateAPIKeyStrength(""); err == nil {
		t.Fatal("expected empty api_key to fail strength check")
	}
	if err := ValidateAPIKeyStrength(strings.Repeat("a", MinAPIKeyLength-1)); err == nil {
		t.Fatalf("expected %d-char api_key to fail strength check", MinAPIKeyLength-1)
	}
	if err := ValidateAPIKeyStrength(strings.Repeat("a", MinAPIKeyLength) + "\n"); err != nil {
		// trailing newline is trimmed by TrimSpace -> still 32 chars; internal control char must fail.
		t.Fatalf("unexpected error on trimmed 32-char key: %v", err)
	}
	if err := ValidateAPIKeyStrength(strings.Repeat("a", 16) + "\x00" + strings.Repeat("b", 16)); err == nil {
		t.Fatal("expected control character in api_key to fail")
	}
	if err := ValidateAPIKeyStrength(strings.Repeat("k", MinAPIKeyLength)); err != nil {
		t.Fatalf("expected valid 32-char api_key to pass, got %v", err)
	}

	if err := ValidateAutoDiscoveryKeyStrength(strings.Repeat("d", MinAutoDiscoveryKeyLength-1)); err == nil {
		t.Fatalf("expected %d-char auto_discovery_key to fail", MinAutoDiscoveryKeyLength-1)
	}
	if err := ValidateAutoDiscoveryKeyStrength(strings.Repeat("d", MinAutoDiscoveryKeyLength)); err != nil {
		t.Fatalf("expected valid 16-char auto_discovery_key to pass, got %v", err)
	}

	testDB := setupConfigTestDB(t)
	ResetAPIKeyCache()

	if IsAPIKeyConfigured() {
		t.Fatal("expected IsAPIKeyConfigured=false on fresh DB")
	}
	if IsAutoDiscoveryKeyConfigured() {
		t.Fatal("expected IsAutoDiscoveryKeyConfigured=false on fresh DB")
	}

	key1 := strings.Repeat("A", MinAPIKeyLength)
	key2 := strings.Repeat("B", MinAPIKeyLength)
	if err := StoreAPIKey(key1); err != nil {
		t.Fatalf("StoreAPIKey: %v", err)
	}
	if !IsAPIKeyConfigured() {
		t.Fatal("expected IsAPIKeyConfigured=true after StoreAPIKey")
	}
	if err := Set(AutoDiscoveryKeyKey, strings.Repeat("D", MinAutoDiscoveryKeyLength)); err != nil {
		t.Fatalf("Set auto_discovery_key: %v", err)
	}
	if !IsAutoDiscoveryKeyConfigured() {
		t.Fatal("expected IsAutoDiscoveryKeyConfigured=true after Set")
	}

	// Count DB queries across repeated ValidateAPIKey calls: should hit cache after first lookup.
	waitForConfigSubscribers(t)
	ResetAPIKeyCache()
	var queryCount atomic.Int64
	cbName := "count_apikey_selects_review_20261210"
	if err := testDB.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "configs" {
			queryCount.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testDB.Callback().Query().Remove(cbName) })

	for i := 0; i < 10; i++ {
		valid, migrated, err := ValidateAPIKey(key1)
		if err != nil || !valid || migrated {
			t.Fatalf("ValidateAPIKey call %d failed: valid=%v migrated=%v err=%v", i, valid, migrated, err)
		}
	}
	if got := queryCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 DB query for 10 cached ValidateAPIKey calls, got %d", got)
	}

	// Rotation invalidates cache synchronously.
	if err := StoreAPIKey(key2); err != nil {
		t.Fatalf("StoreAPIKey key2: %v", err)
	}
	if valid, _, err := ValidateAPIKey(key1); err != nil || valid {
		t.Fatalf("old key still accepted after rotation: valid=%v err=%v", valid, err)
	}
	if valid, _, err := ValidateAPIKey(key2); err != nil || !valid {
		t.Fatalf("new key rejected after rotation: valid=%v err=%v", valid, err)
	}
}

// review-2026-12-10: verify strict HTML tokenizer allowlist in ValidateCustomHTML.
func TestValidateCustomHTMLAllowlist(t *testing.T) {
	allowed := []struct {
		name string
		html string
	}{
		{"empty", ""},
		{"whitespace", "   \n\t  "},
		{"plain text", "Status page footer"},
		{"meta author", `<meta name="author" content="Wait Ops">`},
		{"meta theme-color", `<meta name="theme-color" content="#0f172a" />`},
		{"title", `<title>My Status Page</title>`},
		{"favicon link", `<link rel="icon" href="/favicon.ico" type="image/x-icon">`},
		{"shortcut icon", `<link rel="shortcut icon" href="/assets/icon.png">`},
		{"apple touch icon", `<link rel="apple-touch-icon" href="/apple-icon.png" sizes="180x180">`},
		{"footer markup", `<footer class="site-footer"><p>Powered by <strong>Wait</strong> &mdash; <a href="/status" rel="noopener" target="_blank">Status</a></p></footer>`},
		{"mailto link", `<a href="mailto:ops@example.com">Contact</a>`},
		{"fragment link", `<a href="#top">Top</a>`},
		{"relative image", `<img src="/assets/logo.png" alt="Logo" width="32" height="32">`},
		{"safe inline style", `<div class="banner" style="color:#666; text-align:center; padding:8px">Notice</div>`},
		{"headings and lists", `<section><h2>Links</h2><ul><li><code>ok</code></li></ul></section>`},
		{"safe html comment", `<!-- footer note --><p>ok</p>`},
	}

	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			if err := ValidateCustomHTML(tc.html); err != nil {
				t.Fatalf("expected valid custom HTML %q to pass, got %v", tc.html, err)
			}
		})
	}

	rejected := []struct {
		name string
		html string
	}{
		{"script tag", `<script>alert(1)</script>`},
		{"uppercase script", `<SCRIPT>alert(1)</SCRIPT>`},
		{"form tag", `<form action="/steal"><input name="pw"><button>Go</button></form>`},
		{"input tag", `<input type="text">`},
		{"button tag", `<button>Click</button>`},
		{"base tag", `<base href="https://evil.example/">`},
		{"iframe tag", `<iframe src="/x"></iframe>`},
		{"iframe srcdoc", `<iframe srcdoc="<script>alert(1)</script>"></iframe>`},
		{"object tag", `<object data="/x"></object>`},
		{"embed tag", `<embed src="/x">`},
		{"svg tag", `<svg onload="alert(1)"></svg>`},
		{"svg nested script", `<svg><script>alert(1)</script></svg>`},
		{"math tag", `<math><mi>x</mi></math>`},
		{"style tag", `<style>body{display:none}</style>`},
		{"template tag", `<template><script>alert(1)</script></template>`},
		{"noscript tag", `<noscript><img src=x onerror=alert(1)></noscript>`},
		{"meta http-equiv refresh", `<meta http-equiv="refresh" content="0;url=https://evil.example">`},
		{"meta without name", `<meta content="foo">`},
		{"meta charset", `<meta charset="utf-8">`},
		{"link stylesheet", `<link rel="stylesheet" href="/evil.css">`},
		{"link external icon", `<link rel="icon" href="https://evil.example/favicon.ico">`},
		{"link protocol-relative icon", `<link rel="icon" href="//evil.example/favicon.ico">`},
		{"link duplicate rel bypass", `<link rel="icon" rel="stylesheet" href="/evil.css">`},
		{"anchor duplicate href bypass", `<a href="/ok" href="javascript:alert(1)">x</a>`},
		{"onclick event", `<div onclick="alert(1)"></div>`},
		{"img onerror", `<img src="/ok.png" onerror="alert(1)">`},
		{"javascript href", `<a href="javascript:alert(1)">x</a>`},
		{"entity-encoded javascript href", `<a href="&#x6a;avascript:alert(1)">x</a>`},
		{"tab-obfuscated javascript href", "<a href=\"java\tscript:alert(1)\">x</a>"},
		{"data href", `<a href="data:text/html,<script>alert(1)</script>">x</a>`},
		{"vbscript href", `<a href="vbscript:msgbox(1)">x</a>`},
		{"external img src", `<img src="https://example.com/x.png" />`},
		{"protocol-relative img src", `<img src="//example.com/x.png" />`},
		{"data img src", `<img src="data:image/svg+xml,<svg/>">`},
		{"external anchor href", `<a href="https://evil.example/phish">click</a>`},
		{"style url exfil", `<div style="background:url(/track)"></div>`},
		{"style expression", `<div style="width:expression(alert(1))"></div>`},
		{"style @import", `<div style="@import '/x.css'"></div>`},
		{"style css escape", `<div style="background:\75rl(/track)"></div>`},
		{"style css comment", `<div style="background:u/**/rl(/track)"></div>`},
		{"formaction attr", `<a href="/x" formaction="/steal">x</a>`},
		{"srcdoc attr on div", `<div srcdoc="x"></div>`},
		{"unclosed title", `<title>swallows rest of head`},
		{"self-closing title", `<title/>`},
		{"unclosed comment", `<!-- swallows rest of page`},
		{"conditional comment", `<!--[if IE]><script>alert(1)</script><![endif]-->`},
		{"doctype", `<!DOCTYPE html><p>hi</p>`},
		{"null byte", "<p>hello\x00world</p>"},
	}

	for _, tc := range rejected {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			if err := ValidateCustomHTML(tc.html); err == nil {
				t.Fatalf("expected unsafe custom HTML %q to be rejected, but it passed", tc.html)
			}
		})
	}
}
