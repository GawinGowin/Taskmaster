package notify

import (
	"bytes"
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
	l := AvailableSysloglvl[level]
	w, err := syslog.New(syslog.LOG_DAEMON|syslog.LOG_WARNING, "taskmasterd")
	if err != nil {
		return nil, err
	}
	sh := slog.NewTextHandler(newAsyncWriter(w), &slog.HandlerOptions{Level: l,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.String("version", version)
			}
			return a
		},
	})
	multi := slog.NewMultiHandler(h, sh)
	return multi, nil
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
