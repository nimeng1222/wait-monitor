package cmd

import (
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/api/admin"
	"github.com/wait/wait/api/admin/clipboard"
	log_api "github.com/wait/wait/api/admin/log"
	admin_monitoring "github.com/wait/wait/api/admin/monitoring"
	"github.com/wait/wait/api/admin/notification"
	"github.com/wait/wait/api/admin/test"
	"github.com/wait/wait/api/admin/update"
	"github.com/wait/wait/api/client"
	"github.com/wait/wait/api/jsonRpc"
	public_api "github.com/wait/wait/api/public"
	"github.com/wait/wait/public"
	"github.com/wait/wait/utils/ratelimit"
)

// 公开端点限流器：保护未认证的监控数据接口免遭高频抓取。
// - 60 次/分钟 burst；超出后指数退避锁定（1s → 5min）。
// - 状态 30 分钟无活动自动过期。
// - 仅作用于公开读端点，admin 写路由走独立鉴权不受影响。
var publicReadLimiter = ratelimit.New(
	ratelimit.WithMaxBurst(60),
	ratelimit.WithWindow(time.Minute),
)

// review-2026-11-30 P1-4/N19: dedicated IP rate limiters for login and agent registration.
var loginIPLimiter = ratelimit.New(
	ratelimit.WithMaxBurst(30),
	ratelimit.WithWindow(time.Minute),
)

var registerLimiter = ratelimit.New(
	ratelimit.WithMaxBurst(20),
	ratelimit.WithWindow(time.Minute),
)

