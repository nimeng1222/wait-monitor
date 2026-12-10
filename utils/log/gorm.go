package log

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	wait_utils "github.com/wait/wait/utils"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"gorm.io/gorm/utils"
)

// GormLogger 实现 gorm.io/gorm/logger.Interface
type GormLogger struct {
	SlowThreshold             time.Duration
	IgnoreRecordNotFoundError bool
	LogLevel                  gormlogger.LogLevel
}

// NewGormLogger 创建 GORM logger
func NewGormLogger() *GormLogger {
	return &GormLogger{
		SlowThreshold:             200 * time.Millisecond,
		IgnoreRecordNotFoundError: true,
		// review-2026-12-10: default release builds to Warn (not Silent) so slow
		// queries (>200ms) and DB errors remain visible in production.
		LogLevel: func(hash string) gormlogger.LogLevel {
			if hash == "unknown" {
				return gormlogger.Info
			}
			return gormlogger.Warn
		}(wait_utils.VersionHash),
	}
}

func (l *GormLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	newlogger := *l
	newlogger.LogLevel = level
	return &newlogger
}

// ParamsFilter prevents GORM from interpolating credentials into SQL before
// Trace is called. Diagnostic output below also omits SQL literals and raw
// driver errors, which may echo secret values. review-2026-10-24 S03
func (l *GormLogger) ParamsFilter(_ context.Context, sql string, _ ...interface{}) (string, []interface{}) {
	return sql, nil
}

func (l *GormLogger) Info(ctx context.Context, msg string, data ...interface{}) {
	if l.LogLevel >= gormlogger.Info {
		slog.InfoContext(ctx, fmt.Sprintf(msg, data...))
	}
}

func (l *GormLogger) Warn(ctx context.Context, msg string, data ...interface{}) {
	if l.LogLevel >= gormlogger.Warn {
		slog.WarnContext(ctx, fmt.Sprintf(msg, data...))
	}
}

func (l *GormLogger) Error(ctx context.Context, msg string, data ...interface{}) {
	if l.LogLevel >= gormlogger.Error {
		slog.ErrorContext(ctx, fmt.Sprintf(msg, data...))
	}
}

func (l *GormLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if l.LogLevel <= gormlogger.Silent {
		return
	}

	elapsed := time.Since(begin)
	_, rows := fc()

	fileWithLineNum := utils.FileWithLineNum()

	handler := slog.Default().Handler()

	switch {
	case err != nil && l.LogLevel >= gormlogger.Error && (!errors.Is(err, gorm.ErrRecordNotFound) || !l.IgnoreRecordNotFoundError):
		msg := fmt.Sprintf("[%.3fms] [rows:%d] database query failed (%T) (%s)",
			float64(elapsed.Nanoseconds())/1e6, rows, err, fileWithLineNum)
		r := slog.NewRecord(time.Now(), slog.LevelError, msg, 0)
		r.AddAttrs(slog.String("_group", "GORM"))
		if handler.Enabled(ctx, r.Level) {
			_ = handler.Handle(ctx, r)
		}
	case elapsed > l.SlowThreshold && l.SlowThreshold != 0 && l.LogLevel >= gormlogger.Warn:
		msg := fmt.Sprintf("[%.3fms] [rows:%d] slow database query (%s)",
			float64(elapsed.Nanoseconds())/1e6, rows, fileWithLineNum)
		r := slog.NewRecord(time.Now(), slog.LevelWarn, msg, 0)
		r.AddAttrs(slog.String("_group", "GORM"))
		if handler.Enabled(ctx, r.Level) {
			_ = handler.Handle(ctx, r)
		}
	case l.LogLevel >= gormlogger.Info:
		msg := fmt.Sprintf("[%.3fms] [rows:%d] database query (%s)",
			float64(elapsed.Nanoseconds())/1e6, rows, fileWithLineNum)
		r := slog.NewRecord(time.Now(), slog.LevelDebug, msg, 0)
		r.AddAttrs(slog.String("_group", "GORM"))
		if handler.Enabled(ctx, r.Level) {
			_ = handler.Handle(ctx, r)
		}
	}
}
