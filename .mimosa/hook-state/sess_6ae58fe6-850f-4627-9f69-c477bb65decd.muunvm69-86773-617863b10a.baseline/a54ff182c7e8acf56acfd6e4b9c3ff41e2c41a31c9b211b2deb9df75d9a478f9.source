# wait-main — Backend

## OVERVIEW
Go backend: Gin HTTP, GORM/SQLite, Cobra CLI, WebSocket agents.

## STRUCTURE
```
wait-main/
├── cmd/          # CLI entry (Cobra: server, chpasswd)
├── api/          # HTTP handlers (admin/, public/, client/, ws.go)
├── database/     # GORM layer (models/, dbcore/, clients/, tasks/, records/)
├── ws/           # WebSocket server + agent presence tracking
├── utils/        # Shared: rpc/, geoip/, notifier/, renewal/, cloudflared/
├── config/       # Config struct + legacy 键常量
├── common/       # Module registration
├── public/       # Static assets (defaultTheme = built frontend)
└── utils/gin.go  # Gin scheme/cookie helpers
```

## WHERE TO LOOK
| Task | Location |
|------|----------|
| API routes | `api/admin/`, `api/public/`, `api/client/` |
| DB models | `database/models/` (Client, User, Notification, Record, etc.) |
| WS logic | `ws/` (origin check, presence, safeConn) |
| CLI commands | `cmd/root.go`, `cmd/server.go`, `cmd/chpasswd.go` |
| Config | `config/config.go` (ServerConfig struct) |
| Utilities | `utils/rpc/` (JSON-RPC 2.0 helpers), `utils/geoip/`, `utils/notifier/` |
| Notification routing (phase 2) | `utils/messageSender/router.go` (provider registry + fallback), `utils/messageSender/escalation.go` (sweep), `utils/messageSender/secrets.go` (credential encryption/masking) |
| Channel rules API | `api/admin/notification/channels.go`; route model `database/models/notificationRoute.go`, store `database/notificationRoute.go` |
| Escalation state | `database/monitoring/escalation.go` (reuses `incidents` + `incident_events`) |

## CONVENTIONS
- Handler pattern: `api/{group}/{feature}.go` + `_test.go` colocated
- DB access: GORM with `database/models/` structs, services in `database/{subdomain}/`
- Middleware: auth/role checks live in `api/Auth.go`; CSRF middleware is `api.RequireCSRF()` in `api/csrf.go`
- `ws/` 并发状态（connectedClients/presenceOnly/latestReport）用包级 `sync.RWMutex` 保护普通 map（见 `ws/existingConnection.go`）；原 `utils/safeMap.go` 的泛型 SafeMap 已删除
- Go module: `github.com/wait/wait` (see root for details)

## ANTI-PATTERNS
- Register HTTP routes through `cmd/server_routes.go`; protected writes use `api.RequireRole()` and `api.RequireCSRF()`
- 新增通知来源必须在 `utils/messageSender/router.go` 的 `SourceForEvent`（或调用方显式 `EventMessage.Source`）里落到合法 source，否则路由表覆盖不到它；provider 凭据必须走 `secretstore`，API 响应必须过 `MaskSensitiveFields`

## COMMANDS
```bash
go run . server              # Start Gin server (port 25774 default)
go test ./...                # Run all tests
go build -o wait .           # Build binary
```
