# Security Environment Variables

This document lists all environment variables that affect security behavior. Each variable weakens a specific protection when enabled and **should only be used in development or controlled environments**.

When any of these switches is enabled, the server logs a `[DANGER]` warning at startup (see `cmd/server.go` → `logDangerousSecurityOverrides()`).

## Danger-level Switches

### WAIT_WS_DISABLE_ORIGIN

| Default | `false` |
|---------|---------|
| Source  | `ws/origin.go` |
| Effect  | When `true`, all WebSocket Origin header checks are skipped. |
| Risk    | Allows cross-origin WebSocket connections from any domain. Opens the door to CSRF-like attacks over WebSocket. |
| When to use | Only for local development behind a reverse proxy that strips Origin headers. |

### WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN

| Default | `false` |
|---------|---------|
| Source  | `api/jsonRpc/JsonRpc.go` |
| Effect  | When `true`, JSON-RPC endpoints accept client tokens via the `?Authorization=` URL query parameter in addition to the `Authorization` HTTP header. |
| Risk    | Tokens in URLs are logged in access logs, browser history, and referrer headers. |
| When to use | Only as a temporary bridge for old agents that cannot send proper headers. Should be removed once all agents are updated. |

### WAIT_THEME_ALLOW_INSECURE_HTTP

| Default | `false` |
|---------|---------|
| Source  | `api/admin/theme.go` |
| Effect  | When `true`, remote theme import/update allows `http://` URLs in addition to `https://`. Also enabled automatically in debug mode. |
| Risk    | Theme archives downloaded over plaintext HTTP can be modified by a network attacker (MITM). |
| When to use | Only for development or testing with local HTTP theme servers. |

### WAIT_ALLOW_LEGACY_CLIENT_TOKEN_TRANSPORT

| Default | `false` |
|---------|---------|
| Source  | `api/Auth.go` |
| Effect  | When `true`, allows legacy client token transport mechanisms (details in `Auth.go`). |
| Risk    | Similar to WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN — exposes tokens through less-secure channels. |
| When to use | Temporary compatibility for old client agents. |

## Operational Environment Variables

### WAIT_LISTEN

| Default | `0.0.0.0:25774` |
|---------|---------|
| Source  | `cmd/server.go` |
| Effect  | Sets the HTTP listen address and port. |

### WAIT_DB_TYPE

| Default | `sqlite` |
|---------|---------|
| Source  | `cmd/root.go` |
| Effect  | Database driver (`sqlite` or `mysql`). |

### WAIT_DB_FILE

| Default | `./data/wait.db` |
|---------|---------|
| Source  | `cmd/root.go` |
| Effect  | Path to the SQLite database file. |

### WAIT_DB_HOST / WAIT_DB_PORT / WAIT_DB_USER / WAIT_DB_PASS / WAIT_DB_NAME

| Default | `localhost:3306`, `root`, `""`, `wait` |
|---------|---------|
| Source  | `cmd/root.go` |
| Effect  | MySQL connection parameters when `WAIT_DB_TYPE=mysql`. |

### WAIT_ENABLE_CLOUDFLARED

| Default | `false` |
|---------|---------|
| Source  | `cmd/server.go` |
| Effect  | When `true`, starts a Cloudflare Tunnel alongside the server. Requires `WAIT_CLOUDFLARED_TOKEN`. |

### WAIT_CLOUDFLARED_TOKEN

| Default | `""` |
|---------|---------|
| Source  | `utils/cloudflared/cloudflared.go` |
| Effect  | Cloudflare Tunnel token for connecting to Cloudflare's edge network. |

### WAIT_TRUST_PROXY_HEADERS

| Default | `false` |
|---------|---------|
| Source  | `utils/gin.go` |
| Effect  | When `true`, trusts `X-Forwarded-For` and related headers for client IP resolution. |
| Risk    | If the server is not behind a trusted reverse proxy, clients can spoof their IP address. |

### WAIT_CORS_ALLOWLIST

| Default | `""` |
|---------|---------|
| Source  | `ws/origin.go` |
| Effect  | Comma-separated list of allowed origins for CORS and WebSocket Origin checks. |

## CSRF Protection Coverage

All admin API endpoints are protected by CSRF middleware via the route group:

```go
adminAuthrized := r.Group("/api/admin", api.RequireRole(api.RoleAdmin), api.RequireCSRF())
```

Additionally, `POST /api/logout` includes CSRF protection.

The CSRF middleware (`api/csrf.go`) validates that the `X-CSRF-Token` header matches the `csrf_token` cookie using constant-time comparison.

### Routes NOT requiring CSRF (by design)

| Route | Method | Reason |
|-------|--------|--------|
| `/api/login` | POST | Pre-authentication; no session to protect |
| `/api/clients/register` | POST | Agent registration; uses API token, not session cookie |
| `/api/clients/*` (agent routes) | Various | Authenticated by client token, not session cookie |
| `/api/rpc2` | GET/POST | WebSocket uses Origin check; HTTP POST uses session or token |
| `/api/oauth`, `/api/oauth_callback` | GET | OAuth flow; state parameter provides CSRF protection |

## Legacy Password Migration

The system supports SHA-256 password hashes for backward compatibility. On successful login with a legacy hash, the password is automatically upgraded to bcrypt (see `database/accounts`).

- `LegacyPasswordUserCount()` counts remaining legacy users at startup
- A log message is printed when legacy accounts are detected
- The migration is transparent to users and happens on next login
- **Do not remove** this compatibility code until all accounts have been migrated
