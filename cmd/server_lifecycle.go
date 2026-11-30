package cmd

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/accounts"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/trafficstate"
	"github.com/wait/wait/utils/cloudflared"
)

var (
	flushClientReportsFn = api.SaveClientReportToDB
	flushTrafficStateFn  = trafficstate.FlushDirty
)

const (
	serverReadHeaderTimeout = 10 * time.Second
	serverIdleTimeout       = 2 * time.Minute
	serverMaxHeaderBytes    = 1 << 20
)

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: serverReadHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
		MaxHeaderBytes:    serverMaxHeaderBytes,
	}
}

// listenAndServe starts the HTTP server and blocks until the stop context is
// cancelled or a fatal listen error occurs. On shutdown it flushes state and
// gives in-flight requests up to 5 seconds to complete.
func listenAndServe(r *gin.Engine, stopCtx context.Context, stop context.CancelFunc) error {
	srv := newHTTPServer(flags.Listen, r)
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
	shutdownErr := srv.Shutdown(ctx)
	// review-2026-11-30 P2-5: wait for the periodic traffic flush loop to exit,
	// then synchronously flush pending client reports and dirty traffic states
	// AFTER srv.Shutdown has drained all in-flight agent requests.
	waitTrafficFlush()
	if err := flushClientReportsFn(); err != nil {
		log.Printf("Failed to flush client reports during shutdown: %v", err)
	}
	if err := flushTrafficStateFn(); err != nil {
		log.Printf("Failed to flush traffic state during shutdown: %v", err)
	}
	// 在 HTTP 完全停止后再关闭异步写入队列：in-flight 请求在优雅关闭窗口内产生的
	// 审计条目 / session latest-online 更新也能被 drain 落库
	// （两者异步化后，不 Close 会丢队列残留，review High）。
	auditlog.Close()
	accounts.CloseLatestWorker()
	if shutdownErr != nil {
		return fmt.Errorf("server forced to shutdown: %w", shutdownErr)
	}
	return nil
}

// OnShutdown is called during graceful server shutdown. It queues the shutdown
// audit event and kills the cloudflared tunnel process. Pending client reports
// and traffic states are flushed in listenAndServe after srv.Shutdown finishes
// draining in-flight requests (review-2026-11-30 P2-5).
func OnShutdown() {
	auditlog.Log("", "", "server is shutting down", "info")
	cloudflared.Kill()
}

// OnFatal is called when the server encounters a fatal error. It logs the
// event and kills the cloudflared tunnel process.
func OnFatal(err error) {
	auditlog.Log("", "", "server encountered a fatal error: "+err.Error(), "error")
	// fatal 路径不走优雅关闭，直接在此 drain 审计队列，保证错误事件落盘。
	auditlog.Close()
	cloudflared.Kill()
}
