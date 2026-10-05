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
	"github.com/wait/wait/utils/cloudflared"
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

// OnShutdown is called during graceful server shutdown. It flushes pending
// client reports to the database and kills the cloudflared tunnel process.
// 审计队列的 drain 由调用方（listenAndServe）在 srv.Shutdown 完成后通过
// auditlog.Close 完成，这里只需先把 shutdown 事件本身入队。
func OnShutdown() {
	auditlog.Log("", "", "server is shutting down", "info")
	if err := api.SaveClientReportToDB(); err != nil {
		log.Printf("Failed to flush client reports during shutdown: %v", err)
	}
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
