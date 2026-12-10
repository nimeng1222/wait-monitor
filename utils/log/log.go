package log

import (
	"context"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

func Green(format string, v ...interface{}) string {
	return fmt.Sprintf("\033[32m"+format+"\033[0m", v...)
}

func Yellow(format string, v ...interface{}) string {
	return fmt.Sprintf("\033[33m"+format+"\033[0m", v...)
}

func Red(format string, v ...interface{}) string {
	return fmt.Sprintf("\033[31m"+format+"\033[0m", v...)
}

func Blue(format string, v ...interface{}) string {
	return fmt.Sprintf("\033[34m"+format+"\033[0m", v...)
}

func Cyan(format string, v ...interface{}) string {
	return fmt.Sprintf("\033[36m"+format+"\033[0m", v...)
}

func Gray(format string, v ...interface{}) string {
	return fmt.Sprintf("\033[90m"+format+"\033[0m", v...)
}

func White(format string, v ...interface{}) string {
	return fmt.Sprintf("\033[37m"+format+"\033[0m", v...)
}

// isTerminalWriter detects whether w is attached to an interactive terminal so
// ANSI color escape sequences are omitted when piped to files or log collectors.
// review-2026-12-10
func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

type LogHandler struct {
	mu       *sync.Mutex // review-2026-12-10: shared across clones to serialize writes to w
	w        io.Writer
	level    slog.Level
	group    string
	attrs    []slog.Attr
	useColor bool
}

func NewHandler(w io.Writer, level slog.Level) *LogHandler {
	return &LogHandler{
		mu:       &sync.Mutex{},
		w:        w,
		level:    level,
		group:    "",
		useColor: isTerminalWriter(w) && os.Getenv("NO_COLOR") == "",
	}
}

// NewConfiguredHandler returns a JSON slog handler when WAIT_LOG_FORMAT=json,
// or the text LogHandler otherwise. review-2026-12-10
func NewConfiguredHandler(w io.Writer, level slog.Level) slog.Handler {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("WAIT_LOG_FORMAT")), "json") {
		return slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})
	}
	return NewHandler(w, level)
}

func (h *LogHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h *LogHandler) formatLevel(level slog.Level, group string) string {
	var raw string
	switch level {
	case slog.LevelDebug:
		if group != "" {
			raw = fmt.Sprintf("[DEBUG/%s]", group)
		} else {
			raw = "[DEBUG]"
		}
		if h.useColor {
			return Cyan("%s", raw)
		}
	case slog.LevelInfo:
		if group != "" {
			raw = fmt.Sprintf("[INFO/%s]", group)
		} else {
			raw = "[INFO]"
		}
		if h.useColor {
			return Green("%s", raw)
		}
	case slog.LevelWarn:
		if group != "" {
			raw = fmt.Sprintf("[WARN/%s]", group)
		} else {
			raw = "[WARN]"
		}
		if h.useColor {
			return Yellow("%s", raw)
		}
	case slog.LevelError:
		if group != "" {
			raw = fmt.Sprintf("[ERROR/%s]", group)
		} else {
			raw = "[ERROR]"
		}
		if h.useColor {
			return Red("%s", raw)
		}
	}
	return raw
}

