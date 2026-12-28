package process

import (
	"bufio"
	"errors"
	"os"
	"sync"
	"time"
)

type Sink struct {
	mu      sync.Mutex
	f       *os.File
	bw      *bufio.Writer
	timer   *time.Timer
	pending bool
}

func NewSink(f *os.File) (*Sink, error) {
	if f == nil {
		return nil, errors.New("file must not be nil")
	}
	return &Sink{f: f, bw: bufio.NewWriterSize(f, 64*1024)}, nil
}

// Write は pump から呼ばれる。複数の pump が同じ Sink を叩くので mutex で守る。
// ここで守るのは Sink だけで、proc の状態には一切触らない。
func (s *Sink) Write(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return
	}

	_, _ = s.bw.Write(p)

	// 行ごとに write(2) すると遅いので、64 KiB までためて書き出す。
	// まだ書き出していない最初の書き込みから 200ms で flush する。
	// 書き込みのたびに Reset すると、200ms より短い間隔で書き続ける子の出力が
	// 64 KiB たまるまでファイルに出ないので、pending の間は Reset しない。
	if s.timer == nil {
		s.timer = time.AfterFunc(200*time.Millisecond, s.flush)
		s.pending = true
	}
	if !s.pending {
		s.timer.Reset(200 * time.Millisecond)
		s.pending = true
	}
}

func (s *Sink) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return
	}

	_ = s.bw.Flush()
	s.pending = false
}

func (s *Sink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return os.ErrClosed
	}

	if s.timer != nil {
		s.timer.Stop()
	}
	_ = s.bw.Flush()
	err := s.f.Close()
	s.f = nil
	return err
}

func (s *Sink) EnsureOpen() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return os.ErrClosed
	}
	info1, err := os.Stat(s.f.Name())
	// -u でユーザーを変えたあとは、書けているファイルのディレクトリをたどれないことがある。
	if errors.Is(err, os.ErrPermission) {
		return nil
	}
	info2, err := s.f.Stat()
	if err != nil {
		return err
	}
	if os.SameFile(info1, info2) {
		return nil
	}
	f, err := os.OpenFile(s.f.Name(), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	s.bw.Flush()
	s.f.Close()
	s.f = f
	s.bw.Reset(f)
	return nil
}
