package logger

import (
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
)

var (
	loggerInstance *slog.Logger
	once           sync.Once
)

// GetLogger returns a singleton slog.Logger that logs to the console
func GetLogger() *slog.Logger {
	once.Do(func() {
		loggerInstance = New(output())

		loggerInstance.Info("Text structured logger initialized")
	})

	return loggerInstance
}

// New is the app's logger writing to out.
func New(out io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			// The text handler writes a time as RFC3339, in its own zone.
			if a.Value.Kind() == slog.KindTime {
				return slog.Time(a.Key, a.Value.Time().UTC())
			}
			return cleanAttr(a)
		},
	}))
}

// output is stdout, except for a subcommand (`main reconcile --json`),
// whose stdout is its result: decided here because packages log while
// initializing, before main runs.
func output() io.Writer {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		return os.Stderr
	}
	return os.Stdout
}
