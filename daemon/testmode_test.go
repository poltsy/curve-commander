package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestKeyDecoder(t *testing.T) {
	tests := []struct {
		name  string
		chunk [][]byte // fed as separate Read() calls, may split escape sequences
		want  []rune
	}{
		{
			name:  "plain characters pass through",
			chunk: [][]byte{[]byte("42-+")},
			want:  []rune{'4', '2', '-', '+'},
		},
		{
			name:  "up arrow split across reads",
			chunk: [][]byte{[]byte{0x1b}, []byte{'['}, []byte{'A'}},
			want:  []rune{keyArrowUp},
		},
		{
			name:  "down arrow in one read",
			chunk: [][]byte{[]byte("\x1b[B")},
			want:  []rune{keyArrowDown},
		},
		{
			name:  "other CSI sequences are dropped entirely, lone ESC keeps next byte",
			chunk: [][]byte{[]byte("\x1b[C\x1bq")},
			want:  []rune{'q'},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dec keyDecoder
			var got []rune
			for _, c := range tt.chunk {
				dec.feed(c, func(r rune) { got = append(got, r) })
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("feed %q = %q, want %q", tt.chunk, got, tt.want)
			}
		})
	}
}

func TestRenderScrollKeepsSelectedVisible(t *testing.T) {
	rows := make([]testRow, 50)
	for i := range rows {
		rows[i] = testRow{group: "g:", ch: fmt.Sprintf("pwm%d", i), read: func() int { return 0 }}
	}
	s := newTestModeState(rows)
	s.height = 10 // chrome (title, help, blank, blank, footer) leaves 5 body lines

	for _, sel := range []int{0, 3, 12, 45, 49} {
		s.selected = sel
		r, w, _ := os.Pipe()
		old := os.Stdout
		os.Stdout = w
		s.render()
		os.Stdout = old
		w.Close()
		out, _ := io.ReadAll(r)
		got := string(out)
		// Total lines written must fit the terminal: no scrolling off screen.
		if n := strings.Count(got, "\r\n"); n > s.height {
			t.Errorf("selected %d: render wrote %d lines, height %d", sel, n, s.height)
		}
		// And the selected row's marker must be among them.
		if !strings.Contains(got, ">   pwm") {
			t.Errorf("selected %d: no selected marker in render output", sel)
		}
	}
}

