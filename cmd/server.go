package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/api/admin"
	"github.com/wait/wait/api/admin/clipboard"
	log_api "github.com/wait/wait/api/admin/log"
	"github.com/wait/wait/api/admin/notification"
	"github.com/wait/wait/api/admin/test"
	"github.com/wait/wait/api/admin/update"
	"github.com/wait/wait/api/client"
	"github.com/wait/wait/api/jsonRpc"
	public_api "github.com/wait/wait/api/public"
	"github.com/wait/wait/api/terminal"
	"github.com/wait/wait/cmd/flags"

	"github.com/spf13/cobra"
	"github.com/wait/wait/config"
	"github.com/wait/wait/database"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	d_notification "github.com/wait/wait/database/notification"
	"github.com/wait/wait/database/records"
	"github.com/wait/wait/database/tasks"
	"github.com/wait/wait/public"
	"github.com/wait/wait/utils"
	"github.com/wait/wait/utils/cloudflared"
	"github.com/wait/wait/utils/geoip"
	logutil "github.com/wait/wait/utils/log"
	"github.com/wait/wait/utils/messageSender"
	"github.com/wait/wait/utils/notifier"
	"github.com/wait/wait/utils/oauth"
	"github.com/wait/wait/ws"
)

var DynamicCorsEnabled atomic.Bool

var pingDatabase = func(ctx context.Context) error {
	db, err := dbcore.GetDB()
	if err != nil {
		return err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return sqlDB.PingContext(pingCtx)
}

func pingHandler(c *gin.Context) {
	if err := pingDatabase(c.Request.Context()); err != nil {
		c.String(http.StatusServiceUnavailable, "unhealthy")
		return
	}
	c.String(http.StatusOK, "pong")
}

const (
	initialAdminCredentialsPath  = "./data/initial-admin-credentials.json"
	defaultContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; font-src 'self' data:; connect-src 'self' ws: wss:; object-src 'none'; base-uri 'self'; frame-ancestors 'self'"
)

type initialAdminCredentials struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	GeneratedAt string `json:"generated_at"`
}

