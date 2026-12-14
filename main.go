// netkill - see which apps are using your internet right now, and kill them.
//
// Live list sorted by current speed. Move with the arrow keys, press k (or
// click [ kill ]) to stop the selected app.
//
//	netkill             interactive list
//	netkill --once      print one snapshot and exit
//	sudo netkill        also lets you kill system (root) processes
//
// Uses only what ships with macOS: nettop for per-connection byte counts and
// ps for process details. Loopback traffic (localhost) is ignored.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// smoothing is the weight of the newest sample in the displayed speed.
const smoothing = 0.6

var (
	nettopCmd = []string{"/usr/bin/nettop", "-x", "-n", "-L", "1", "-J", "bytes_in,bytes_out"}
	psCmd     = []string{"/bin/ps", "-axo", "pid=,ppid=,uid=,comm="}
	loopback  = []string{"127.", "localhost", "::1.", "::1:", "fe80::1%lo0"}
)

// ---------------------------------------------------------------- sampling

type flowKey struct {
	pid  int
	flow string
}

type counters struct{ in, out int64 }

type procInfo struct {
	ppid, uid int
	path      string
}

// rowKey identifies one line of the list: a whole .app bundle, or one process.
type rowKey struct {
	app  bool
	root string // bundle path for apps, executable path otherwise
	pid  int    // 0 for apps
}

func run(args []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, args[0], args[1:]...).Output()
	if err != nil && len(out) == 0 {
		return "", fmt.Errorf("%s: %w", filepath.Base(args[0]), err)
	}
	return string(out), nil
}