func TestDeviceHeaderSelectionActsOnWholeGroup(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	for _, dev := range []struct{ dir, name string }{{"hwmon0", "dev_a"}, {"hwmon1", "dev_b"}} {
		sub := filepath.Join(dir, dev.dir)
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"name", "pwm1", "pwm2", "pwm1_enable", "pwm2_enable"} {
			content := "0\n"
			if f == "name" {
				content = dev.name + "\n"
			}
			if err := os.WriteFile(filepath.Join(sub, f), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows := withDeviceHeaders(buildHwmonTestRows())
	if len(rows) != 6 {
		t.Fatalf("rows = %d, want 6 (2 headers + 4 channels)", len(rows))
	}
	if !rows[0].isHeader || rows[0].group != "dev_a:" || rows[3].group != "dev_b:" {
		t.Fatalf("header interleaving wrong: %+v", rows)
	}

	s := newTestModeState(rows)
	// Selecting the first device header and committing sets both its channels.
	s.selected = 0
	s.typeDigit('5')
	s.typeDigit('0')
	s.commitSpeed()
	for _, c := range []int{1, 2} {
		got, _ := os.ReadFile(filepath.Join(dir, "hwmon0", fmt.Sprintf("pwm%d", c)))
		if string(got) != "128\n" {
			t.Errorf("dev_a pwm%d = %q after header commit, want 128 (50%%)", c, got)
		}
	}
	if !s.touched[1] || !s.touched[2] || s.touched[4] || s.touched[5] {
		t.Errorf("touched = %v, want only dev_a's channels", s.touched)
	}
	// Stepping the header steps each channel off its own current speed.
	s.stepSpeed(+1)
	got, _ := os.ReadFile(filepath.Join(dir, "hwmon0", "pwm1"))
	if string(got) != "130\n" {
		t.Errorf("dev_a pwm1 = %q after header step, want 130 (51%%)", got)
	}
	// 'a' on the header returns the whole group to automatic control.
	s.releaseSelected()
	if s.touched[1] || s.touched[2] {
		t.Errorf("after header release: touched = %v, want dev_a released", s.touched)
	}
	enable, _ := os.ReadFile(filepath.Join(dir, "hwmon0", "pwm1_enable"))
	if string(enable) != "0\n" {
		t.Errorf("pwm1_enable after release = %q, want restored 0", enable)
	}

	// A channel selection still only acts on its own channel.
	s.selected = 1
	s.typeDigit('8')
	s.typeDigit('0')
	s.commitSpeed()
	got, _ = os.ReadFile(filepath.Join(dir, "hwmon0", "pwm1"))
	if string(got) != "204\n" {
		t.Errorf("pwm1 = %q after channel commit, want 204 (80%%)", got)
	}
	got, _ = os.ReadFile(filepath.Join(dir, "hwmon0", "pwm2"))
	if string(got) == "204\n" {
		t.Errorf("pwm2 = %q: channel commit leaked to the sibling channel", got)
	}
}

func TestHwmonTestRows_FakeTree(t *testing.T) {
	dir := useFakeHwmonRoot(t)
	sub := filepath.Join(dir, "hwmon0")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(sub, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("name", "it8686_80060607\n")
	write("pwm1", "51\n") // firmware mode, 20%
	write("pwm2", "102\n")
	write("pwm1_enable", "0\n") // startup value: automatic
	write("pwm2_enable", "1")   // already manual at startup
	write("fan1_input", "1200\n")

	rows := buildHwmonTestRows()
	if len(rows) != 2 {
		t.Fatalf("buildHwmonTestRows = %d rows, want 2 (one per pwmN)", len(rows))
	}
	if rows[0].group != "it8686_80060607:" || rows[1].group != "it8686_80060607:" {
		t.Errorf("groups = %q, %q", rows[0].group, rows[1].group)
	}
	if rows[0].ch != "pwm1" || rows[1].ch != "pwm2" {
		t.Errorf("chans = %q, %q", rows[0].ch, rows[1].ch)
	}
	if v := rows[0].read(); v != 20 {
		t.Errorf("read = %d, want 20 (51/255)", v)
	}
	// Tach pairing is by channel number: pwm1 shows fan1_input, and pwm2
	// (no fan2_input in the fake tree) shows nothing.
	if got := rows[0].tach(); got != "1200" {
		t.Errorf("pwm1 tach = %q, want the fan1_input readout", got)
	}
	if got := rows[1].tach(); got != "" {
		t.Errorf("pwm2 tach = %q, want empty (no fan2_input)", got)
	}

	// Setting a speed flips enable to manual and scales pct to 0-255.
	if err := rows[0].set(50); err != nil {
		t.Fatalf("set: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(sub, "pwm1")); string(got) != "128\n" {
		t.Errorf("pwm1 = %q, want 128 (50%% of 255, rounded)", got)
	}
	if got, _ := os.ReadFile(filepath.Join(sub, "pwm1_enable")); string(got) != "1\n" {
		t.Errorf("pwm1_enable = %q, want manual (1)", got)
	}
	// Releasing restores the startup enable value (0), but a channel that
	// was already manual at startup has nothing to restore.
	if err := rows[0].release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(sub, "pwm1_enable")); string(got) != "0\n" {
		t.Errorf("pwm1_enable after release = %q, want restored 0", got)
	}
	if err := rows[1].release(); err != nil {
		t.Fatalf("release already-manual channel: %v", err)
	}

	// The interactive state drives a row end to end: type digits, commit,
	// step, then release everything back to automatic.
	s := newTestModeState(rows)
	s.typeDigit('5')
	s.typeDigit('0')
	s.commitSpeed()
	if !s.touched[0] || s.commanded[0] != 50 {
		t.Errorf("after committing 50: touched=%v commanded=%d", s.touched[0], s.commanded[0])
	}
	s.move(+1)
	s.stepSpeed(+5)
	// pwm2 reads 102/255 = 40%, so the step is relative to that, not 0.
	if s.commanded[1] != 45 {
		t.Errorf("step from current = %d, want 45", s.commanded[1])
	}
	s.releaseTouched()
	if s.touched[0] || s.touched[1] {
		t.Errorf("releaseTouched left rows manual: %v %v", s.touched[0], s.touched[1])
	}
}