func writeInitialAdminCredentials(username, password string) (string, error) {
	if err := os.MkdirAll("./data", 0o700); err != nil {
		return "", err
	}
	payload, err := json.MarshalIndent(initialAdminCredentials{
		Username:    username,
		Password:    password,
		GeneratedAt: time.Now().Format(time.RFC3339),
	}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(initialAdminCredentialsPath, payload, 0o600); err != nil {
		return "", err
	}
	return initialAdminCredentialsPath, nil
}

func cleanupInitialAdminCredentials() (bool, error) {
	if err := os.Remove(initialAdminCredentialsPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func removeInitialAdminCredentialsAfterFirstSuccessLogin() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()
		if c.Request.Method != http.MethodPost || c.Request.URL.Path != "/api/login" {
			return
		}
		if c.Writer.Status() != http.StatusOK {
			return
		}
		removed, err := cleanupInitialAdminCredentials()
		if err != nil {
			log.Printf("Failed to remove initial admin credentials file after successful login: %v", err)
			return
		}
		if removed {
			log.Printf("Removed initial admin credentials file after first successful login")
		}
	}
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
	// 从环境变量获取监听地址
	listenAddr := GetEnv("WAIT_LISTEN", "0.0.0.0:25774")
	ServerCmd.PersistentFlags().StringVarP(&flags.Listen, "listen", "l", listenAddr, "监听地址 [env: WAIT_LISTEN]")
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
	// #region 初始化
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
	// oidcInit
	go oauth.Initialize()

	if conf.NezhaCompatEnabled {
		go func() {
			if err := StartNezhaCompat(conf.NezhaCompatListen); err != nil {
				log.Printf("Nezha compat server error: %v", err)
				auditlog.EventLog("error", fmt.Sprintf("Nezha compat server error: %v", err))
			}
		}()
	}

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
			err = oauth.LoadProvider(oidcProvider.Name, oidcProvider.Addition)
			if err != nil {
				auditlog.EventLog("error", fmt.Sprintf("Failed to load OIDC provider: %v", err))
			}
		}

		if ok, t := config.IsChangedT[bool](event, config.NezhaCompatEnabledKey); ok {
			if t {
				l, _ := config.GetAs[string](config.NezhaCompatListenKey)
				if err := StartNezhaCompat(l); err != nil {
					log.Printf("start Nezha compat server error: %v", err)
					auditlog.EventLog("error", fmt.Sprintf("start Nezha compat server error: %v", err))
				}
			} else {
				if err := StopNezhaCompat(); err != nil {
					log.Printf("stop Nezha compat server error: %v", err)
					auditlog.EventLog("error", fmt.Sprintf("stop Nezha compat server error: %v", err))
				}
			}
		}

	})
	// 初始化 cloudflared
	if strings.ToLower(GetEnv("WAIT_ENABLE_CLOUDFLARED", "false")) == "true" {
		err := cloudflared.RunCloudflared() // 阻塞，确保cloudflared跑起来
		if err != nil {
			return fmt.Errorf("failed to run cloudflared: %w", err)
		}
	}

	if ws.OriginCheckDisabled() {
		log.Printf("[DANGER] WAIT_WS_DISABLE_ORIGIN=true; websocket Origin checks are fully disabled")
	}
	if jsonRpc.LegacyQueryTokenTransportEnabled() {
		log.Printf("[DANGER] WAIT_ALLOW_LEGACY_JSONRPC_QUERY_TOKEN=true; JSON-RPC may accept client tokens from the URL query parameter Authorization")
	}
	if admin.InsecureThemeImportEnabled() {
		log.Printf("[DANGER] WAIT_THEME_ALLOW_INSECURE_HTTP=true or debug mode enabled; remote theme import/update may fetch over plaintext HTTP")
	}

	r := gin.New()
	r.Use(logutil.GinLogger())
	r.Use(logutil.GinRecovery())

	// 动态 CORS 中间件

	DynamicCorsEnabled.Store(conf.AllowCors)
	config.Subscribe(func(event config.ConfigEvent) {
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
	r.Use(func(c *gin.Context) {
		if DynamicCorsEnabled.Load() {
			origin := c.GetHeader("Origin")
			if origin != "" && ws.OriginInCORSAllowlist(origin) {
				c.Header("Access-Control-Allow-Origin", origin)
				c.Header("Vary", "Origin")
				c.Header("Access-Control-Allow-Credentials", "true")
			}
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Origin, Content-Length, Content-Type, Authorization, Accept, X-CSRF-Token, X-Requested-With, Set-Cookie")
			c.Header("Access-Control-Expose-Headers", "Content-Length, Authorization, Set-Cookie")
			c.Header("Access-Control-Max-Age", "43200")
			if c.Request.Method == "OPTIONS" {
				if origin != "" && !ws.OriginInCORSAllowlist(origin) {
					c.AbortWithStatus(403)
					return
				}
				c.AbortWithStatus(204)
				return
			}
		}
		c.Next()
	})

	r.Use(api.IdentityMiddleware())
	r.Use(removeInitialAdminCredentialsAfterFirstSuccessLogin())
	r.Use(api.PrivateSiteMiddleware())

	r.Use(func(c *gin.Context) {
		if len(c.Request.URL.Path) >= 4 && c.Request.URL.Path[:4] == "/api" {
			c.Header("Cache-Control", "no-store")
		}
		c.Header("Content-Security-Policy", defaultContentSecurityPolicy)
		c.Next()
	})

	r.Any("/ping", pingHandler)
	// #region 公开路由
	r.POST("/api/login", public_api.Login)
	r.GET("/api/me", public_api.GetMe)
	r.GET("/api/clients", api.GetClients)
	r.GET("/api/nodes", public_api.GetNodesInformation)
	r.GET("/api/public", public_api.GetPublicSettings)
	r.GET("/api/oauth", public_api.OAuth)
	r.GET("/api/oauth_callback", public_api.OAuthCallback)
	r.POST("/api/logout", api.RequireCSRF(), public_api.Logout)
	r.GET("/api/version", public_api.GetVersion)
	r.GET("/api/recent/:uuid", public_api.GetClientRecentRecords)

	r.GET("/api/records/load", public_api.GetRecordsByUUID)
	r.GET("/api/records/ping", public_api.GetPingRecords)
	r.GET("/api/task/ping", public_api.GetPublicPingTasks)
	r.GET("/api/rpc2", jsonRpc.OnRpcRequest)
	r.POST("/api/rpc2", jsonRpc.OnRpcRequest)
	r.GET("/api/mjpeg_live", public_api.MjpegLiveHandler)
	// #region Agent
	r.POST("/api/clients/register", client.RegisterClient)
	tokenAuthrized := r.Group("/api/clients", api.RequireRole(api.RoleAdmin, api.RoleClient))
	{
		tokenAuthrized.GET("/report", client.WebSocketReport) // websocket
		tokenAuthrized.POST("/uploadBasicInfo", client.UploadBasicInfo)
		tokenAuthrized.POST("/report", client.UploadReport)
		tokenAuthrized.GET("/terminal", terminal.EstablishConnection)
		tokenAuthrized.POST("/task/result", client.TaskResult)
		tokenAuthrized.GET("/ping/tasks", client.GetPingTasks)
		tokenAuthrized.POST("/ping/result", client.UploadPingResult)
	}
	// #region 管理员
	adminAuthrized := r.Group("/api/admin", api.RequireRole(api.RoleAdmin), api.RequireCSRF())
	adminJSON := adminAuthrized.Group("", api.LimitRequestBody(1<<20))
	{
		adminAuthrized.GET("/download/backup", admin.DownloadBackup)
		adminAuthrized.POST("/upload/backup", admin.UploadBackup)
		// test
		testGroup := adminJSON.Group("/test")
		{
			testGroup.GET("/geoip", test.TestGeoIp)
			testGroup.POST("/sendMessage", test.TestSendMessage)
		}
		// update
		updateGroup := adminJSON.Group("/update")
		{
			updateGroup.POST("/mmdb", update.UpdateMmdbGeoIP)
			updateGroup.POST("/user", update.UpdateUser)
			updateGroup.POST("/favicon", update.DeleteFavicon)
		}
		adminAuthrized.PUT("/update/favicon", update.UploadFavicon)
		// tasks
		taskGroup := adminJSON.Group("/task")
		{
			taskGroup.GET("/all", admin.GetTasks)
			taskGroup.POST("/exec", admin.Exec)
			taskGroup.GET("/:task_id", admin.GetTaskById)
			taskGroup.GET("/:task_id/result", admin.GetTaskResultsByTaskId)
			taskGroup.GET("/:task_id/result/:uuid", admin.GetSpecificTaskResult)
			taskGroup.GET("/client/:uuid", admin.GetTasksByClientId)
		}
		// settings
		settingsGroup := adminJSON.Group("/settings")
		{
			settingsGroup.GET("/", admin.GetSettings)
			settingsGroup.POST("/", admin.EditSettings)
			settingsGroup.POST("/oidc", admin.SetOidcProvider)
			settingsGroup.GET("/oidc", admin.GetOidcProvider)
			settingsGroup.POST("/message-sender", admin.SetMessageSenderProvider)
			settingsGroup.GET("/message-sender", admin.GetMessageSenderProvider)
		}
		// themes
		themeGroup := adminJSON.Group("/theme")
		{
			themeGroup.GET("/list", admin.ListThemes)
			themeGroup.POST("/delete", admin.DeleteTheme)
			themeGroup.POST("/set", admin.SetTheme)
			themeGroup.POST("/update", admin.UpdateTheme)
			themeGroup.POST("/settings", admin.UpdateThemeSettings)
		}
		adminAuthrized.PUT("/theme/upload", admin.UploadTheme)
		adminAuthrized.POST("/theme/import", admin.ImportTheme)
		// clients
		clientGroup := adminJSON.Group("/client")
		{
			clientGroup.POST("/add", admin.AddClient)
			clientGroup.GET("/list", admin.ListClients)
			clientGroup.GET("/:uuid", admin.GetClient)
			clientGroup.POST("/:uuid/edit", admin.EditClient)
			clientGroup.POST("/:uuid/remove", admin.RemoveClient)
			clientGroup.POST("/:uuid/force-remove", admin.ForceRemoveClient)
			clientGroup.GET("/:uuid/token", admin.GetClientToken)
			clientGroup.POST("/order", admin.OrderWeight)
			// client terminal
			clientGroup.GET("/:uuid/terminal", terminal.RequestTerminal)
		}

		// records
		recordGroup := adminJSON.Group("/record")
		{
			recordGroup.POST("/clear", admin.ClearRecord)
			recordGroup.POST("/clear/all", admin.ClearAllRecords)
		}
		// oauth2
		oauth2Group := adminJSON.Group("/oauth2")
		{
			oauth2Group.POST("/bind", admin.BindingExternalAccount)
			oauth2Group.POST("/unbind", admin.UnbindExternalAccount)
		}
		sessionGroup := adminJSON.Group("/session")
		{
			sessionGroup.GET("/get", admin.GetSessions)
			sessionGroup.POST("/remove", admin.DeleteSession)
			sessionGroup.POST("/remove/all", admin.DeleteAllSession)
		}
		two_factorGroup := adminJSON.Group("/2fa")
		{
			two_factorGroup.GET("/generate", admin.Generate2FA)
			two_factorGroup.POST("/enable", admin.Enable2FA)
			two_factorGroup.POST("/disable", admin.Disable2FA)
		}
		adminJSON.GET("/logs", log_api.GetLogs)

		// clipboard
		clipboardGroup := adminJSON.Group("/clipboard")
		{
			clipboardGroup.GET("/:id", clipboard.GetClipboard)
			clipboardGroup.GET("", clipboard.ListClipboard)
			clipboardGroup.POST("", clipboard.CreateClipboard)
			clipboardGroup.POST("/:id", clipboard.UpdateClipboard)
			clipboardGroup.POST("/remove", clipboard.BatchDeleteClipboard)
			clipboardGroup.POST("/:id/remove", clipboard.DeleteClipboard)
		}

		notificationGroup := adminJSON.Group("/notification")
		{
			// offline notifications
			notificationGroup.GET("/offline", notification.ListOfflineNotifications)
			notificationGroup.POST("/offline/edit", notification.EditOfflineNotification)
			notificationGroup.POST("/offline/enable", notification.EnableOfflineNotification)
			notificationGroup.POST("/offline/disable", notification.DisableOfflineNotification)
			loadAlertGroup := notificationGroup.Group("/load")
			{
				loadAlertGroup.GET("/", notification.GetAllLoadNotifications)
				loadAlertGroup.POST("/add", notification.AddLoadNotification)
				loadAlertGroup.POST("/delete", notification.DeleteLoadNotification)
				loadAlertGroup.POST("/edit", notification.EditLoadNotification)
			}
		}

		pingTaskGroup := adminJSON.Group("/ping")
		{
			pingTaskGroup.GET("/", admin.GetAllPingTasks)
			pingTaskGroup.POST("/add", admin.AddPingTask)
			pingTaskGroup.POST("/delete", admin.DeletePingTask)
			pingTaskGroup.POST("/edit", admin.EditPingTask)
			pingTaskGroup.POST("/order", admin.OrderPingTask)

		}

		// subscriptions
		subscriptionGroup := adminJSON.Group("/subscription")
		{
			subscriptionGroup.GET("/list", admin.ListSubscriptions)
			subscriptionGroup.POST("/add", admin.AddSubscription)
			subscriptionGroup.POST("/:id/edit", admin.EditSubscription)
			subscriptionGroup.POST("/:id/remove", admin.RemoveSubscription)
			subscriptionGroup.GET("/stats", admin.GetSubscriptionStats)
		}

	}

	public.Static(r.Group("/"), func(handlers ...gin.HandlerFunc) {
		r.NoRoute(handlers...)
	})

	srv := &http.Server{
		Addr:    flags.Listen,
		Handler: r,
	}
	log.Printf("Starting server on %s ...", flags.Listen)
	serverErrCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			OnFatal(err)
			serverErrCh <- err
		}
	}()

	select {
	case err := <-serverErrCh:
		stop()
		return fmt.Errorf("listen: %w", err)
	case <-stopCtx.Done():
	}

	stop()
	OnShutdown()
	ctx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("server forced to shutdown: %w", err)
	}
	return nil
}

