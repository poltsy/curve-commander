package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"golang.org/x/term"
)

// --test-mode is an interactive TUI for auditioning fan sound
// Sentinel runes for keys that are not plain characters.
const (
	keyArrowUp   = rune(0xE000)
	keyArrowDown = rune(0xE001)
)

// keyDecoder turns raw terminal bytes into key events: printable bytes pass
// through as runes, ESC [ A / ESC [ B become the arrow sentinels, and any
// other escape sequence is consumed and dropped.
type keyDecoder struct {
	esc     bool
	bracket bool
}

func (d *keyDecoder) feed(b []byte, emit func(rune)) {
	for _, c := range b {
		if d.esc {
			d.esc = false
			if c == '[' {
				d.bracket = true
				continue
			}
			// ESC followed by anything else: drop the ESC, keep the byte.
		}
		if d.bracket {
			d.bracket = false
			switch c {
			case 'A':
				emit(keyArrowUp)
			case 'B':
				emit(keyArrowDown)
			}
			continue
		}
		if c == 0x1b {
			d.esc = true
			continue
		}
		emit(rune(c))
	}
}

// testRow is one controllable fan channel in the TUI: the device header it
// belongs under, the channel's own name (pwmN / fanN), the current speed
// (%, -1 = unknown), an optional tachometer readout, and the manual
// set / release-to-auto actions. isHeader marks the selectable pseudo-row
// for a device header: acting on it acts on every channel of the group.
type testRow struct {
	group    string
	ch       string
	isHeader bool
	read     func() int
	tach     func() string
	set      func(pct int) error
	release  func() error
}

// buildTestRows returns the TUI's selectable rows: one selectable device
// header per group plus one row per controllable fan channel
func buildTestRows(hwmonClass string, gpuDeviceCount int) []testRow {
	var rows []testRow
	rows = append(rows, buildHwmonTestRows(hwmonClass)...)
	if gpuDeviceCount > 0 {
		rows = append(rows, buildGPUTestRows(gpuDeviceCount)...)
	}
	return withDeviceHeaders(rows)
}

// withDeviceHeaders interleaves one selectable pseudo-row per device group,
// before that group's channels. Selecting a header and committing a speed
// sets every channel under it at once.
func withDeviceHeaders(rows []testRow) []testRow {
	out := make([]testRow, 0, len(rows))
	group := ""
	for _, r := range rows {
		if r.group != group {
			group = r.group
			out = append(out, testRow{group: group, isHeader: true})
		}
		out = append(out, r)
	}
	return out
}

// buildHwmonTestRows returns one row per pwmN channel of every named pwm-
// controlled hwmon device under classPath. channelCount is not part of
// pwmFanDevice; the row count comes from the channels themselves.
func buildHwmonTestRows(classPath string) []testRow {
	var rows []testRow
	for _, dev := range findHwmonPWMDevices(classPath) {
		dir := filepath.Join(classPath, dev.Dir)
		name := dev.Name
		// A FanConfig has the sysfs write path (enable flip, 0-255
		// scaling, startup-enable memo) so the TUI reuses the daemon's
		// own write logic instead of duplicating it.
		fc := FanConfig{
			Hwmon:         &name,
			Channels:      dev.Channels,
			channelCount:  len(dev.Channels),
			sysfsDir:      dir,
			pwmEnableMemo: make([]int, len(dev.Channels)),
			pwmManualSet:  make([]bool, len(dev.Channels)),
		}
		for c := range fc.pwmEnableMemo {
			fc.pwmEnableMemo[c] = -1
			if v, err := readIntFile(filepath.Join(dir, fmt.Sprintf("pwm%d_enable", fc.pwmFileN(c)))); err == nil {
				fc.pwmEnableMemo[c] = v
			}
		}
		for dim, c := range dev.Channels {
			dim := dim
			pwmPath := filepath.Join(dir, fmt.Sprintf("pwm%d", c))
			fanPath := filepath.Join(dir, fmt.Sprintf("fan%d_input", c))
			rows = append(rows, testRow{
				group: dev.Name + ":",
				ch:    fmt.Sprintf("pwm%d", c),
				read: func() int {
					v, err := readIntFile(pwmPath)
					if err != nil {
						return -1
					}
					// Round, don't truncate, so the display matches what was
					// set (writeSysfsChannel rounds the other way too).
					return (v*100 + 127) / 255
				},
				// shortcut: tach pairing is by channel number, sysfs doesn't
				// state the pwmN↔fanN mapping; on boards where they differ
				// this shows the wrong fan's rpm until we read it off sysfs properly.
				tach: func() string {
					if v, err := readIntFile(fanPath); err == nil {
						return strconv.Itoa(v)
					}
					return ""
				},
				set:     func(pct int) error { return fc.writeSysfsChannel(dim, pct) },
				release: func() error { return fc.releaseSysfsChannel(dim) },
			})
		}
	}
	return rows
}

