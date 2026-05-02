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
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/cloudflared"
	"github.com/wait/wait/utils/geoip"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/oauth"
	"github.com/wait/wait/ws"
)

var DynamicCorsEnabled atomic.Bool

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

func RunServer() error {
	if err := os.MkdirAll("./data/theme", 0o700); err != nil {
		return fmt.Errorf("failed to create theme directory: %w", err)
	}
	if err := InitDatabase(); err != nil {
		return err
	}
	if utils.VersionHash != "unknown" {
		gin.SetMode(gin.ReleaseMode)
	}
	conf, err := config.GetManyAs[config.Legacy]()
	if err != nil {
		return err
	}
	initGeoIPAsync()

	stopCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go DoScheduledWork(stopCtx)
	go messageSender.Initialize()
	go oauth.Initialize()

	if conf.NezhaCompatEnabled {
		go func() {
			if err := StartNezhaCompat(conf.NezhaCompatListen); err != nil {
				log.Printf("Nezha compat server error: %v", err)
				auditlog.EventLog("error", fmt.Sprintf("Nezha compat server error: %v", err))
			}
		}()
	}

	subscribeConfigChanges()

	if strings.ToLower(GetEnv("WAIT_ENABLE_CLOUDFLARED", "false")) == "true" {
		if err := cloudflared.RunCloudflared(); err != nil {
			return fmt.Errorf("failed to run cloudflared: %w", err)
		}
	}

	logDangerousSecurityOverrides()

	r := gin.New()
	r.Use(logutil.GinLogger())
	r.Use(logutil.GinRecovery())
	r.Use(DynamicCORSMiddleware())
	r.Use(api.IdentityMiddleware())
	r.Use(removeInitialAdminCredentialsAfterFirstSuccessLogin())
	r.Use(api.PrivateSiteMiddleware())
	r.Use(SecurityHeadersMiddleware())
	r.Any("/ping", pingHandler)

	RegisterRoutes(r)

	return listenAndServe(r, stopCtx, stop)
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
			} else {
				log.Printf("Using %s as OIDC provider", oidcProvider.Name)
			}
			if err := oauth.LoadProvider(oidcProvider.Name, oidcProvider.Addition); err != nil {
				auditlog.EventLog("error", fmt.Sprintf("Failed to load OIDC provider: %v", err))
			}
		}

		if ok, t := config.IsChangedT[bool](event, config.NezhaCompatEnabledKey); ok {
			if t {
				l, _ := config.GetAs[string](config.NezhaCompatListenKey)
				if err := StartNezhaCompat(l); err != nil {
					log.Printf("start Nezha compat server error: %v", err)
					auditlog.EventLog("error", fmt.Sprintf("Nezha compat server error: %v", err))
				}
			} else {
				if err := StopNezhaCompat(); err != nil {
					log.Printf("stop Nezha compat server error: %v", err)
					auditlog.EventLog("error", fmt.Sprintf("stop Nezha compat server error: %v", err))
				}
			}
		}

		if ok, t := config.IsChangedT[bool](event, config.AllowCorsKey); ok {
			DynamicCorsEnabled.Store(t)
		}
		if event.IsChanged(config.GeoIpProviderKey) || event.IsChanged(config.GeoIpEnabledKey) {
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
}

