package httpregistry

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
)

// SlogLog returns a RequestLog named "slog" that writes one record per
// request to logger, with Elastic Common Schema attribute names.
// client.ip is RequestRecord.ClientIP, or r.RemoteAddr when that is not an
// IP address.
func SlogLog(logger *slog.Logger) *RequestLog {
	if logger == nil {
		panic("httpregistry: nil logger")
	}
	return &RequestLog{Name: "slog", Write: func(ctx context.Context, rec RequestRecord) {
		writeSlog(ctx, logger, rec)
	}}
}

func writeSlog(ctx context.Context, logger *slog.Logger, rec RequestRecord) {
	panicked := rec.Panic != nil
	aborted := rec.Panic == http.ErrAbortHandler
	var level slog.Level
	switch {
	case panicked && !aborted, rec.Status >= 500:
		level = slog.LevelError
	case rec.TimedOut:
		level = slog.LevelWarn
	case rec.Status == http.StatusTooManyRequests:
		level = slog.LevelInfo
	case rec.Status >= 400, aborted:
		level = slog.LevelWarn
	default:
		level = slog.LevelInfo
	}
	if !logger.Enabled(ctx, level) {
		return
	}
	r := rec.Request
	path := rec.Path
	clientIP := r.RemoteAddr
	if rec.ClientIP.IsValid() {
		clientIP = rec.ClientIP.String()
	}
	attrs := make([]slog.Attr, 0, 13+len(rec.Attrs))
	attrs = append(attrs,
		slog.String("request_id", rec.ID),
		slog.String("http.request.method", r.Method),
		slog.String("url.path", path),
	)
	if rec.Zone != "" {
		attrs = append(attrs, slog.String("http.zone", rec.Zone))
	}
	if rec.Route != "" {
		attrs = append(attrs, slog.String("http.route", rec.Route))
	}
	attrs = append(attrs,
		slog.String("client.ip", clientIP),
		slog.String("user_agent.original", r.UserAgent()),
		slog.Int("http.response.status_code", rec.Status),
		slog.Int64("http.response.body.bytes", rec.Bytes),
		slog.Int64("event.duration", rec.Duration.Nanoseconds()),
	)
	if rec.Hijacked {
		attrs = append(attrs, slog.Bool("http.hijacked", true))
	}
	if rec.TimedOut {
		attrs = append(attrs, slog.Bool("http.request.timed_out", true))
	} else if r.Context().Err() != nil {
		attrs = append(attrs, slog.Bool("http.request.canceled", true))
	}
	if panicked {
		attrs = append(attrs, slog.String("error.message", fmt.Sprintf("panic: %v", rec.Panic)))
		if rec.Stack != nil {
			attrs = append(attrs, slog.String("error.stack_trace", fmt.Sprintf("panic: %v\n\n%s", rec.Panic, rec.Stack)))
		}
	}
	if rec.RateLimited != "" {
		attrs = append(attrs, slog.String("http.rate_limit", rec.RateLimited))
	}
	if rec.Err != nil {
		attrs = append(attrs, slog.Any("error", rec.Err))
	}
	attrs = append(attrs, rec.Attrs...)
	msg := fmt.Sprintf("%s %s => HTTP %d (%v)", r.Method, path, rec.Status, rec.Duration)
	logger.LogAttrs(ctx, level, msg, attrs...)
}