// rsplit3 splits "head,a,b," from the right, so commas in head survive.
func rsplit3(line string) (head, a, b string, ok bool) {
	i3 := strings.LastIndexByte(line, ',')
	if i3 < 0 {
		return
	}
	i2 := strings.LastIndexByte(line[:i3], ',')
	if i2 < 0 {
		return
	}
	i1 := strings.LastIndexByte(line[:i2], ',')
	if i1 < 0 {
		return
	}
	return line[:i1], line[i1+1 : i2], line[i2+1 : i3], true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isLoopback(end string) bool {
	for _, p := range loopback {
		if strings.HasPrefix(end, p) {
			return true
		}
	}
	return false
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// parseFlows reads nettop's CSV: a "name.pid" line per process, followed by
// one line per connection of that process.
func parseFlows(out string) (map[flowKey]counters, map[int]string) {
	flows := map[flowKey]counters{}
	short := map[int]string{}
	pid := -1
	for i, line := range strings.Split(out, "\n") {
		if i == 0 {
			continue
		}
		head, bIn, bOut, ok := rsplit3(line)
		if !ok {
			continue
		}
		if strings.Contains(head, "<->") {
			if pid < 0 {
				continue
			}
			ends := head
			if sp := strings.IndexByte(head, ' '); sp >= 0 {
				ends = head[sp+1:]
			}
			local, remote, _ := strings.Cut(ends, "<->")
			if isLoopback(local) || isLoopback(remote) {
				continue
			}
			k := flowKey{pid, head}
			c := flows[k]
			c.in += atoi64(bIn)
			c.out += atoi64(bOut)
			flows[k] = c
		} else if dot := strings.LastIndexByte(head, '.'); dot >= 0 && isDigits(head[dot+1:]) {
			pid, _ = strconv.Atoi(head[dot+1:])
			short[pid] = strings.TrimSpace(head[:dot])
		} else {
			pid = -1
		}
	}
	return flows, short
}

func nextField(s string) (field, rest string) {
	s = strings.TrimLeft(s, " \t")
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}

func parseProcs(out string) map[int]procInfo {
	procs := map[int]procInfo{}
	for _, line := range strings.Split(out, "\n") {
		f1, rest := nextField(line)
		f2, rest := nextField(rest)
		f3, rest := nextField(rest)
		path := strings.TrimLeft(rest, " \t")
		if path == "" {
			continue
		}
		pid, e1 := strconv.Atoi(f1)
		ppid, e2 := strconv.Atoi(f2)
		uid, e3 := strconv.Atoi(f3)
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		procs[pid] = procInfo{ppid, uid, path}
	}
	return procs
}

func readFlows() (map[flowKey]counters, map[int]string, error) {
	out, err := run(nettopCmd)
	if err != nil {
		return nil, nil, err
	}
	flows, short := parseFlows(out)
	return flows, short, nil
}

func readProcs() (map[int]procInfo, error) {
	out, err := run(psCmd)
	if err != nil {
		return nil, err
	}
	return parseProcs(out), nil
}

// identify maps a process to its row. Everything inside one .app bundle
// (helpers, renderers...) is one row, so killing it takes the whole app down.
// Anything else is one row per process.
func identify(pid int, path, short string) (key rowKey, name string, isApp bool) {
	if i := strings.Index(path, ".app/"); i != -1 {
		root := path[:i+4]
		return rowKey{app: true, root: root}, strings.TrimSuffix(filepath.Base(root), ".app"), true
	}
	name = short
	if path != "" {
		name = filepath.Base(path)
	}
	if name == "" {
		name = fmt.Sprintf("pid %d", pid)
	}
	return rowKey{root: path, pid: pid}, name, false
}

// members lists every live pid belonging to a row.
func members(key rowKey, procs map[int]procInfo) []int {
	var pids []int
	if key.app {
		for pid, info := range procs {
			if k, _, _ := identify(pid, info.path, ""); k == key {
				pids = append(pids, pid)
			}
		}
	} else if info, ok := procs[key.pid]; ok && info.path == key.root {
		pids = append(pids, key.pid)
	}
	sort.Ints(pids)
	return pids
}

type candidate struct {
	proto string
	val   counters
}

func protoOf(flow string) string {
	proto, _, _ := strings.Cut(flow, " ")
	return proto
}

// adopt handles a connection that changed its label: that is not new traffic,
// so reuse the counters of a vanished connection of the same process and
// protocol.
func adopt(vanished map[int][]candidate, pid int, flow string, now counters) counters {
	cands := vanished[pid]
	proto := protoOf(flow)
	best := -1
	for i, c := range cands {
		if c.proto == proto && c.val.in <= now.in && c.val.out <= now.out {
			if best < 0 || c.val.in+c.val.out > cands[best].val.in+cands[best].val.out {
				best = i
			}
		}
	}
	if best < 0 {
		return counters{}
	}
	val := cands[best].val
	vanished[pid] = append(cands[:best], cands[best+1:]...)
	return val
}

type row struct {
	key               rowKey
	name              string
	isApp             bool
	pids              []int
	mine              bool // every process is ours to kill
	hostsUs           bool // netkill itself runs inside this row
	rateIn, rateOut   float64
	totalIn, totalOut int64
	curIn, curOut     int64
}

func (r *row) rate() float64 { return r.rateIn + r.rateOut }
func (r *row) total() int64  { return r.totalIn + r.totalOut }

type monitor struct {
	mu        sync.Mutex
	interval  time.Duration
	rows      map[rowKey]*row
	prev      map[flowKey]counters
	prevT     time.Time
	samples   int
	err       string
	ancestors map[int]bool
}

func newMonitor(interval time.Duration) *monitor {
	return &monitor{interval: interval, rows: map[rowKey]*row{}}
}

func (m *monitor) loop() {
	for {
		start := time.Now()
		err := m.step()
		m.mu.Lock()
		m.err = ""
		if err != nil { // keep the UI alive, show the reason
			m.err = err.Error()
		}
		m.mu.Unlock()
		wait := m.interval - time.Since(start)
		if wait < 200*time.Millisecond {
			wait = 200 * time.Millisecond
		}
		time.Sleep(wait)
	}
}

func (m *monitor) status() (samples int, err string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.samples, m.err
}

func (m *monitor) step() error {
	now := time.Now()
	flows, short, err := readFlows()
	if err != nil {
		return err
	}
	procs, err := readProcs()
	if err != nil {
		return err
	}

	delta := map[int]counters{}
	dt := 0.0
	if m.prev != nil {
		dt = now.Sub(m.prevT).Seconds()
		if dt < 0.1 {
			dt = 0.1
		}
		vanished := map[int][]candidate{}
		for k, v := range m.prev {
			if _, still := flows[k]; !still && (v.in != 0 || v.out != 0) {
				vanished[k.pid] = append(vanished[k.pid], candidate{protoOf(k.flow), v})
			}
		}
		for k, v := range flows {
			old, seen := m.prev[k]
			if !seen && (v.in != 0 || v.out != 0) {
				old = adopt(vanished, k.pid, k.flow, v)
			}
			dIn, dOut := v.in-old.in, v.out-old.out
			if dIn < 0 {
				dIn = 0
			}
			if dOut < 0 {
				dOut = 0
			}
			if dIn != 0 || dOut != 0 {
				d := delta[k.pid]
				d.in += dIn
				d.out += dOut
				delta[k.pid] = d
			}
		}
	}
	m.prev, m.prevT = flows, now

	if m.ancestors == nil {
		m.ancestors = map[int]bool{}
		for pid := os.Getpid(); !m.ancestors[pid]; {
			info, ok := procs[pid]
			if !ok {
				break
			}
			m.ancestors[pid] = true
			pid = info.ppid
		}
	}

	appPids := map[rowKey][]int{}
	for pid, info := range procs {
		if key, _, isApp := identify(pid, info.path, ""); isApp {
			appPids[key] = append(appPids[key], pid)
		}
	}
	flowPids := map[int]bool{}
	for k := range flows {
		flowPids[k.pid] = true
	}
	euid := os.Geteuid()

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.rows {
		r.curIn, r.curOut = 0, 0
	}
	for pid := range flowPids {
		info, ok := procs[pid]
		if !ok {
			continue
		}
		key, name, isApp := identify(pid, info.path, short[pid])
		r := m.rows[key]
		if r == nil {
			r = &row{key: key, name: name, isApp: isApp}
			m.rows[key] = r
		}
		r.curIn += delta[pid].in
		r.curOut += delta[pid].out
	}
	for key, r := range m.rows {
		var pids []int
		if r.isApp {
			pids = appPids[key]
			sort.Ints(pids)
		} else {
			pids = members(key, procs)
		}
		if len(pids) == 0 {
			delete(m.rows, key)
			continue
		}
		r.pids = pids
		r.mine, r.hostsUs = true, false
		for _, pid := range pids {
			if euid != 0 && procs[pid].uid != euid {
				r.mine = false
			}
			if m.ancestors[pid] {
				r.hostsUs = true
			}
		}
		if dt > 0 {
			r.rateIn = smooth(r.rateIn, float64(r.curIn)/dt)
			r.rateOut = smooth(r.rateOut, float64(r.curOut)/dt)
			r.totalIn += r.curIn
			r.totalOut += r.curOut
		}
	}
	m.samples++
	return nil
}

func smooth(old, cur float64) float64 {
	v := smoothing*cur + (1-smoothing)*old
	if v < 1 {
		return 0
	}
	return v
}

func (m *monitor) snapshot(sortBy string, showAll bool) []row {
	m.mu.Lock()
	rows := make([]row, 0, len(m.rows))
	for _, r := range m.rows {
		if showAll || r.total() > 0 {
			c := *r
			c.pids = append([]int(nil), r.pids...)
			rows = append(rows, c)
		}
	}
	m.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		a, b := &rows[i], &rows[j]
		if sortBy == "total" {
			if a.total() != b.total() {
				return a.total() > b.total()
			}
			if a.rate() != b.rate() {
				return a.rate() > b.rate()
			}
		} else {
			if a.rate() != b.rate() {
				return a.rate() > b.rate()
			}
			if a.total() != b.total() {
				return a.total() > b.total()
			}
		}
		if an, bn := strings.ToLower(a.name), strings.ToLower(b.name); an != bn {
			return an < bn
		}
		return a.key.pid < b.key.pid
	})
	return rows
}

