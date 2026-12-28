package controller

import (
	"slices"
	"testing"
)

// TestCompleter は、カーソルより前の部分に応じて、打った部分の残りと打った部分の長さを返すことを見る。
func TestCompleter(t *testing.T) {
	names := []ProgramName{{"db", 1}, {"front", 1}, {"nginx", 12}}
	c := newCompleter(func() []ProgramName { return names })

	tests := []struct {
		line   string
		want   []string
		length int
	}{
		{"", []string{"describe ", "help ", "logs ", "quit ", "reload ", "restart ", "start ", "status ", "stop ", "top "}, 0},
		{"st", []string{"art ", "atus ", "op "}, 2},
		{"start ", []string{"all ", "db ", "front ", "nginx"}, 0},
		{"start ng", []string{"inx"}, 2},
		{"start db", []string{" "}, 2},
		{"start nginx:", []string{"0 ", "1 ", "2 ", "3 ", "4 ", "5 ", "6 ", "7 ", "8 ", "9 ", "10 ", "11 "}, 0},
		{"start nginx:1", []string{" ", "0 ", "1 "}, 1},
		{"start nginx:11", []string{" "}, 2},
		{"start nginx:2", []string{" "}, 1},
		{"start db:", []string{"0 "}, 0},
		{"stop db nginx:0 f", []string{"ront "}, 1},
		{"  status  a", []string{"ll "}, 1},
		{"logs ", []string{"all ", "db ", "front ", "nginx"}, 0},
		{"reload ", nil, 0},
		{"quit ", nil, 0},
		{"help ", []string{"describe ", "help ", "logs ", "quit ", "reload ", "restart ", "start ", "status ", "stop ", "top "}, 0},
		{"help st", []string{"art ", "atus ", "op "}, 2},
		{"help sto", []string{"p "}, 3},
		{"help x", nil, 1},
		{"help stop ", nil, 0},
		{"help stop st", nil, 0},
		{"foo ", nil, 0},
		{"start x", nil, 1},
		{"start nosuch:", nil, 0},
		{"start all:", nil, 0},
		{"start nginx:x", nil, 1},
	}
	for _, tt := range tests {
		got, length := c.Do([]rune(tt.line), len([]rune(tt.line)))
		var strs []string
		for _, r := range got {
			strs = append(strs, string(r))
		}
		if !slices.Equal(strs, tt.want) || length != tt.length {
			t.Errorf("Do(%q) = %q, %d, want %q, %d", tt.line, strs, length, tt.want, tt.length)
		}
	}
}

// TestCompleter_BeforeCursor は、カーソルより後ろの部分を候補に使わないことを見る。
func TestCompleter_BeforeCursor(t *testing.T) {
	c := newCompleter(func() []ProgramName { return []ProgramName{{"nginx", 12}} })
	line := []rune("start ng db")
	got, length := c.Do(line, len("start ng"))
	if len(got) != 1 || string(got[0]) != "inx" || length != 2 {
		t.Errorf("Do(%q, 8) = %q, %d, want [\"inx\"], 2", string(line), got, length)
	}
}

// TestCompleter_ReadsNamesEachTime は、Tab のたびに一覧を読み直し、reload で変わった numprocs を index の候補に使うことを見る。
func TestCompleter_ReadsNamesEachTime(t *testing.T) {
	names := []ProgramName{{"w", 2}}
	c := newCompleter(func() []ProgramName { return names })
	if got, _ := c.Do([]rune("start w:"), len("start w:")); len(got) != 2 {
		t.Fatalf("numprocs 2 で候補が %d 個, want 2", len(got))
	}
	names = []ProgramName{{"w", 3}}
	if got, _ := c.Do([]rune("start w:"), len("start w:")); len(got) != 3 {
		t.Errorf("numprocs を 3 に変えたあと候補が %d 個, want 3", len(got))
	}
}
