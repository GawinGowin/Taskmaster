package notify

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestWithSyslog_Disabled(t *testing.T) {
	h := slog.NewTextHandler(io.Discard, nil)
	got, err := WithSyslog(h, "", "test")
	if err != nil || got != slog.Handler(h) {
		t.Errorf("WithSyslog(h, \"\") = %v, %v; want h, nil", got, err)
	}
}

func TestWithSyslog_UnknownLevel(t *testing.T) {
	h := slog.NewTextHandler(io.Discard, nil)
	if _, err := WithSyslog(h, "eror", "test"); err == nil {
		t.Error(`WithSyslog(h, "eror") returned no error`)
	}
}

func TestWithWriter(t *testing.T) {
	var file, sent bytes.Buffer
	logger := slog.New(withWriter(slog.NewTextHandler(&file, nil), &sent, slog.LevelWarn, "v1"))
	logger.Info("startup")
	logger.Warn("kill", "id", "a:0")

	if got, want := sent.String(), "version=v1 level=WARN msg=kill id=a:0\n"; got != want {
		t.Errorf("sent = %q, want %q", got, want)
	}
	lines := strings.Split(strings.TrimSpace(file.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "time=") || !strings.HasPrefix(lines[1], "time=") {
		t.Errorf("file = %q, want 2 lines starting with time=", lines)
	}
}

func TestAsyncWriter_DoesNotBlock(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	w := newAsyncWriter(writerFunc(func(p []byte) (int, error) {
		<-stuck
		return len(p), nil
	}))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range cap(w) * 2 {
			if n, err := w.Write([]byte("line")); n != 4 || err != nil {
				t.Errorf("Write = %d, %v; want 4, nil", n, err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Write blocked while the destination was stuck")
	}
}

func TestAsyncWriter_KeepsLines(t *testing.T) {
	const lines = 20
	got := make(chan string, lines)
	logger := slog.New(slog.NewTextHandler(newAsyncWriter(writerFunc(func(p []byte) (int, error) {
		got <- string(p)
		return len(p), nil
	})), nil))

	for i := range lines {
		logger.Info(fmt.Sprintf("line%02d", i))
	}
	for i := range lines {
		select {
		case line := <-got:
			if want := fmt.Sprintf("msg=line%02d\n", i); !strings.HasSuffix(line, want) {
				t.Errorf("line %d = %q, want suffix %q", i, line, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("line %d did not arrive", i)
		}
	}
}
