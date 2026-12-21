package controller

import (
	"strconv"
	"strings"

	"github.com/chzyer/readline"

	"taskmaster/internal/process"
)

func (s *Shell) follow(targets []string) error {
	// follow が、追従している間だけ readline の設定を差し替え、追従を抜けたら元に戻す
	old := s.rl.Config
	cfg := *old
	cfg.Prompt = followPrompt(targets)
	cfg.FuncFilterInputRune = followKey
	s.rl.SetConfig(&cfg)
	defer s.rl.SetConfig(old)

	unregister := s.view.Register(matchTargets(targets), s.rl.Stdout())
	defer unregister()

	_, err := s.rl.Readline()
	return err
}

func followPrompt(targets []string) string {
	what := "all"
	if len(targets) > 0 {
		what = strings.Join(targets, " ")
	}
	return "-- logs: " + what + " (q: back) --"
}

// 追従している間に readline の FuncFilterInputRune に渡す関数。
// 追従をやめるキー（q、Ctrl-C）は Enter に置き換えて Readline() を戻らせ、ほかのキーは捨てる。
// Esc は readline の端末の層がエスケープシーケンスの始まりとして取り込み、このフィルタまで届かない。
func followKey(r rune) (rune, bool) {
	switch r {
	case 'q', readline.CharInterrupt:
		return readline.CharEnter, true
	case 0:
		// stdin が閉じて端末を読む goroutine が終わると、readline は 0 を渡し続ける。
		// io.EOF の扱いにさせる。
		return r, true
	}
	return r, false
}

func matchTargets(targets []string) func(process.Source) bool {
	all := len(targets) == 0
	for _, t := range targets {
		if t == "all" {
			all = true
		}
	}
	if all {
		return func(process.Source) bool { return true }
	}
	return func(src process.Source) bool {
		for _, t := range targets {
			name, index, hasIndex := strings.Cut(t, ":")
			if name != src.Name {
				continue
			}
			if !hasIndex {
				return true
			}
			// "web:01" も web:1 として扱う
			if i, err := strconv.Atoi(index); err == nil && i == src.Index {
				return true
			}
		}
		return false
	}
}

func hasErrorLine(reply []string) bool {
	for _, l := range reply {
		if strings.Contains(l, ": ERROR (") {
			return true
		}
	}
	return false
}