// killRow signals every process of a row.
func killRow(r *row, sig syscall.Signal) (sent, denied int) {
	procs, err := readProcs()
	if err != nil {
		return 0, 0
	}
	for _, pid := range members(r.key, procs) {
		if pid <= 1 || pid == os.Getpid() {
			continue
		}
		switch syscall.Kill(pid, sig) {
		case nil:
			sent++
		case syscall.EPERM:
			denied++
		}
	}
	return sent, denied
}

// -------------------------------------------------------------- formatting

func human(n float64) string {
	for _, unit := range []string{"B", "KB", "MB", "GB"} {
		if n < 999.5 {
			if unit == "B" {
				return fmt.Sprintf("%d B", int64(n))
			}
			return fmt.Sprintf("%.1f %s", n, unit)
		}
		n /= 1024
	}
	return fmt.Sprintf("%.1f TB", n)
}

func speed(n float64) string {
	if n >= 1 {
		return human(n) + "/s"
	}
	return "-"
}

func plural(n int) string {
	if n == 1 {
		return "1 process"
	}
	return fmt.Sprintf("%d processes", n)
}

func pidLabel(r *row) string {
	if r.isApp && len(r.pids) > 1 {
		return fmt.Sprintf("x%d", len(r.pids))
	}
	return strconv.Itoa(r.pids[0])
}