func (h *LogHandler) Handle(_ context.Context, r slog.Record) error {
	var file string
	var line int
	if r.PC != 0 {
		fs := runtime.CallersFrames([]uintptr{r.PC})
		f, _ := fs.Next()
		file = f.File
		line = f.Line
	}

	timeStr := r.Time.Format("2006/01/02 15:04:05")

	group := h.group
	allAttrs := append([]slog.Attr{}, h.attrs...)

	for _, attr := range h.attrs {
		if attr.Key == "_group" {
			group = attr.Value.String()
		}
	}

	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "_group" {
			group = a.Value.String()
		}
		allAttrs = append(allAttrs, a)
		return true
	})

	levelStr := h.formatLevel(r.Level, group)

	var sb strings.Builder
	sb.WriteString(timeStr)
	sb.WriteByte(' ')
	sb.WriteString(levelStr)
	sb.WriteByte(' ')
	sb.WriteString(r.Message)
	if file != "" {
		sb.WriteByte(' ')
		loc := fmt.Sprintf("(%s:%d)", file, line)
		if h.useColor {
			sb.WriteString(Gray("%s", loc))
		} else {
			sb.WriteString(loc)
		}
	}

	for _, a := range allAttrs {
		if a.Key != "_group" { // 跳过内部使用的 _group 属性
			// review-2026-11-30 P3: pass literal %s format to color helpers to avoid format-string injection.
			valStr := fmt.Sprintf("%v", a.Value)
			sb.WriteByte(' ')
			if h.useColor {
				sb.WriteString(Cyan("%s", a.Key))
				sb.WriteByte('=')
				sb.WriteString(Yellow("%s", valStr))
			} else {
				sb.WriteString(a.Key)
				sb.WriteByte('=')
				sb.WriteString(valStr)
			}
		}
	}

	sb.WriteByte('\n')
	if h.mu != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
	}
	_, err := h.w.Write([]byte(sb.String()))
	return err
}

func (h *LogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	return &clone
}

func (h *LogHandler) WithGroup(name string) slog.Handler {
	clone := *h
	clone.group = name
	return &clone
}

func RecordContext(ctx context.Context, level slog.Level, group, message string, attrs ...slog.Attr) {
	if ctx == nil {
		ctx = context.Background()
	}
	handler := slog.Default().Handler()
	if !handler.Enabled(ctx, level) {
		return
	}

	record := slog.NewRecord(time.Now(), level, message, 0)
	if group != "" {
		record.AddAttrs(slog.String("_group", group))
	}
	record.AddAttrs(attrs...)
	_ = handler.Handle(ctx, record)
}

func Info(group, message string, attrs ...slog.Attr) {
	RecordContext(context.Background(), slog.LevelInfo, group, message, attrs...)
}

func Warn(group, message string, attrs ...slog.Attr) {
	RecordContext(context.Background(), slog.LevelWarn, group, message, attrs...)
}

func Error(group, message string, attrs ...slog.Attr) {
	RecordContext(context.Background(), slog.LevelError, group, message, attrs...)
}

func Infof(group, format string, v ...interface{}) {
	Info(group, fmt.Sprintf(format, v...))
}

func Warnf(group, format string, v ...interface{}) {
	Warn(group, fmt.Sprintf(format, v...))
}

func Errorf(group, format string, v ...interface{}) {
	Error(group, fmt.Sprintf(format, v...))
}

// SetupGlobalLogger 设置全局标准库 log 使用 slog handler。
// 支持 WAIT_LOG_FORMAT=json 启用结构化 JSON 日志（review-2026-12-10）。
func SetupGlobalLogger(level slog.Level) {
	handler := NewConfiguredHandler(os.Stdout, level)
	logger := slog.New(handler)

	// 设置 slog 默认 logger
	slog.SetDefault(logger)

	// 设置标准库 log 使用 slog
	stdlog.SetOutput(os.Stdout)
	stdlog.SetFlags(0) // 清除默认标志
	stdlog.SetPrefix("")

	// 替换标准库 log 的输出为 slog handler
	stdlog.SetOutput(&writerAdapter{handler: handler, level: level})
}

// writerAdapter 将标准库 log 的输出适配到 slog
type writerAdapter struct {
	handler slog.Handler
	level   slog.Level
}

func (w *writerAdapter) Write(p []byte) (n int, err error) {
	if !w.handler.Enabled(context.Background(), w.level) {
		return len(p), nil
	}
	msg := string(p)
	if len(msg) > 0 && msg[len(msg)-1] == '\n' {
		msg = msg[:len(msg)-1]
	}

	var pcs [1]uintptr
	runtime.Callers(4, pcs[:]) // skip [Callers, Write, log.Output, log.Printf/etc]

	r := slog.NewRecord(time.Now(), w.level, msg, pcs[0])
	return len(p), w.handler.Handle(context.Background(), r)
}

// GetWriter 返回一个 io.Writer，可以用于 Gin 等框架
func GetWriter() io.Writer {
	handler := slog.Default().Handler()
	return &writerAdapter{handler: handler, level: slog.LevelInfo}
}