// buildGPUTestRows returns one row per controllable fan of the first
// gpuDeviceCount NVML devices. NVML fan speed is a percentage, not RPM, on
// GeForce-class cards, so there is no tachometer readout here.
func buildGPUTestRows(gpuDeviceCount int) []testRow {
	var rows []testRow
	for i := 0; i < gpuDeviceCount; i++ {
		device, ret := nvml.DeviceGetHandleByIndex(i)
		if ret != nvml.SUCCESS {
			continue
		}
		name, ret := nvml.DeviceGetName(device)
		if ret != nvml.SUCCESS {
			name = nvml.ErrorString(ret)
		}
		fanCount, ret := nvml.DeviceGetNumFans(device)
		if ret != nvml.SUCCESS {
			continue
		}
		group := fmt.Sprintf("GPU %d (%s):", i, name)
		for f := 0; f < fanCount; f++ {
			f := f
			rows = append(rows, testRow{
				group: group,
				ch:    fmt.Sprintf("fan%d", f),
				read: func() int {
					if v, ret := nvml.DeviceGetFanSpeed_v2(device, f); ret == nvml.SUCCESS {
						return int(v)
					}
					return -1
				},
				// NVML fan speed is a percentage, not RPM: no tach column.
				set: func(pct int) error {
					if setFanSpeed(device, i, f, pct) {
						return nil
					}
					return fmt.Errorf("driver rejected manual control")
				},
				release: func() error {
					if ret := nvml.DeviceSetFanControlPolicy(device, f, nvml.FAN_POLICY_TEMPERATURE_CONTINOUS_SW); ret != nvml.SUCCESS && ret != nvml.ERROR_NOT_SUPPORTED {
						return fmt.Errorf("%s", nvml.ErrorString(ret))
					}
					return nil
				},
			})
		}
	}
	return rows
}

// testModeState is the interactive session: which row is selected, the
// pending typed speed, the last commanded speed per row (-1 = unknown) and
// which rows are under manual control (released on quit).
type testModeState struct {
	rows      []testRow
	width     int // terminal width in columns for line truncation, 0 = no limit
	height    int // terminal height in lines for the scroll window, 0 = draw all
	selected  int
	top       int // first body line of the scroll window
	pending   string
	commanded []int
	touched   []bool
	status    string
}

func newTestModeState(rows []testRow) *testModeState {
	s := &testModeState{
		rows:      rows,
		commanded: make([]int, len(rows)),
		touched:   make([]bool, len(rows)),
	}
	for i := range s.commanded {
		s.commanded[i] = -1
	}
	return s
}

// move shifts the selection, clamped to the row list.
func (s *testModeState) move(delta int) {
	s.selected = max(0, min(len(s.rows)-1, s.selected+delta))
}

// typeDigit appends a typed digit to the pending speed (max 3 digits).
func (s *testModeState) typeDigit(r rune) {
	if len(s.pending) < 3 {
		s.pending += string(r)
	}
}

// backspace removes the last pending digit.
func (s *testModeState) backspace() {
	if len(s.pending) > 0 {
		s.pending = s.pending[:len(s.pending)-1]
	}
}

