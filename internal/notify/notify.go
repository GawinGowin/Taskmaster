package notify

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"log/syslog"
)

var AvailableSysloglvl = map[string]slog.Level{
	"error": slog.LevelError,
	"warn":  slog.LevelWarn,
	"info":  slog.LevelInfo,
}

type asyncWriter chan []byte

func WithSyslog(h slog.Handler, level string, version string) (slog.Handler, error) {
	if level == "" {
		return h, nil
	}
	l, ok := AvailableSysloglvl[level]
	if !ok {
		return nil, fmt.Errorf("unknown syslog level %q", level)
	}
	w, err := syslog.New(syslog.LOG_DAEMON|syslog.LOG_WARNING, "taskmasterd")
	if err != nil {
		return nil, err
	}
	return withWriter(h, newAsyncWriter(w), l, version), nil
}

func withWriter(h slog.Handler, w io.Writer, level slog.Level, version string) slog.Handler {
	sh := slog.NewTextHandler(w, &slog.HandlerOptions{Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.String("version", version)
			}
			return a
		},
	})
	return slog.NewMultiHandler(h, sh)
}

func newAsyncWriter(w io.Writer) asyncWriter {
	ch := make(asyncWriter, 64)
	go func() {
		for p := range ch {
			w.Write(p)
		}
	}()
	return ch
}

func (ch asyncWriter) Write(p []byte) (int, error) {
	select {
	case ch <- bytes.Clone(p):
	default:
	}
	return len(p), nil
}