// RegisterRoutes registers all HTTP routes on the given gin.Engine.
// Extracted from server.go to reduce startup complexity.
func RegisterRoutes(r *gin.Engine) {
	// Public routes
	r.POST("/api/login", loginIPLimiter.Middleware(), api.LimitPublicRequestBody(1<<20), public_api.Login)
	r.GET("/api/me", publicReadLimiter.Middleware(), public_api.GetMe)
	r.GET("/api/clients", publicReadLimiter.Middleware(), api.GetClients)
	r.GET("/api/nodes", publicReadLimiter.Middleware(), public_api.GetNodesInformation)
	r.GET("/api/public", publicReadLimiter.Middleware(), public_api.GetPublicSettings)
	r.GET("/api/public/incidents/summary", publicReadLimiter.Middleware(), public_api.GetPublicIncidentSummary)
	// 未认证端点，每次调用都会往 provider 的 state 缓存里写一条记录。
	// review-2026-07-26 P1-7
	r.GET("/api/oauth", publicReadLimiter.Middleware(), public_api.OAuth)
	r.GET("/api/oauth_callback", publicReadLimiter.Middleware(), public_api.OAuthCallback)
	// OAuth 登录的第二因素（review-2026-07-26 P1-3）。回调只会把用户置为
	// "待验证"，会话要等这里校验通过才签发。
	r.GET("/api/oauth/2fa", publicReadLimiter.Middleware(), public_api.OAuth2FAStatus)
	r.POST("/api/oauth/2fa", publicReadLimiter.Middleware(), api.RequireCSRF(), api.LimitPublicRequestBody(1<<20), public_api.OAuth2FAVerify)
	r.POST("/api/oauth/2fa/cancel", publicReadLimiter.Middleware(), api.RequireCSRF(), api.LimitPublicRequestBody(1<<20), public_api.OAuth2FACancel)
	r.POST("/api/logout", api.RequireCSRF(), public_api.Logout)
	r.GET("/api/version", public_api.GetVersion)
	r.GET("/api/recent/:uuid", publicReadLimiter.Middleware(), public_api.GetClientRecentRecords)

	r.GET("/api/records/load", publicReadLimiter.Middleware(), public_api.GetRecordsByUUID)
	r.GET("/api/records/ping", publicReadLimiter.Middleware(), public_api.GetPingRecords)
	r.GET("/api/records/ping/batch", publicReadLimiter.Middleware(), public_api.GetPingRecordsBatch)
	r.GET("/api/task/ping", publicReadLimiter.Middleware(), public_api.GetPublicPingTasks)
	r.GET("/api/rpc2", publicReadLimiter.Middleware(), jsonRpc.OnRpcRequest)
	r.POST("/api/rpc2", publicReadLimiter.Middleware(), api.RequireCSRF(), api.LimitPublicRequestBody(1<<20), jsonRpc.OnRpcRequest)
	// MJPEG 是全部公开路由里最贵的一个（未认证、无限流式响应、2s 一帧 1280px JPEG），
	// 上一轮给 6 个公开读接口挂限流时漏掉了它。review-2026-07-26 P0-2
	r.GET("/api/mjpeg_live", publicReadLimiter.Middleware(), public_api.MjpegLiveHandler)

	// Agent routes
	r.POST("/api/clients/register", registerLimiter.Middleware(), api.LimitPublicRequestBody(1<<20), client.RegisterClient)
	tokenAuthrized := r.Group("/api/clients", api.RequireRole(api.RoleAdmin, api.RoleClient))
	{
		tokenAuthrized.GET("/report", client.WebSocketReport)
		tokenAuthrized.POST("/uploadBasicInfo", api.LimitAgentRequestBody(1<<20), client.UploadBasicInfo)
		tokenAuthrized.POST("/report", api.LimitAgentRequestBody(1<<20), client.UploadReport)
		// 任务结果上报入口保留：老版本 agent 仍会 POST 结果（review-2026-10-05）。
		tokenAuthrized.POST("/task/result", api.LimitAgentRequestBody(1<<20), client.TaskResult)
		tokenAuthrized.GET("/ping/tasks", client.GetPingTasks)
		tokenAuthrized.POST("/ping/result", api.LimitAgentRequestBody(1<<20), client.UploadPingResult)
		// 能力协商：agent 询问主控是否接受 host_temp 字段。旧主控无此路由 → 404，
		// agent 保持关闭。新增公开/客户端路由须显式决定限流与 publicPaths（AGENTS.md）。
		// review-2026-09-23 T3A
		tokenAuthrized.GET("/report-features", client.ReportFeatures)
	}

	// Admin routes
	adminAuthrized := r.Group("/api/admin", api.RequireRole(api.RoleAdmin), api.RequireAPIKeyPolicy(), api.RequireCSRF())
	adminJSON := adminAuthrized.Group("", api.LimitAdminRequestBody(1<<20))
	{
		adminAuthrized.GET("/download/backup", admin.DownloadBackup)
		adminAuthrized.GET("/download/export", admin.DownloadSanitizedExport)
		adminAuthrized.POST("/upload/backup", api.LimitAdminRequestBodyWithDeadline(500<<20, 5*time.Minute), admin.UploadBackup)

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
			updateGroup.GET("/system", update.GetSystemUpdateStatus)
			updateGroup.GET("/system/check", update.CheckSystemUpdate)
			updateGroup.POST("/system/upgrade", update.UpgradeSystem)
		}
		adminAuthrized.PUT("/update/favicon", api.LimitAdminRequestBodyWithDeadline(5<<20, time.Minute), update.UploadFavicon)

		// settings
		settingsGroup := adminJSON.Group("/settings")
		{
			settingsGroup.GET("/", admin.GetSettings)
			settingsGroup.POST("/", admin.EditSettings)
			settingsGroup.POST("/share-token", admin.CreateShareToken)
			settingsGroup.DELETE("/share-token", admin.RevokeShareToken)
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
		adminAuthrized.PUT("/theme/upload", api.LimitAdminRequestBodyWithDeadline(100<<20, 2*time.Minute), admin.UploadTheme)
		adminAuthrized.POST("/theme/import", api.LimitAdminRequestBody(1<<20), admin.ImportTheme)

		// clients
		clientGroup := adminJSON.Group("/client")
		{
			clientGroup.POST("/add", admin.AddClient)
			clientGroup.GET("/list", admin.ListClients)
			clientGroup.GET("/:uuid", admin.GetClient)
			clientGroup.POST("/:uuid/edit", admin.EditClient)
			clientGroup.POST("/:uuid/remove", admin.RemoveClient)
			// 这个接口会**轮换** agent token（处理器内部调的是 clients.ResetClientToken），
			// 所以必须是 POST：GET 被 RequireCSRF 豁免，而且浏览器预取、爬虫、任何
			// 幂等重放都会静默换掉线上 agent 的凭证让节点掉线。
			// review-2026-07-26 P1-1
			clientGroup.POST("/:uuid/token/reset", admin.ResetClientToken)
			clientGroup.POST("/order", admin.OrderWeight)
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
			// review-2026-12-10: removed legacy GET /api/admin/2fa/generate; only
			// CSRF-protected POST is allowed for 2FA secret generation.
			two_factorGroup.POST("/generate", admin.Generate2FA)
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
			// 第二期：通知渠道规则（多 provider 路由 / 回退 / 升级）。
			// 只搬运 provider 名称与顺序，不触碰任何凭据。
			channelGroup := notificationGroup.Group("/channels")
			{
				channelGroup.GET("/", notification.GetNotificationChannels)
				channelGroup.PUT("/:source", notification.SetNotificationChannel)
				channelGroup.DELETE("/:source", notification.DeleteNotificationChannel)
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

		monitoringGroup := adminJSON.Group("/monitoring")
		{
			monitoringGroup.GET("/checks", admin_monitoring.ListChecks)
			monitoringGroup.POST("/checks", admin_monitoring.CreateCheck)
			monitoringGroup.POST("/checks/:id", admin_monitoring.UpdateCheck)
			monitoringGroup.POST("/checks/:id/delete", admin_monitoring.DeleteCheck)
			monitoringGroup.POST("/checks/:id/run", admin_monitoring.RunCheck)
			monitoringGroup.GET("/checks/:id/results", admin_monitoring.ListResults)
			monitoringGroup.GET("/incidents", admin_monitoring.ListIncidents)
			monitoringGroup.GET("/incidents/summary", admin_monitoring.GetIncidentSummary)
			monitoringGroup.GET("/incidents/:id", admin_monitoring.GetIncident)
			monitoringGroup.POST("/incidents/:id/acknowledge", admin_monitoring.AcknowledgeIncident)
			monitoringGroup.POST("/incidents/:id/mute", admin_monitoring.MuteIncident)
			monitoringGroup.POST("/incidents/:id/unmute", admin_monitoring.UnmuteIncident)
			monitoringGroup.GET("/maintenance", admin_monitoring.ListMaintenanceWindows)
			monitoringGroup.POST("/maintenance", admin_monitoring.CreateMaintenanceWindow)
			monitoringGroup.POST("/maintenance/:id", admin_monitoring.UpdateMaintenanceWindow)
			monitoringGroup.POST("/maintenance/:id/delete", admin_monitoring.DeleteMaintenanceWindow)
			monitoringGroup.GET("/openai/relays", admin_monitoring.ListOpenAIRelays)
			monitoringGroup.POST("/openai/relays", admin_monitoring.CreateOpenAIRelay)
			monitoringGroup.POST("/openai/relays/:id", admin_monitoring.UpdateOpenAIRelay)
			monitoringGroup.POST("/openai/relays/:id/delete", admin_monitoring.DeleteOpenAIRelay)
			monitoringGroup.GET("/openai/status", admin_monitoring.GetOpenAIStatus)
		}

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
}