func ljust(s string, w int) string {
	if n := len([]rune(s)); n < w {
		return s + strings.Repeat(" ", w-n)
	}
	return s
}

func rjust(s string, w int) string {
	if n := len([]rune(s)); n < w {
		return strings.Repeat(" ", w-n) + s
	}
	return s
}

func clip(s string, w int) string {
	if r := []rune(s); len(r) > w {
		if w < 0 {
			w = 0
		}
		return string(r[:w])
	}
	return s
}

// ----------------------------------------------------------------- screen

type attr uint16

const (
	bold attr = 1 << iota
	dim
	reverse
	underline
)

const (
	green  attr = 1 << 8
	cyan   attr = 2 << 8
	red    attr = 3 << 8
	yellow attr = 4 << 8
)

var colorCode = map[attr]string{green: "32", cyan: "36", red: "31", yellow: "33"}

type cell struct {
	r rune
	a attr
}

// screen is an off-screen grid; render turns it into one terminal write.
type screen struct {
	w, h  int
	cells []cell
}

func (s *screen) resize(w, h int) {
	s.w, s.h = w, h
	s.cells = make([]cell, w*h)
	s.clear()
}

func (s *screen) clear() {
	for i := range s.cells {
		s.cells[i] = cell{' ', 0}
	}
}

func (s *screen) put(y, x int, text string, a attr) {
	if y < 0 || y >= s.h || x < 0 {
		return
	}
	for _, r := range text {
		if x >= s.w {
			return
		}
		s.cells[y*s.w+x] = cell{r, a}
		x++
	}
}

func (s *screen) line(y int) string {
	var b strings.Builder
	for _, c := range s.cells[y*s.w : (y+1)*s.w] {
		b.WriteRune(c.r)
	}
	return b.String()
}

func sgr(a attr) string {
	codes := "0"
	if a&bold != 0 {
		codes += ";1"
	}
	if a&dim != 0 {
		codes += ";2"
	}
	if a&underline != 0 {
		codes += ";4"
	}
	if a&reverse != 0 {
		codes += ";7"
	}
	if c, ok := colorCode[a&0xff00]; ok {
		codes += ";" + c
	}
	return "\x1b[" + codes + "m"
}

func (s *screen) render() string {
	var b strings.Builder
	for y := 0; y < s.h; y++ {
		line := s.cells[y*s.w : (y+1)*s.w]
		end := len(line)
		for end > 0 && line[end-1] == (cell{' ', 0}) {
			end--
		}
		fmt.Fprintf(&b, "\x1b[%d;1H\x1b[0m", y+1)
		cur := attr(0)
		for _, c := range line[:end] {
			if c.a != cur {
				b.WriteString(sgr(c.a))
				cur = c.a
			}
			b.WriteRune(c.r)
		}
		b.WriteString("\x1b[0m\x1b[K")
	}
	return b.String()
}

// --------------------------------------------------------------- terminal

