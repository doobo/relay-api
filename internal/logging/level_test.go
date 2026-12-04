package logging

import (
	"log/slog"
	"testing"
)

func TestLevelForStatus(t *testing.T) {
	tests := []struct {
		status int
		level  slog.Level
	}{
		{status: 200, level: slog.LevelInfo},
		{status: 204, level: slog.LevelInfo},
		{status: 302, level: slog.LevelInfo},
		{status: 400, level: slog.LevelWarn},
		{status: 404, level: slog.LevelWarn},
		{status: 499, level: slog.LevelWarn},
		{status: 500, level: slog.LevelError},
		{status: 502, level: slog.LevelError},
		{status: 504, level: slog.LevelError},
	}
	for _, test := range tests {
		if got := LevelForStatus(test.status); got != test.level {
			t.Fatalf("LevelForStatus(%d) = %v, want %v", test.status, got, test.level)
		}
	}
}
