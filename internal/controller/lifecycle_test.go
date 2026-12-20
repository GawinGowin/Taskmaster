package controller

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"taskmaster/internal/process"
)

// TestExited_BeforeStartTimeElapsed は、starttime を満たしてから終わったプロセスの evExited が
// evStartTimeElapsed より先にループに届いても、RUNNING を経て EXITED になることを見る。
// starttime: 0 ですぐ終わるプロセスでは、この順で届くことがある。起動失敗として扱うと、startretries: 0 なので FATAL になる。
// 届く順は選べないので、starttime: 30 で起動し、タイマーより先に、起動から 30 秒後に終わったことにした evExited を送る。
// 終了の状態には、テストで実行した true のものを使う。
func TestExited_BeforeStartTimeElapsed(t *testing.T) {
	l := newReloadLoop(t, yamlConfig(yamlProgram("app", sleep30, "starttime: 30", stopFast,
		"startretries: 0", "autorestart: never")))
	awaitState(t, l.c, "app:0", process.Starting)
	pid := pidOf(t, l.c, "app:0")

	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	send(t, l.c, evExited{id: "app:0", gen: 1, ps: cmd.ProcessState, when: time.Now().Add(30 * time.Second)})
	awaitState(t, l.c, "app:0", process.Exited)

	// 本物の sleep はまだ動いているので止める。その evExited は EXITED のときに届くので遷移は起きず、終了時刻だけが上書きされる。
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	lines := l.finish(t)

	running := mustIndexAfter(t, lines, -1, "msg=transition id=app:0 from=STARTING to=RUNNING")
	if !hasAttr(lines[running], "starttime=30") {
		t.Errorf("RUNNING に進む行が starttime=30 でない: %s", lines[running])
	}
	exited := mustIndexAfter(t, lines, running, "msg=transition id=app:0 from=RUNNING to=EXITED")
	if !hasAttr(lines[exited], "expected=true") {
		t.Errorf("EXITED の行が expected=true でない: %s", lines[exited])
	}
	if i := indexAfter(lines, -1, "to=BACKOFF"); i >= 0 {
		t.Errorf("BACKOFF に入った: %s\n%s", lines[i], strings.Join(lines, "\n"))
	}
}