func ioctl(fd int, req uint, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

func getTermios(fd int) (syscall.Termios, error) {
	var t syscall.Termios
	err := ioctl(fd, syscall.TIOCGETA, unsafe.Pointer(&t))
	return t, err
}

func isTerminal(fd int) bool {
	_, err := getTermios(fd)
	return err == nil
}

func termSize() (w, h int) {
	var ws struct{ row, col, x, y uint16 }
	if ioctl(1, syscall.TIOCGWINSZ, unsafe.Pointer(&ws)) != nil || ws.col == 0 || ws.row == 0 {
		return 80, 24
	}
	return int(ws.col), int(ws.row)
}

// rawMode switches the terminal to raw input on the alternate screen with
// mouse reporting, and returns the function that undoes all of it.
func rawMode() (restore func(), err error) {
	saved, err := getTermios(0)
	if err != nil {
		return nil, err
	}
	raw := saved
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if err := ioctl(0, syscall.TIOCSETA, unsafe.Pointer(&raw)); err != nil {
		return nil, err
	}
	os.Stdout.WriteString("\x1b[?1049h\x1b[?25l\x1b[?1000h\x1b[?1006h")
	var once sync.Once
	return func() {
		once.Do(func() {
			os.Stdout.WriteString("\x1b[?1006l\x1b[?1000l\x1b[0m\x1b[?25h\x1b[?1049l")
			ioctl(0, syscall.TIOCSETA, unsafe.Pointer(&saved))
		})
	}, nil
}

type eventKind int

const (
	evKey eventKind = iota
	evEsc
	evUp
	evDown
	evPgUp
	evPgDn
	evHome
	evEnd
	evDelete
	evClick
	evWheelUp
	evWheelDown
)

type event struct {
	kind eventKind
	ch   byte
	x, y int
}

// parseInput turns raw terminal bytes into key and mouse events.
func parseInput(buf []byte) []event {
	var evs []event
	for i := 0; i < len(buf); {
		b := buf[i]
		if b != 0x1b {
			evs = append(evs, event{kind: evKey, ch: b})
			i++
			continue
		}
		if i+1 >= len(buf) || (buf[i+1] != '[' && buf[i+1] != 'O') {
			evs = append(evs, event{kind: evEsc})
			i++
			continue
		}
		j := i + 2
		for j < len(buf) && (buf[j] < 0x40 || buf[j] > 0x7e) {
			j++
		}
		if j >= len(buf) {
			break // incomplete sequence
		}
		params, final := string(buf[i+2:j]), buf[j]
		i = j + 1
		switch {
		case strings.HasPrefix(params, "<"):
			var btn, x, y int
			if n, _ := fmt.Sscanf(params[1:], "%d;%d;%d", &btn, &x, &y); n != 3 {
				continue
			}
			switch {
			case btn == 64:
				evs = append(evs, event{kind: evWheelUp})
			case btn == 65:
				evs = append(evs, event{kind: evWheelDown})
			case btn == 0 && final == 'M':
				evs = append(evs, event{kind: evClick, x: x - 1, y: y - 1})
			}
		case final == 'A':
			evs = append(evs, event{kind: evUp})
		case final == 'B':
			evs = append(evs, event{kind: evDown})
		case final == 'H' || (final == '~' && (params == "1" || params == "7")):
			evs = append(evs, event{kind: evHome})
		case final == 'F' || (final == '~' && (params == "4" || params == "8")):
			evs = append(evs, event{kind: evEnd})
		case final == '~' && params == "5":
			evs = append(evs, event{kind: evPgUp})
		case final == '~' && params == "6":
			evs = append(evs, event{kind: evPgDn})
		case final == '~' && params == "3":
			evs = append(evs, event{kind: evDelete})
		}
	}
	return evs
}

// --------------------------------------------------------------------- UI

const listY = 3

type ui struct {
	scr          *screen
	mon          *monitor
	sortBy       string
	showAll      bool
	hasSel       bool
	selKey       rowKey
	sel, top     int
	rows         []row
	confirm      *row // row awaiting y / f / n
	message      string
	messageUntil time.Time
	btnX0, btnX1 int             // columns of the kill button
	muted        map[string]bool // lower-cased names excluded from background alerts
}

func (u *ui) say(text string, d time.Duration) {
	u.message, u.messageUntil = text, time.Now().Add(d)
}

func (u *ui) refreshRows() {
	u.rows = u.mon.snapshot(u.sortBy, u.showAll)
	if u.hasSel {
		for i := range u.rows {
			if u.rows[i].key == u.selKey {
				u.sel = i
				break
			}
		}
	}
	u.clampSel()
}

func (u *ui) clampSel() {
	if u.sel > len(u.rows)-1 {
		u.sel = len(u.rows) - 1
	}
	if u.sel < 0 {
		u.sel = 0
	}
	u.hasSel = len(u.rows) > 0
	if u.hasSel {
		u.selKey = u.rows[u.sel].key
	}
}

func (u *ui) draw() {
	s := u.scr
	w, h := s.w, s.h
	s.clear()

	var tIn, tOut float64
	for i := range u.rows {
		tIn += u.rows[i].rateIn
		tOut += u.rows[i].rateOut
	}
	s.put(0, 1, "netkill", bold|yellow)
	s.put(0, 10, "apps using your internet", dim)
	summary := fmt.Sprintf("down %s   up %s", speed(tIn), speed(tOut))
	sx := w - len(summary) - 2
	if sx < 36 {
		sx = 36
	}
	s.put(0, sx, summary, bold)

	showBar := w >= 96
	barW, barCols := 0, 0
	if showBar {
		barW, barCols = 12, 14
	}
	nameW := w - (8 + 12 + 12 + 10 + barCols + 10) - 3
	if nameW < 12 {
		nameW = 12
	}
	xPid := 2 + nameW
	xDown, xUp, xTotal := xPid+8, xPid+20, xPid+32
	xBar := xTotal + 10
	xBtn := xBar + barCols
	u.btnX0, u.btnX1 = xBtn, xBtn+7

	head := underline | dim
	s.put(2, 2, ljust("APP", nameW), head)
	s.put(2, xPid, rjust("PID", 7), head)
	s.put(2, xDown, rjust("DOWN", 11), head)
	s.put(2, xUp, rjust("UP", 11), head)
	s.put(2, xTotal, rjust("TOTAL", 9), head)

	body := h - listY - 3
	if body < 1 {
		body = 1
	}
	if u.sel < u.top {
		u.top = u.sel
	}
	if u.sel >= u.top+body {
		u.top = u.sel - body + 1
	}
	if u.top > len(u.rows)-body {
		u.top = len(u.rows) - body
	}
	if u.top < 0 {
		u.top = 0
	}
	peak := 1.0
	for i := range u.rows {
		if r := u.rows[i].rate(); r > peak {
			peak = r
		}
	}

	samples, monErr := u.mon.status()
	if len(u.rows) == 0 {
		text := "nothing has used the network yet - press a to show idle apps"
		if samples < 2 {
			text = "measuring..."
		}
		s.put(listY+1, 2, text, dim)
	}

	for i := 0; i < body && u.top+i < len(u.rows); i++ {
		r := &u.rows[u.top+i]
		y := listY + i
		selected := u.top+i == u.sel
		idle := r.rate() < 1
		var base attr
		if selected {
			base = reverse
			s.put(y, 0, strings.Repeat(" ", w-1), reverse)
		} else if idle {
			base = dim
		}
		// on(a) applies a colour or weight only to rows that are not selected
		on := func(a attr) attr {
			if selected {
				return base
			}
			return base | a
		}
		name := r.name
		if !r.mine {
			name += "  (system)"
		}
		if r.hostsUs {
			name += "  (this terminal)"
		}
		if u.muted[strings.ToLower(r.name)] {
			name += "  (no alerts)"
		}
		marker := " "
		if selected {
			marker = ">"
		}
		nameAttr := base
		if !idle {
			nameAttr |= bold
		}
		s.put(y, 0, marker, base|bold)
		s.put(y, 2, ljust(clip(name, nameW-1), nameW), nameAttr)
		s.put(y, xPid, rjust(pidLabel(r), 7), base)
		if idle {
			s.put(y, xDown, rjust(speed(r.rateIn), 11), base)
			s.put(y, xUp, rjust(speed(r.rateOut), 11), base)
		} else {
			s.put(y, xDown, rjust(speed(r.rateIn), 11), on(green))
			s.put(y, xUp, rjust(speed(r.rateOut), 11), on(cyan))
		}
		s.put(y, xTotal, rjust(human(float64(r.total())), 9), base)
		if showBar {
			filled := 0
			if !idle {
				filled = int(float64(barW)*r.rate()/peak + 0.5)
			}
			s.put(y, xBar, strings.Repeat("#", filled)+strings.Repeat(".", barW-filled), on(green))
		}
		switch {
		case r.mine && selected:
			s.put(y, xBtn, "[ kill ]", reverse|bold)
		case r.mine:
			s.put(y, xBtn, "[ kill ]", red|bold)
		default:
			s.put(y, xBtn, "[ sudo ]", on(dim))
		}
	}

	switch {
	case u.confirm != nil:
		r := u.confirm
		warn := ""
		if r.hostsUs {
			warn = " This is the terminal netkill runs in!"
		}
		text := fmt.Sprintf(" Kill %s (%s)?%s   y = quit it   f = force kill   n = cancel ",
			r.name, plural(len(r.pids)), warn)
		s.put(h-2, 0, ljust(text, w-1), red|bold|reverse)
	case monErr != "":
		s.put(h-2, 1, "sampling failed: "+monErr, red)
	case u.message != "" && time.Now().Before(u.messageUntil):
		s.put(h-2, 1, u.message, bold)
	}

	idleVerb := "show"
	if u.showAll {
		idleVerb = "hide"
	}
	s.put(h-1, 1, fmt.Sprintf("up/down select  k kill  x mute alerts  s sort: %s  a %s idle  q quit",
		u.sortBy, idleVerb), dim)
}

func (u *ui) selected() *row {
	if len(u.rows) == 0 {
		return nil
	}
	return &u.rows[u.sel]
}

func (u *ui) ask(r *row) {
	if r == nil {
		return
	}
	u.selKey, u.hasSel = r.key, true
	if !r.mine {
		u.say(fmt.Sprintf("%s is a system process - run 'sudo netkill' to kill it.", r.name), 8*time.Second)
		return
	}
	c := *r
	u.confirm = &c
}

func (u *ui) finishKill(r *row, sig syscall.Signal) {
	sent, denied := killRow(r, sig)
	var text string
	switch {
	case sent > 0 && sig == syscall.SIGKILL:
		text = fmt.Sprintf("Force killed %s (%s).", r.name, plural(sent))
	case sent > 0:
		text = fmt.Sprintf("Told %s to quit (%s). Still listed? Press k, then f.", r.name, plural(sent))
	case denied > 0:
		text = fmt.Sprintf("Not allowed to kill %s - it needs 'sudo netkill'.", r.name)
	default:
		text = fmt.Sprintf("%s had already quit.", r.name)
	}
	if sent > 0 && denied > 0 {
		text += fmt.Sprintf(" %s need sudo.", plural(denied))
	}
	u.say(text, 8*time.Second)
}

func (u *ui) move(step int) {
	if len(u.rows) > 0 {
		u.sel += step
		u.clampSel()
	}
}

// onEvent handles one key or mouse event. It returns false to quit.
func (u *ui) onEvent(e event) bool {
	if u.confirm != nil {
		r := u.confirm
		u.confirm = nil
		switch {
		case e.kind == evKey && (e.ch == 'y' || e.ch == 'Y' || e.ch == '\r' || e.ch == '\n'):
			u.finishKill(r, syscall.SIGTERM)
		case e.kind == evKey && (e.ch == 'f' || e.ch == 'F'):
			u.finishKill(r, syscall.SIGKILL)
		case e.kind == evClick || e.kind == evWheelUp || e.kind == evWheelDown:
			u.confirm = r // stray mouse input must not answer the question
		default:
			u.say("Cancelled.", 2*time.Second)
		}
		return true
	}

	switch e.kind {
	case evEsc:
		return false
	case evUp, evWheelUp:
		u.move(-1)
	case evDown, evWheelDown:
		u.move(1)
	case evPgUp:
		u.move(-10)
	case evPgDn:
		u.move(10)
	case evHome:
		u.move(-len(u.rows))
	case evEnd:
		u.move(len(u.rows))
	case evDelete:
		u.ask(u.selected())
	case evClick:
		index := u.top + e.y - listY
		if e.y < listY || index < 0 || index >= len(u.rows) {
			break
		}
		u.sel = index
		u.clampSel()
		if e.x >= u.btnX0 && e.x <= u.btnX1 {
			u.ask(&u.rows[index])
		}
	case evKey:
		switch e.ch {
		case 'q', 'Q', 3: // 3 = ctrl-c
			return false
		case 'p':
			u.move(-1)
		case 'j', 'n':
			u.move(1)
		case 'g':
			u.move(-len(u.rows))
		case 'G':
			u.move(len(u.rows))
		case 'k', 'K', '\r', '\n', 127, 8:
			u.ask(u.selected())
		case 's', 'S':
			if u.sortBy == "speed" {
				u.sortBy = "total"
			} else {
				u.sortBy = "speed"
			}
		case 'a', 'A':
			u.showAll = !u.showAll
		case 'x', 'X':
			u.toggleMute(u.selected())
		}
	}
	return true
}

// toggleMute adds or removes the row from the background watcher's exclude list.
func (u *ui) toggleMute(r *row) {
	if r == nil {
		return
	}
	mute := !u.muted[strings.ToLower(r.name)]
	if _, err := setExcluded(r.name, mute); err != nil {
		u.say("Could not save: "+err.Error(), 8*time.Second)
		return
	}
	u.muted = mutedNames()
	if mute {
		u.say(fmt.Sprintf("No more background alerts for %s. Press x again to undo.", r.name), 6*time.Second)
	} else {
		u.say(fmt.Sprintf("Background alerts are back on for %s.", r.name), 6*time.Second)
	}
}

func runUI(mon *monitor) error {
	restore, err := rawMode()
	if err != nil {
		return err
	}
	defer restore()

	events := make(chan event, 64)
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				close(events)
				return
			}
			for _, e := range parseInput(buf[:n]) {
				events <- e
			}
		}
	}()
	resized := make(chan os.Signal, 1)
	signal.Notify(resized, syscall.SIGWINCH)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()

	u := &ui{scr: &screen{}, mon: mon, sortBy: "speed", muted: mutedNames()}
	for {
		if w, h := termSize(); w != u.scr.w || h != u.scr.h {
			u.scr.resize(w, h)
		}
		if u.confirm == nil {
			u.refreshRows()
		}
		u.draw()
		os.Stdout.WriteString(u.scr.render())

		select {
		case e, ok := <-events:
			if !ok || !u.onEvent(e) {
				return nil
			}
		case <-resized:
		case <-stop:
			return nil
		case <-tick.C:
		}
	}
}

