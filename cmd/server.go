package cmd

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/gin-gonic/gin"
	"github.com/spf13/cobra"
	"github.com/wait/wait/api"
	"github.com/wait/wait/api/admin"
	"github.com/wait/wait/api/jsonRpc"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/config"
	database "github.com/wait/wait/database"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/cloudflared"
	"github.com/wait/wait/utils/geoip"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/messageSender/webhook"
	"github.com/wait/wait/utils/oauth"
	oauthfactory "github.com/wait/wait/utils/oauth/factory"
	"github.com/wait/wait/ws"
)

var DynamicCorsEnabled atomic.Bool

func initializeDynamicCORS(allow bool) {
	DynamicCorsEnabled.Store(allow)
}

var ServerCmd = &cobra.Command{
	Use:   "server",
	Short: "Start the server",
	Long:  `Start the server`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return RunServer()
	},
}

func init() {
	listenAddr := GetEnv("WAIT_LISTEN", "0.0.0.0:25774")
	ServerCmd.PersistentFlags().StringVarP(&flags.Listen, "listen", "l", listenAddr, "listen address [env: WAIT_LISTEN]")
	RootCmd.AddCommand(ServerCmd)
}

func initGeoIPAsync() {
	go func() {
		if err := geoip.InitGeoIp(); err != nil {
			log.Printf("GeoIP initialization error: %v", err)
			auditlog.EventLog("warn", fmt.Sprintf("GeoIP initialization error: %v", err))
		}
	}()
}

// debugModeEnabled 只认显式环境变量（WAIT_DEBUG=1/true）。调试模式会放宽
// 部分安全策略（如允许通过明文 http 导入主题），因此绝不能从"构建时是否
// 注入版本号"之类的间接信号推导。review-2026-10-25 N07
func debugModeEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WAIT_DEBUG"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func RunServer() error {
	if err := os.MkdirAll("./data/theme", 0o700); err != nil {
		return fmt.Errorf("failed to create theme directory: %w", err)
	}
	if err := InitDatabase(); err != nil {
		return err
	}
	// gin 模式只由显式环境变量决定，不再由构建元数据（VersionHash）推导：
	// 无 ldflags 的源码构建曾默认落在 DebugMode，从而静默放开"http 主题导入"
	// 等仅调试可用的弱化策略。安全默认值不能依赖发布链路是否注入版本号。
	// 开发调试请显式设置 WAIT_DEBUG=1。review-2026-10-25 N07
	if debugModeEnabled() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}
	conf, err := config.GetManyAs[config.Legacy]()
	if err != nil {
		return err
	}
	initializeDynamicCORS(conf.AllowCors)
	initGeoIPAsync()

	stopCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// review-2026-12-10: start batched ping record writer on startup.
	tasks.StartPingRecordWriter()

	scheduledWorkWG.Add(1)
	go func() {
		defer scheduledWorkWG.Done()
		DoScheduledWork(stopCtx)
	}()
	go messageSender.Initialize()
	go oauth.Initialize()

	subscribeConfigChanges()

	cloudflaredEnabled := strings.ToLower(GetEnv("WAIT_ENABLE_CLOUDFLARED", "false")) == "true"
	if cloudflaredEnabled {
		if err := cloudflared.RunCloudflared(); err != nil {
			return fmt.Errorf("failed to run cloudflared: %w", err)
		}
	}

	logDangerousSecurityOverrides()

	r := gin.New()
	// review-2026-12-10: wire WAIT_TRUSTED_PROXIES into Gin trusted proxies (merging
	// loopback when cloudflared is enabled). Nil keeps strict direct-connect behavior.
	trustedProxies := buildTrustedProxies(cloudflaredEnabled)
	if err := r.SetTrustedProxies(trustedProxies); err != nil {
		log.Printf("Failed to configure trusted proxies %v: %v", trustedProxies, err)
	}
	r.Use(logutil.GinLogger())
	r.Use(logutil.GinRecovery())
	// review-2026-12-10: register SecurityHeadersMiddleware BEFORE CORS/Identity/PrivateSite
	// so aborted 401/403/429/204 responses still include CSP/HSTS/nosniff/X-Frame-Options.
	r.Use(SecurityHeadersMiddleware())
	r.Use(DynamicCORSMiddleware())
	r.Use(api.IdentityMiddleware())
	r.Use(removeInitialAdminCredentialsAfterFirstSuccessLogin())
	r.Use(api.PrivateSiteMiddleware())
	r.Any("/ping", pingHandler)

	RegisterRoutes(r)

	return listenAndServe(r, stopCtx, stop)
}