// forEachInGroup calls fn for the selected row, or for every channel row of
// the selected device header's group.
func (s *testModeState) forEachInGroup(fn func(i int)) {
	if !s.rows[s.selected].isHeader {
		fn(s.selected)
		return
	}
	g := s.rows[s.selected].group
	for i := range s.rows {
		if !s.rows[i].isHeader && s.rows[i].group == g {
			fn(i)
		}
	}
}

// commitSpeed applies the pending typed speed to the selection's scope.
func (s *testModeState) commitSpeed() {
	if s.pending == "" {
		return
	}
	pct := 0
	fmt.Sscanf(s.pending, "%d", &pct)
	s.pending = ""
	s.apply(max(0, min(100, pct)))
}

// stepSpeed steps each row in the selection's scope by delta (clamped). A
// device header steps every channel relative to that channel's own speed.
func (s *testModeState) stepSpeed(delta int) {
	s.pending = ""
	s.status = ""
	s.forEachInGroup(func(i int) {
		base := s.commanded[i]
		if base < 0 {
			if v := s.rows[i].read(); v >= 0 {
				base = v
			} else {
				base = 0
			}
		}
		s.setRow(i, max(0, min(100, base+delta)))
	})
}

// apply commands every row in the selection's scope to pct.
func (s *testModeState) apply(pct int) {
	s.status = ""
	s.forEachInGroup(func(i int) { s.setRow(i, pct) })
}

// setRow commands one row to pct and records that it is touched; an error
// leaves that row untouched and lands in the status line.
func (s *testModeState) setRow(i, pct int) {
	if err := s.rows[i].set(pct); err != nil {
		s.status = fmt.Sprintf("row %d: %v", i, err)
		return
	}
	s.commanded[i] = pct
	s.touched[i] = true
}

// releaseSelected returns every row in the selection's scope to driver/firmware control.
func (s *testModeState) releaseSelected() {
	s.status = ""
	s.forEachInGroup(func(i int) {
		if err := s.rows[i].release(); err != nil {
			s.status = fmt.Sprintf("row %d: %v", i, err)
			return
		}
		s.touched[i] = false
		s.commanded[i] = -1
	})
}

// releaseTouched returns every manually controlled row to automatic control.
func (s *testModeState) releaseTouched() {
	for i := range s.rows {
		if s.touched[i] {
			if err := s.rows[i].release(); err != nil {
				fmt.Fprintf(os.Stderr, "WARN: row %d: %v\n", i, err)
			}
			s.touched[i] = false
		}
	}
}

// render draws the whole screen: title, help, one line per row, and the
// pending/status footer. When there are more body lines than fit, the row
// window scrolls so the selected row stays on screen.
func (s *testModeState) render() {
	var b strings.Builder
	b.WriteString("\x1b[2J\x1b[H")
	line := func(format string, args ...any) {
		out := fmt.Sprintf(format, args...)
		// Wrap-free guarantee: a row wider than the terminal would wrap and
		// misalign every column below it.
		if s.width > 0 && len([]rune(out)) > s.width {
			out = string([]rune(out)[:s.width])
		}
		// \r\n, not \n: MakeRaw disabled the tty's ONLCR output mapping, so a
		// bare \n would leave the cursor mid-line and stair-step the screen.
		b.WriteString(out)
		b.WriteString("\r\n")
	}
	line("%s", "type a number to set % | +/- 1% | (a)uto | (q)uits")
	line("")
	// Row region is built as a slice first so it can be scrolled as a unit.
	var body []string
	selLine := 0 // body-line index of the selected row
	seenHeader := false
	for i, row := range s.rows {
		marker := "    "
		if i == s.selected {
			marker = ">   "
			selLine = len(body)
		}
		if row.isHeader {
			if seenHeader {
				body = append(body, "")
			}
			seenHeader = true
			body = append(body, marker+row.group)
			continue
		}
		// Numbers are right-aligned so they don't wiggle as speeds change.
		speed := "  --"
		if v := row.read(); v >= 0 {
			speed = fmt.Sprintf("%3d%%", v)
		}
		mode := "auto"
		cmd := ""
		if s.touched[i] {
			mode = "manual"
			cmd = fmt.Sprintf("%3d%%", s.commanded[i])
		}
		tach := ""
		if row.tach != nil {
			tach = row.tach()
		}
		body = append(body, fmt.Sprintf("%s%-6s %4s  %-6s%4s  %6s", marker, row.ch, speed, mode, cmd, tach))
	}
	// Scroll window: height 0 (no TTY) draws every line, as before.
	scrollHint := ""
	if s.height > 0 {
		const chrome = 5 // title, help, blank, blank, footer
		maxBody := s.height - chrome
		if maxBody < 1 {
			maxBody = 1
		}
		if len(body) > maxBody {
			// Keep the selected row inside the window, clamped to the ends.
			if s.top > selLine {
				s.top = selLine
			}
			if lim := selLine - maxBody + 1; s.top < lim {
				s.top = lim
			}
			if lim := len(body) - maxBody; s.top > lim {
				s.top = lim
			}
			scrollHint = fmt.Sprintf("  ·  %d-%d/%d", s.top+1, s.top+maxBody, len(body))
			body = body[s.top : s.top+maxBody]
		}
	}
	for _, l := range body {
		line("%s", l)
	}
	footer := ""
	if s.pending != "" {
		footer = "set: " + s.pending
	}
	if s.status != "" {
		if footer != "" {
			footer += "  ·  "
		}
		footer += s.status
	}
	footer += scrollHint
	line("")
	line("%s", footer)
	os.Stdout.WriteString(b.String())
}

