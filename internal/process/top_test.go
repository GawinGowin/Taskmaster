package process

import (
	"syscall"
	"testing"
	"time"
)

func TestTop(t *testing.T) {
	// 計算で CPU 時間を使ってから sleep に変わるので、ブレークポイントで止めていても TIME と RSS が動かない。
	script := `(i=0; while [ $i -lt 50000 ]; do i=$((i+1)); done; exec sleep 600) & sleep 600 & wait`
	busy := New(shell(script), "busy", 0, nil, nil, nil)
	wait, err := busy.Start()
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-busy.Pid(), syscall.SIGKILL)
		_, _ = wait()
	})
	busy.SetState(Running)
	manual := New(minimal(), "manual", 0, nil, nil, nil)

	time.Sleep(time.Second) // 計算が終わるのを待つ

	for _, l := range Top([]*Process{busy, manual}) {
		t.Log(l)
	}
}