func buildTrustedProxies(cloudflaredEnabled bool) []string {
	envProxies := utils.TrustedProxiesFromEnv()
	if len(envProxies) == 0 && !cloudflaredEnabled {
		return nil
	}
	seen := make(map[string]struct{}, len(envProxies)+2)
	merged := make([]string, 0, len(envProxies)+2)
	add := func(entry string) {
		if entry == "" {
			return
		}
		if _, ok := seen[entry]; ok {
			return
		}
		seen[entry] = struct{}{}
		merged = append(merged, entry)
	}
	for _, entry := range envProxies {
		add(entry)
	}
	if cloudflaredEnabled {
		add("127.0.0.1/32")
		add("::1/128")
	}
	return merged
}

func subscribeConfigChanges() {
	config.Subscribe(func(event config.ConfigEvent) {
		if ok, t := config.IsChangedT[string](event, config.OAuthProviderKey); ok {
			if t == "" || t == "none" {
				t = "github"
			}
			oidcProvider, err := database.GetOidcConfigByName(t)
			if err != nil {
				log.Printf("Failed to get OIDC provider config: %v", err)
			} else if oidcProvider != nil {
				// review-2026-11-30 P1-7: only call LoadProvider when oidcProvider lookup succeeded
				// to prevent a nil-pointer dereference panic on config/decrypt errors.
				log.Printf("Using %s as OIDC provider", oidcProvider.Name)
				if err := oauth.LoadProvider(oidcProvider.Name, oidcProvider.Addition); err != nil {
					auditlog.EventLog("error", fmt.Sprintf("Failed to load OIDC provider: %v", err))
				}
			}
		}

		if ok, t := config.IsChangedT[bool](event, config.AllowCorsKey); ok {
			DynamicCorsEnabled.Store(t)
		}
		if event.IsChanged(config.GeoIpProviderKey) || event.IsChanged(config.GeoIpEnabledKey) || event.IsChanged(config.GeoIpAllowExternalKey) {
			initGeoIPAsync()
		}
		if event.IsChanged(config.NotificationMethodKey) {
			go messageSender.Initialize()
		}
	})
}

func logDangerousSecurityOverrides() {
	if ws.OriginCheckDisabled() {
		log.Printf("[DANGER] WAIT_WS_DISABLE_ORIGIN=true; websocket Origin checks are fully disabled")
	}
	if jsonRpc.LegacyQueryTokenTransportEnabled() {
		log.Printf("[DANGER] WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN=true; JSON-RPC may accept client tokens from the URL query parameter Authorization")
	}
	if admin.InsecureThemeImportEnabled() {
		log.Printf("[DANGER] WAIT_THEME_ALLOW_INSECURE_HTTP=true or debug mode enabled; remote theme import/update may fetch over plaintext HTTP")
	}
	if oauthfactory.AllowPrivateOAuthEndpoints() {
		log.Printf("[DANGER] WAIT_OAUTH_ALLOW_PRIVATE_ENDPOINTS=true; OAuth endpoints may reach private/loopback addresses")
	}
	// review-2026-11-30 P3: also log [DANGER] for private webhook and legacy client token transport overrides.
	if webhook.AllowPrivateWebhookEnabled() {
		log.Printf("[DANGER] WAIT_ALLOW_PRIVATE_WEBHOOK=true; notification webhooks may reach private/loopback addresses")
	}
	if api.LegacyClientTokenTransportEnabled() {
		log.Printf("[DANGER] WAIT_ALLOW_LEGACY_CLIENT_TOKEN_TRANSPORT=true; agent endpoints may accept tokens via URL query or request body")
	}
	// review-2026-12-10: surface trusted-proxy overrides prominently at startup.
	if trusted := strings.TrimSpace(os.Getenv("WAIT_TRUSTED_PROXIES")); trusted != "" {
		log.Printf("[SECURITY] WAIT_TRUSTED_PROXIES configured: %s", trusted)
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("WAIT_TRUST_PROXY_HEADERS")), "true") {
		log.Printf("[DANGER] WAIT_TRUST_PROXY_HEADERS=true; forwarded proxy headers are trusted globally")
	}
}
