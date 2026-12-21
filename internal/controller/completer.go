package controller

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// ProgramName は補完の候補の元。Controller がループの中で作り、Names で公開する。
type ProgramName struct {
	Name     string
	Numprocs int
}

type completer struct {
	names func() []ProgramName
}

func newCompleter(names func() []ProgramName) *completer {
	return &completer{names: names}
}

// Do は readline.AutoCompleter を満たす。返す候補は打った部分の残りで、2 つ目の値は打った部分の長さ。
func (c *completer) Do(line []rune, pos int) ([][]rune, int) {
	before := string(line[:pos])
	fields := strings.Fields(before)
	word := ""
	if len(fields) > 0 && !unicode.IsSpace(line[pos-1]) {
		word = fields[len(fields)-1]
		fields = fields[:len(fields)-1]
	}

	if len(fields) == 0 {
		return candidates(word, commandNames(), func(string) string { return " " })
	}

	cmd, ok := lookupCommand(fields[0])
	if !ok {
		return nil, 0
	}
	if cmd.args == argCommand {
		if len(fields) > 1 {
			return nil, 0
		}
		return candidates(word, commandNames(), func(string) string { return " " })
	}
	if !cmd.takesTargets() {
		return nil, 0
	}
	programs := c.names()

	if name, index, ok := strings.Cut(word, ":"); ok {
		i := slices.IndexFunc(programs, func(p ProgramName) bool { return p.Name == name })
		if i < 0 {
			return nil, 0
		}
		indexes := make([]string, programs[i].Numprocs)
		for n := range indexes {
			indexes[n] = strconv.Itoa(n)
		}
		return candidates(index, indexes, func(string) string { return " " })
	}

	targets := []string{"all"}
	numprocs := map[string]int{}
	for _, p := range programs {
		targets = append(targets, p.Name)
		numprocs[p.Name] = p.Numprocs
	}
	// 2 本以上ある program は、続けて : を打てるように空白を足さない。
	return candidates(word, targets, func(t string) string {
		if numprocs[t] >= 2 {
			return ""
		}
		return " "
	})
}

func commandNames() []string {
	names := make([]string, 0, len(commands))
	for _, cmd := range commands {
		names = append(names, cmd.name)
	}
	slices.Sort(names)
	return names
}

func candidates(word string, all []string, suffix func(string) string) ([][]rune, int) {
	var out [][]rune
	for _, s := range all {
		if rest, ok := strings.CutPrefix(s, word); ok {
			out = append(out, []rune(rest+suffix(s)))
		}
	}
	return out, len([]rune(word))
}