func InitDatabase() error {
	// // 打印数据库类型和连接信息
	// if flags.DatabaseType == "mysql" {
	// 	log.Printf("使用 MySQL 数据库连接: %s@%s:%s/%s",
	// 		flags.DatabaseUser, flags.DatabaseHost, flags.DatabasePort, flags.DatabaseName)
	// 	log.Printf("环境变量配置: [WAIT_DB_TYPE=%s] [WAIT_DB_HOST=%s] [WAIT_DB_PORT=%s] [WAIT_DB_USER=%s] [WAIT_DB_NAME=%s]",
	// 		os.Getenv("WAIT_DB_TYPE"), os.Getenv("WAIT_DB_HOST"), os.Getenv("WAIT_DB_PORT"),
	// 		os.Getenv("WAIT_DB_USER"), os.Getenv("WAIT_DB_NAME"))
	// } else {
	// 	log.Printf("使用 SQLite 数据库文件: %s", flags.DatabaseFile)
	// 	log.Printf("环境变量配置: [WAIT_DB_TYPE=%s] [WAIT_DB_FILE=%s]",
	// 		os.Getenv("WAIT_DB_TYPE"), os.Getenv("WAIT_DB_FILE"))
	// }
	var count int64 = 0
	db, err := dbcore.GetDB()
	if err != nil {
		return fmt.Errorf("failed to initialize database: %w", err)
	}
	if db.Model(&models.User{}).Count(&count); count == 0 {
		user, passwd, err := accounts.CreateDefaultAdminAccount()
		if err != nil {
			return fmt.Errorf("failed to create default admin account: %w", err)
		}
		credentialPath, credErr := writeInitialAdminCredentials(user, passwd)
		if credErr != nil {
			log.Printf("Default admin account created for %s, but failed to persist initial credentials: %v", user, credErr)
			return nil
		}
		log.Printf("Default admin account created for %s. Initial credentials written to %s", user, credentialPath)
	} else {
		if removed, err := cleanupInitialAdminCredentials(); err == nil && removed {
			log.Printf("Removed stale initial admin credentials file")
		}
	}
	legacyCount, err := accounts.LegacyPasswordUserCount()
	if err != nil {
		log.Printf("Failed to scan legacy password users: %v", err)
		return nil
	}
	if legacyCount > 0 {
		log.Printf("Detected %d account(s) still using legacy password hash; hashes will be upgraded on successful login", legacyCount)
	}
	return nil
}