func runOnce(mon *monitor, wait time.Duration) error {
	if err := mon.step(); err != nil {
		return err
	}
	time.Sleep(wait)
	if err := mon.step(); err != nil {
		return err
	}
	rows := mon.snapshot("speed", false)
	fmt.Printf("%-36s %7s %12s %12s\n", "APP", "PID", "DOWN", "UP")
	for i := range rows {
		r := &rows[i]
		// one sample only, so show the raw speed rather than the smoothed one
		fmt.Printf("%-36s %7s %12s %12s\n", clip(r.name, 36), pidLabel(r),
			speed(r.rateIn/smoothing), speed(r.rateOut/smoothing))
	}
	if len(rows) == 0 {
		fmt.Printf("(no network traffic in the last %g seconds)\n", wait.Seconds())
	}
	return nil
}

func main() {
	if len(os.Args) > 1 {
		if handled, err := runCommand(os.Args[1:]); handled {
			if err != nil {
				fmt.Fprintln(os.Stderr, "netkill:", err)
				os.Exit(1)
			}
			return
		}
	}
	interval := 1.5
	flag.Float64Var(&interval, "interval", interval, "seconds between samples")
	flag.Float64Var(&interval, "i", interval, "seconds between samples (short for -interval)")
	once := flag.Bool("once", false, "print one snapshot and exit")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usageText) }
	flag.Parse()

	if _, err := os.Stat(nettopCmd[0]); err != nil {
		fmt.Fprintln(os.Stderr, "netkill needs macOS (it reads /usr/bin/nettop).")
		os.Exit(1)
	}
	if interval < 0.5 {
		interval = 0.5
	}
	mon := newMonitor(time.Duration(interval * float64(time.Second)))

	var err error
	if *once || !isTerminal(1) || !isTerminal(0) {
		wait := 2 * mon.interval
		if wait < time.Second {
			wait = time.Second
		}
		err = runOnce(mon, wait)
	} else {
		go mon.loop()
		err = runUI(mon)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "netkill:", err)
		os.Exit(1)
	}
}
