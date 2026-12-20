package process

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// 登録ごとの channel の容量（行の数）。
const viewQueue = 1024

type View struct {
	mu  sync.Mutex
	ids int
	reg map[int]*registration
}

type Source struct {
	Name   string
	Index  int
	Pid    int
	Stderr bool
}

type entry struct {
	src  Source
	line []byte
}

type registration struct {
	filter  func(Source) bool // 出力するログのフィルター条件
	e       chan entry
	w       io.Writer
	dropped atomic.Int64 // e が埋まっていて捨てた行の数
	stopped atomic.Bool
}

func NewView() *View {
	reg := make(map[int]*registration)
	return &View{
		reg: reg,
	}
}

func (v *View) Write(src Source, line []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()

	var cp []byte
	for _, r := range v.reg {
		if !r.filter(src) {
			continue
		}

		if cp == nil {
			cp = bytes.Clone(line)
		}
		select {
		case r.e <- entry{src: src, line: cp}:
		default:
			r.dropped.Add(1)
		}
	}
}

// 登録解除の関数を返す。
func (v *View) Register(filter func(Source) bool, w io.Writer) func() {
	v.mu.Lock()
	defer v.mu.Unlock()
	id := v.ids
	v.ids++

	r := registration{
		filter: filter,
		e:      make(chan entry, viewQueue),
		w:      w,
	}
	v.reg[id] = &r

	closeFn := func() {
		v.mu.Lock()
		defer v.mu.Unlock()

		if v.reg[id] != nil {
			v.reg[id].stopped.Store(true)
			close(v.reg[id].e)
		}
		delete(v.reg, id)
	}

	go r.run()

	return closeFn
}

func (r *registration) run() {
	var buf []byte
	width := 0
	for log := range r.e {
		buf = buf[:0]
		if n := r.dropped.Swap(0); n > 0 {
			buf = fmt.Appendf(buf, "[... %d lines dropped]\n", n)
		}
		var out []byte
		out, width = formatLine(log.src, log.line, width)
		buf = append(buf, out...)

		for range len(r.e) {
			log := <-r.e
			out, width = formatLine(log.src, log.line, width)
			buf = append(buf, out...)
		}
		// 閉じた channel にも行が残るので、外したあとは読み捨てる
		if r.stopped.Load() {
			continue
		}
		_, _ = r.w.Write(buf)
	}
}

func formatLine(src Source, line []byte, width int) ([]byte, int) {
	prefix := fmt.Sprintf("%s:%d/%d", src.Name, src.Index, src.Pid)
	width = max(width, len(prefix))
	sep := " | "
	if src.Stderr {
		sep = " ! "
	}
	out := make([]byte, 0, width+len(sep)+len(line)+len(" ↵\n"))
	out = append(out, prefix...)
	out = append(out, bytes.Repeat([]byte(" "), width-len(prefix))...)
	out = append(out, sep...)
	out = append(out, line...)
	if !bytes.HasSuffix(line, []byte("\n")) {
		out = append(out, " ↵\n"...)
	}
	return out, width
}
