package cmd

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/cmd/flags"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
)

func TestNewHTTPServerHasResourceBounds(t *testing.T) {
	handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	srv := newHTTPServer("127.0.0.1:0", handler)
	if srv.ReadHeaderTimeout != serverReadHeaderTimeout {
		t.Fatalf("ReadHeaderTimeout = %s, want %s", srv.ReadHeaderTimeout, serverReadHeaderTimeout)
	}
	if srv.IdleTimeout != serverIdleTimeout {
		t.Fatalf("IdleTimeout = %s, want %s", srv.IdleTimeout, serverIdleTimeout)
	}
	if srv.MaxHeaderBytes != serverMaxHeaderBytes {
		t.Fatalf("MaxHeaderBytes = %d, want %d", srv.MaxHeaderBytes, serverMaxHeaderBytes)
	}
	if srv.Handler == nil {
		t.Fatal("handler was not configured")
	}
}

// review-2026-11-30 P2-5: listenAndServe must wait for srv.Shutdown to drain
// in-flight requests BEFORE running the final client-report and traffic-state flushes.
func TestListenAndServeFlushesReportsAndTrafficStateAfterShutdownDrain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	_ = dbcore.GetDBInstance()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	prevListen := flags.Listen
	flags.Listen = addr
	t.Cleanup(func() { flags.Listen = prevListen })

	var reqDrained atomic.Bool
	var reportFlushedAfterDrain atomic.Bool
	var trafficFlushedAfterDrain atomic.Bool
	var reportFlushCalls atomic.Int32
	var trafficFlushCalls atomic.Int32

	prevReportFlush := flushClientReportsFn
	prevTrafficFlush := flushTrafficStateFn
	prevStopPing := stopPingWriterFn
	prevCloseWS := closeWSGoingAwayFn
	prevOptimize := runDBOptimizeFn
	prevCheckpoint := checkpointWALFn
	prevCloseDB := closeDBFn

	var stopPingCalls, closeWSCalls, optimizeCalls, checkpointCalls, closeDBCalls atomic.Int32
	flushClientReportsFn = func() error {
		reportFlushCalls.Add(1)
		reportFlushedAfterDrain.Store(reqDrained.Load())
		return nil
	}
	flushTrafficStateFn = func() error {
		trafficFlushCalls.Add(1)
		trafficFlushedAfterDrain.Store(reqDrained.Load())
		return nil
	}
	stopPingWriterFn = func(ctx context.Context) error {
		stopPingCalls.Add(1)
		return nil
	}
	closeWSGoingAwayFn = func() {
		closeWSCalls.Add(1)
	}
	runDBOptimizeFn = func() {
		optimizeCalls.Add(1)
	}
	checkpointWALFn = func() error {
		checkpointCalls.Add(1)
		return nil
	}
	closeDBFn = func() error {
		closeDBCalls.Add(1)
		return nil
	}
	t.Cleanup(func() {
		flushClientReportsFn = prevReportFlush
		flushTrafficStateFn = prevTrafficFlush
		stopPingWriterFn = prevStopPing
		closeWSGoingAwayFn = prevCloseWS
		runDBOptimizeFn = prevOptimize
		checkpointWALFn = prevCheckpoint
		closeDBFn = prevCloseDB
	})

	reqEntered := make(chan struct{})
	allowFinish := make(chan struct{})

	r := gin.New()
	r.GET("/in-flight", func(c *gin.Context) {
		close(reqEntered)
		<-allowFinish
		reqDrained.Store(true)
		c.String(http.StatusOK, "done")
	})

	stopCtx, stop := context.WithCancel(context.Background())
	defer stop()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- listenAndServe(r, stopCtx, stop)
	}()

	// Wait for server to start accepting connections and start one in-flight request.
	reqDone := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := http.Get("http://" + addr + "/in-flight")
			if err == nil {
				_ = resp.Body.Close()
				reqDone <- nil
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		reqDone <- context.DeadlineExceeded
	}()

	select {
	case <-reqEntered:
	case err := <-reqDone:
		t.Fatalf("in-flight request ended early: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight request to reach handler")
	}

	// Trigger graceful shutdown while /in-flight is still running.
	stop()
	time.Sleep(50 * time.Millisecond)

	// Neither flush may run BEFORE the in-flight request drains!
	if reportFlushCalls.Load() != 0 || trafficFlushCalls.Load() != 0 {
		t.Fatalf("flushes ran prematurely before srv.Shutdown drained in-flight requests: reports=%d traffic=%d",
			reportFlushCalls.Load(), trafficFlushCalls.Load())
	}

	close(allowFinish)
	if err := <-reqDone; err != nil {
		t.Fatalf("in-flight request error: %v", err)
	}
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("listenAndServe returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for listenAndServe to shut down")
	}

	if reportFlushCalls.Load() != 1 || !reportFlushedAfterDrain.Load() {
		t.Fatalf("expected report flush once after drain, calls=%d afterDrain=%v", reportFlushCalls.Load(), reportFlushedAfterDrain.Load())
	}
	if trafficFlushCalls.Load() != 1 || !trafficFlushedAfterDrain.Load() {
		t.Fatalf("expected traffic flush once after drain, calls=%d afterDrain=%v", trafficFlushCalls.Load(), trafficFlushedAfterDrain.Load())
	}
	if closeWSCalls.Load() != 1 || stopPingCalls.Load() != 1 || optimizeCalls.Load() != 1 || checkpointCalls.Load() != 1 || closeDBCalls.Load() != 1 {
		t.Fatalf("expected shutdown sequence hooks once each: ws=%d ping=%d opt=%d wal=%d closeDB=%d",
			closeWSCalls.Load(), stopPingCalls.Load(), optimizeCalls.Load(), checkpointCalls.Load(), closeDBCalls.Load())
	}
}

// review-2026-11-30 N14: runHeavyCleanupOnce prunes old resolved incidents (>90d).
func TestRunHeavyCleanupOncePrunesOldResolvedIncidents(t *testing.T) {
	db := dbcore.GetDBInstance()
	oldTime := models.FromTime(time.Now().Add(-120 * 24 * time.Hour))
	inc := models.Incident{
		Fingerprint: "offline:heavy-cleanup-prune-test",
		SourceType:  "offline",
		SourceID:    "heavy-cleanup-prune-test",
		Status:      "resolved",
		FirstSeenAt: oldTime,
		LastSeenAt:  oldTime,
		ResolvedAt:  oldTime,
	}
	if err := db.Create(&inc).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Where("id = ?", inc.Id).Delete(&models.Incident{}).Error
	})

	runHeavyCleanupOnce(context.Background())

	var remaining int64
	if err := db.Model(&models.Incident{}).Where("id = ?", inc.Id).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected runHeavyCleanupOnce to prune resolved incident older than 90d, still found %d", remaining)
	}
}
