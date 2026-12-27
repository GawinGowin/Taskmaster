package notify

import (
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
