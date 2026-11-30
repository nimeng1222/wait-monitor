# Wait API Reference

Reference for HTTP endpoints and JSON-RPC methods registered in `cmd/server_routes.go` and `cmd/server.go` (manually maintained; check `cmd/server_routes.go` as the source of truth).

---

## Authentication

| Method | How to authenticate |
|--------|---------------------|
| Admin API | Session cookie (`session_token`) or API key in `Authorization` header |
| Agent API | Client token in `Authorization: Token <token>` header |
| JSON-RPC | `Authorization: Token <token>` header, or query param `?Authorization=` when `WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN=true` (insecure) |

CSRF protection is enforced on all admin `POST/PUT/DELETE` endpoints via `X-CSRF-Token` header matching `csrf_token` cookie.

---

## Public API

Accessible without authentication (subject to Private Site setting).

### Auth

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/login` | Authenticate with username/password, returns session cookie |
| GET | `/api/me` | Get current user info from session cookie |
| POST | `/api/logout` | Invalidate session. **Requires CSRF** |
| GET | `/api/oauth` | Redirect to OAuth provider |
| GET | `/api/oauth_callback` | OAuth callback, sets session cookie |

### Data (read-only)

| Method | Path | Description |
|--------|------|-------------|
| GET | `/ping` | Health check (`200` when healthy, `503` if database is unhealthy; registered in `cmd/server.go`) |
| GET | `/api/clients` | List all client nodes (publicly visible fields only) |
| GET | `/api/nodes` | Get node information for public display |
| GET | `/api/public` | Get public site settings (theme, sitename, etc.) |
| GET | `/api/public/incidents/summary` | Get public incident summary |
| GET | `/api/version` | Get server version and build hash |
| GET | `/api/recent/:uuid` | Get recent records for a client node |
| GET | `/api/records/load` | Get performance records by client UUID |
| GET | `/api/records/ping` | Get ping records |
| GET | `/api/records/ping/batch` | Batch query ping records |
| GET | `/api/task/ping` | Get public ping task list |
| GET | `/api/mjpeg_live` | Live MJPEG stream for a node |

### JSON-RPC (WebSocket and HTTP)

Both GET and POST `/api/rpc2` handle JSON-RPC 2.0 over WebSocket (GET) and HTTP (POST).

Single request returns a single JSON-RPC response object.
Batch request returns a JSON array.

#### common namespace (no auth required)

| Method | Params | Returns | Description |
|--------|--------|---------|-------------|
| `getNodes` | none | `NodeInfo[]` | All known client nodes |
| `getNodesLatestStatus` | none | `Record[]` | Latest performance records for all nodes |
| `getMe` | none | `UserInfo` | Current user info (from session) |
| `getPublicInfo` | none | `PublicInfo` | Public site settings |
| `getVersion` | none | `{version, hash}` | Server version |
| `getNodeRecentStatus` | `{uuid, hours}` | `Record[]` | Recent status for a specific node |

#### Internal system methods

| Method | Description |
|--------|-------------|
| `rpc.methods` | List all registered method names |
| `rpc.version` | RPC protocol version string |
| `rpc.ping` | Health check, returns `"pong"` |
| `rpc.help` | Return usage information |

---

## Agent API

Authentication: `Authorization: Token <client_token>` header on all routes.

| Method | Path | Description |
|--------|------|-------------|
| POST | `/api/clients/register` | Register a new client node |
| GET | `/api/clients/report` | WebSocket: submit live performance report |
| POST | `/api/clients/uploadBasicInfo` | Upload basic node info |
| POST | `/api/clients/report` | HTTP: submit performance report |
| POST | `/api/clients/task/result` | Upload task execution result (legacy: remote exec was removed; the endpoint is kept for older agents and answers 404 when no matching row exists) |
| GET | `/api/clients/ping/tasks` | Get assigned ping monitoring tasks |
| POST | `/api/clients/ping/result` | Upload ping result |
| GET | `/api/clients/report-features` | Capability negotiation reporting optional fields supported by the server (e.g. `host_temp`) |

---

## Admin API

Prefix: `/api/admin/`
Authentication: Admin role required. CSRF required on all mutations.

### Clients

| Method | Path | Description |
|--------|------|-------------|
| GET | `/client/list` | List all clients with pagination and keyword filter |
| POST | `/client/add` | Add a new client |
| GET | `/client/:uuid` | Get client detail |
| POST | `/client/:uuid/edit` | Edit client fields |
| POST | `/client/:uuid/remove` | Soft-remove a client |
| POST | `/client/:uuid/token/reset` | **Rotates** the agent token and returns the new plaintext once. The stored value is a SHA-256 hash, so the existing token cannot be read back — "showing" a token necessarily means replacing it, and the running agent goes offline until reinstalled with the new value. Was `GET /client/:uuid/token` before 2026-07-26; GET was CSRF-exempt and any idempotent replay silently rotated credentials. |
| POST | `/client/order` | Reorder client weight |

### Settings

| Method | Path | Description |
|--------|------|-------------|
| GET | `/settings/` | Get all settings |
| POST | `/settings/` | Update settings |
| POST | `/settings/share-token` | Create or rotate the private-site share token |
| DELETE | `/settings/share-token` | Revoke the private-site share token |
| GET | `/settings/oidc` | Get OIDC provider config |
| POST | `/settings/oidc` | Set OIDC provider |
| GET | `/settings/message-sender` | Get message sender config |
| POST | `/settings/message-sender` | Set message sender |

### Themes

| Method | Path | Description |
|--------|------|-------------|
| GET | `/theme/list` | List installed themes |
| POST | `/theme/delete` | Delete a theme |
| POST | `/theme/set` | Set active theme |
| POST | `/theme/update` | Update theme settings |
| POST | `/theme/settings` | Update theme custom settings |
| PUT | `/theme/upload` | Upload a theme ZIP file |
| POST | `/theme/import` | Import from remote URL (requires `WAIT_THEME_ALLOW_INSECURE_HTTP=true` for HTTP URLs) |

### System

| Method | Path | Description |
|--------|------|-------------|
| GET | `/download/backup` | Download recoverable database + data backup (retains agent token hashes; removes sessions) |
| GET | `/download/export` | Download sanitized export (removes sessions and replaces agent token hashes) |
| POST | `/upload/backup` | Upload and restore backup |
| GET | `/test/geoip` | Test GeoIP lookup |
| POST | `/test/sendMessage` | Test message sender |
| POST | `/update/mmdb` | Update MaxMind GeoIP database |
| POST | `/update/user` | Update user (including password change) |
| PUT | `/update/favicon` | Upload site favicon |
| POST | `/update/favicon` | Delete favicon |

### Records

| Method | Path | Description |
|--------|------|-------------|
| POST | `/record/clear` | **Deletes every metric record** (calls `records.DeleteAll()`). Despite the name it is *not* a threshold-based cleanup — retention trimming happens on a schedule, driven by `record_preserve_time`. |
| POST | `/record/clear/all` | Deletes every metric record **and** every ping record |

### Sessions

| Method | Path | Description |
|--------|------|-------------|
| GET | `/session/get` | List all active sessions |
| POST | `/session/remove` | Remove a specific session |
| POST | `/session/remove/all` | Remove all sessions |

### 2FA

| Method | Path | Description |
|--------|------|-------------|
| GET | `/2fa/generate` | Generate a new 2FA secret (returns otpauth URL) |
| POST | `/2fa/enable` | Enable 2FA with verification code |
| POST | `/2fa/disable` | Disable 2FA |

### OAuth

| Method | Path | Description |
|--------|------|-------------|
| POST | `/oauth2/bind` | Bind external OAuth account |
| POST | `/oauth2/unbind` | Unbind external OAuth account |

### Logs

| Method | Path | Description |
|--------|------|-------------|
| GET | `/logs` | Get audit logs with filters (type, uuid, keyword) |

### Clipboard

| Method | Path | Description |
|--------|------|-------------|
| GET | `/clipboard/:id` | Get clipboard entry |
| GET | `/clipboard` | List clipboard entries |
| POST | `/clipboard` | Create clipboard entry |
| POST | `/clipboard/:id` | Update clipboard entry |
| POST | `/clipboard/remove` | Batch delete clipboard entries |
| POST | `/clipboard/:id/remove` | Delete single clipboard entry |

### Notifications

| Method | Path | Description |
|--------|------|-------------|
| GET | `/notification/offline` | List offline notifications |
| POST | `/notification/offline/edit` | Edit offline notification |
| POST | `/notification/offline/enable` | Enable offline notification |
| POST | `/notification/offline/disable` | Disable offline notification |
| GET | `/notification/load/` | List all load notifications |
| POST | `/notification/load/add` | Add load notification |
| POST | `/notification/load/delete` | Delete load notification |
| POST | `/notification/load/edit` | Edit load notification |
| GET | `/notification/channels/` | List notification channel routing, fallback, and escalation rules |
| PUT | `/notification/channels/:source` | Create or update notification channel routing rule for `:source` |
| DELETE | `/notification/channels/:source` | Delete notification channel routing rule for `:source` |

### Ping Tasks

| Method | Path | Description |
|--------|------|-------------|
| GET | `/ping/` | List all ping monitoring tasks |
| POST | `/ping/add` | Add a new ping task |
| POST | `/ping/delete` | Delete a ping task |
| POST | `/ping/edit` | Edit a ping task |
| POST | `/ping/order` | Reorder ping task priority |

### Service Monitoring

| Method | Path | Description |
|--------|------|-------------|
| GET | `/monitoring/checks` | List service monitoring checks |
| POST | `/monitoring/checks` | Create a service monitoring check |
| POST | `/monitoring/checks/:id` | Update a service monitoring check |
| POST | `/monitoring/checks/:id/delete` | Delete a service monitoring check |
| POST | `/monitoring/checks/:id/run` | Trigger an immediate run for a check |
| GET | `/monitoring/checks/:id/results` | List execution results for a check |
| GET | `/monitoring/incidents` | List monitoring incidents |
| GET | `/monitoring/incidents/summary` | Get admin incident summary |
| GET | `/monitoring/incidents/:id` | Get monitoring incident detail |
| POST | `/monitoring/incidents/:id/acknowledge` | Acknowledge an incident |
| POST | `/monitoring/incidents/:id/mute` | Mute notifications for an incident |
| POST | `/monitoring/incidents/:id/unmute` | Unmute notifications for an incident |
| GET | `/monitoring/maintenance` | List maintenance windows |
| POST | `/monitoring/maintenance` | Create a maintenance window |
| POST | `/monitoring/maintenance/:id` | Update a maintenance window |
| POST | `/monitoring/maintenance/:id/delete` | Delete a maintenance window |
| GET | `/monitoring/openai/relays` | List OpenAI-compatible relay settings and model checks; API keys are never returned |
| POST | `/monitoring/openai/relays` | Create a relay and its model checks |
| POST | `/monitoring/openai/relays/:id` | Update relay settings and synchronize model checks; a blank API key preserves the current key |
| POST | `/monitoring/openai/relays/:id/delete` | Delete a relay, its checks, incidents, and result history |
| GET | `/monitoring/openai/status` | Read-only relay/model status, 24h/7d availability, P95 latency, and recent results; omits Base URLs and credentials |

### Subscriptions

| Method | Path | Description |
|--------|------|-------------|
| GET | `/subscription/list` | List all subscriptions |
| POST | `/subscription/add` | Add a new subscription |
| POST | `/subscription/:id/edit` | Edit a subscription |
| POST | `/subscription/:id/remove` | Remove a subscription |
| GET | `/subscription/stats` | Get subscription statistics |

---

## Security Notes

- All admin endpoints require `RequireCSRF()` middleware — mutations must include `X-CSRF-Token` matching `csrf_token` cookie.
- OAuth second factor: when the account bound to the external identity has TOTP enabled,
  `GET /api/oauth_callback` does **not** issue a session. It stores a 5-minute pending state
  (the cookie carries only a random reference token) and redirects to `/admin?oauth_2fa=1`.
  The session is issued only after `POST /api/oauth/2fa` verifies the code:
  | Method | Path | Description |
  |--------|------|-------------|
  | GET | `/api/oauth/2fa` | Whether a pending OAuth 2FA verification exists for this browser |
  | POST | `/api/oauth/2fa` | Verify the TOTP code and issue the session (IP+account exponential backoff) |
  | POST | `/api/oauth/2fa/cancel` | Abandon the pending OAuth login |
- Agent registration (`/api/clients/register`) is **not** unauthenticated: it requires the panel's auto-discovery key in the `Authorization` header (`api/client/autoDiscovery.go`), and returns 403 without it. The key is configured as the `auto_discovery_key` setting.
- Theme import from HTTP URLs is blocked unless `WAIT_THEME_ALLOW_INSECURE_HTTP=true` or debug mode is enabled.
- JSON-RPC query parameter `Authorization` is only accepted when `WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN=true` (not default).

---

## Status Codes

| Code | Meaning |
|------|---------|
| 200 | Success |
| 400 | Bad request / invalid input |
| 401 | Unauthorized (no session or token) |
| 403 | Forbidden (insufficient role or CSRF mismatch) |
| 404 | Not found |
| 413 | Request body too large (>1MB on admin JSON endpoints) |
| 503 | Service unavailable (database unhealthy, `/ping` endpoint) |
