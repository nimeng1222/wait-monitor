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
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/utils/cloudflared"
)

// listenAndServe starts the HTTP server and blocks until the stop context is
// cancelled or a fatal listen error occurs. On shutdown it flushes state and
// gives in-flight requests up to 5 seconds to complete.
func listenAndServe(r *gin.Engine, stopCtx context.Context, stop context.CancelFunc) error {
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

// OnShutdown is called during graceful server shutdown. It flushes pending
// client reports to the database and kills the cloudflared tunnel process.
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
	cloudflared.Kill()
}
