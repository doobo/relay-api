package logging

import "log/slog"

// LevelForStatus maps an HTTP status to the severity of its log line. The
// access log uses it so failures are visible at the default warn level without
// enabling the per-request info flood: 4xx is a caller warning, 5xx (and the
// tunnel's synthetic 499/504) is a server-side error.
func LevelForStatus(status int) slog.Level {
	switch {
	case status >= 500:
		return slog.LevelError
	case status >= 400:
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}