// runTestMode implements the --test-mode flag. It never reads config.yaml:
// the rows are discovered from the hardware, like --write-config.
func runTestMode() int {
	// The TUI is the interface: daemon log lines on stderr would corrupt the
	// screen, so the standard logger is silenced for the session.
	log.SetOutput(io.Discard)

	gpuDeviceCount := 0
	if ret := nvml.Init(); ret == nvml.SUCCESS {
		defer nvml.Shutdown()
		if count, ret := nvml.DeviceGetCount(); ret == nvml.SUCCESS {
			gpuDeviceCount = count
		}
	}
	rows := buildTestRows("/sys/class/hwmon", gpuDeviceCount)
	if len(rows) == 0 {
		fmt.Fprintln(os.Stderr, "FATAL: no controllable fans found (no pwm hwmon devices, no NVML fans).")
		return 1
	}

	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: --test-mode needs a terminal: %v\n", err)
		return 1
	}
	defer term.Restore(int(os.Stdin.Fd()), oldState)

	s := newTestModeState(rows)
	if w, h, err := term.GetSize(int(os.Stdin.Fd())); err == nil {
		if w > 0 {
			s.width = w
		}
		if h > 0 {
			s.height = h
		}
	}
	keys := make(chan rune, 64)
	go func() {
		var dec keyDecoder
		buf := make([]byte, 32)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				dec.feed(buf[:n], func(r rune) { keys <- r })
			}
			if err != nil {
				close(keys)
				return
			}
		}
	}()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	quit := false
	for !quit {
		s.render()
		select {
		case r, ok := <-keys:
			if !ok {
				quit = true
				continue
			}
			switch {
			case r == keyArrowUp:
				s.move(-1)
			case r == keyArrowDown:
				s.move(+1)
			case r >= '0' && r <= '9':
				s.typeDigit(r)
			case r == 0x7f: // backspace
				s.backspace()
			case r == '\r' || r == '\n':
				s.commitSpeed()
			case r == '+' || r == '=':
				s.stepSpeed(+1)
			case r == '-':
				s.stepSpeed(-1)
			case r == 'a':
				s.releaseSelected()
			case r == 'q', r == 0x03: // q or Ctrl-C
				quit = true
			}
		case <-ticker.C:
		}
	}

	s.releaseTouched()
	// Still in raw mode here (the Restore defer runs after this), so the
	// farewell gets the explicit \r too.
	fmt.Print("Fans returned to automatic control. Bye.\r\n")
	return 0
}