// #region 定时任务
func DoScheduledWork(ctx context.Context) {
	tasks.ReloadPingSchedule()
	d_notification.ReloadLoadNotificationSchedule()
	ticker := time.NewTicker(time.Minute * 30)
	minute := time.NewTicker(60 * time.Second)
	//records.DeleteRecordBefore(time.Now().Add(-time.Hour * 24 * 30))
	records.CompactRecord()
	go notifier.CheckExpireScheduledWork()
	for {
		cfg, _ := config.GetManyAs[config.Legacy]()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			records.DeleteRecordBefore(time.Now().Add(-time.Hour * time.Duration(cfg.RecordPreserveTime)))
			records.CompactRecord()
			tasks.ClearTaskResultsByTimeBefore(time.Now().Add(-time.Hour * time.Duration(cfg.RecordPreserveTime)))
			tasks.DeletePingRecordsBefore(time.Now().Add(-time.Hour * time.Duration(cfg.PingRecordPreserveTime)))
			auditlog.RemoveOldLogs()
		case <-minute.C:
			api.SaveClientReportToDB()
			if !cfg.RecordEnabled {
				records.DeleteAll()
				tasks.DeleteAllPingRecords()
			}
			// 每分钟检查一次流量提醒
			go notifier.CheckTraffic()
		}
	}

}

func OnShutdown() {
	auditlog.Log("", "", "server is shutting down", "info")
	if err := api.SaveClientReportToDB(); err != nil {
		log.Printf("Failed to flush client reports during shutdown: %v", err)
	}
	cloudflared.Kill()
}

func OnFatal(err error) {
	auditlog.Log("", "", "server encountered a fatal error: "+err.Error(), "error")
	cloudflared.Kill()
}
