package logger

import (
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	loggerInstance *slog.Logger
	once           sync.Once
)

// GetLogger returns a singleton slog.Logger that logs to the console
func GetLogger() *slog.Logger {
	once.Do(func() {
		loggerInstance = newLogger(output())

		loggerInstance.Info("Text structured logger initialized")
	})

	return loggerInstance
}

func newLogger(out io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.TimeKey:
				a.Value = slog.StringValue(time.Now().Format("2006/01/02 15:04:05"))
				return a
			case slog.LevelKey:
				return slog.Attr{}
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
