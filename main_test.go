package main

import (
	"strings"
	"testing"
)

const nettopSample = `,bytes_in,bytes_out,
apsd.392,5698,39885,
tcp4 192.168.1.18:49301<->17.57.145.38:5223,5698,39885,
udp4 *:*<->*:*,,,
Creative Cloud .1061,38148,12488,
tcp6 fe80::1.49301<->2001:db8::1.443,100,50,
tcp6 fe80::1.49301<->2001:db8::1.443,7,3,
node.77,900,900,
tcp4 127.0.0.1:5000<->127.0.0.1:61234,900,900,
`

func TestParseFlows(t *testing.T) {
	flows, short := parseFlows(nettopSample)
	if short[392] != "apsd" || short[1061] != "Creative Cloud" {
		t.Fatalf("short names: %v", short)
	}
	if got := flows[flowKey{392, "tcp4 192.168.1.18:49301<->17.57.145.38:5223"}]; got != (counters{5698, 39885}) {
		t.Errorf("apsd flow: %+v", got)
	}
	// an IPv6 flow ends in ".443" like a "name.pid" line, and duplicates add up
	if got := flows[flowKey{1061, "tcp6 fe80::1.49301<->2001:db8::1.443"}]; got != (counters{107, 53}) {
		t.Errorf("ipv6 flow: %+v", got)
	}
	for k := range flows {
		if k.pid == 77 {
			t.Errorf("loopback flow was counted: %v", k)
		}
	}
}

func TestParseProcs(t *testing.T) {
	procs := parseProcs("    1     0     0 /sbin/launchd\n  912     1   501 /Applications/My App.app/Contents/MacOS/My App\n")
	if procs[1] != (procInfo{0, 0, "/sbin/launchd"}) {
		t.Errorf("launchd: %+v", procs[1])
	}
	if procs[912].path != "/Applications/My App.app/Contents/MacOS/My App" || procs[912].uid != 501 {
		t.Errorf("path with spaces: %+v", procs[912])
	}
}

func TestIdentify(t *testing.T) {
	helper := "/Applications/Brave Browser.app/Contents/Frameworks/Brave Helper.app/Contents/MacOS/Brave Helper"
	key, name, isApp := identify(10, helper, "")
	if !isApp || name != "Brave Browser" || key.root != "/Applications/Brave Browser.app" {
		t.Errorf("helper should belong to the outer app: %+v %q", key, name)
	}
	key, name, isApp = identify(20, "/usr/bin/curl", "curl")
	if isApp || name != "curl" || key.pid != 20 {
		t.Errorf("plain process: %+v %q", key, name)
	}
	procs := map[int]procInfo{10: {1, 501, helper}, 11: {1, 501, "/Applications/Brave Browser.app/Contents/MacOS/Brave Browser"}, 20: {1, 501, "/usr/bin/curl"}}
	if got := members(rowKey{app: true, root: "/Applications/Brave Browser.app"}, procs); len(got) != 2 {
		t.Errorf("app members: %v", got)
	}
	if got := members(rowKey{root: "/usr/bin/other", pid: 20}, procs); len(got) != 0 {
		t.Errorf("a reused pid must not match: %v", got)
	}
}

func TestAdopt(t *testing.T) {
	vanished := map[int][]candidate{5: {{"tcp4", counters{100, 10}}, {"tcp4", counters{900, 90}}, {"udp4", counters{950, 95}}}}
	if got := adopt(vanished, 5, "tcp4 a<->b", counters{1000, 100}); got != (counters{900, 90}) {
		t.Errorf("should adopt the largest matching flow: %+v", got)
	}
	if len(vanished[5]) != 2 {
		t.Errorf("adopted flow should be removed: %v", vanished[5])
	}
	if got := adopt(vanished, 5, "tcp4 a<->b", counters{50, 5}); got != (counters{}) {
		t.Errorf("a smaller flow is new traffic: %+v", got)
	}
}

func TestParseInput(t *testing.T) {
	evs := parseInput([]byte("k\x1b[A\x1b[B\x1b[<0;93;5M\x1b[<0;93;5m\x1b[<65;1;1M\x1b"))
	want := []eventKind{evKey, evUp, evDown, evClick, evWheelDown, evEsc}
	if len(evs) != len(want) {
		t.Fatalf("events: %+v", evs)
	}
	for i, k := range want {
		if evs[i].kind != k {
			t.Errorf("event %d: got %v want %v", i, evs[i].kind, k)
		}
	}
	if evs[3].x != 92 || evs[3].y != 4 {
		t.Errorf("click position: %+v", evs[3])
	}
}

func TestHuman(t *testing.T) {
	cases := map[float64]string{0: "0 B", 762: "762 B", 2355: "2.3 KB", 6.6 * 1024 * 1024: "6.6 MB"}
	for n, want := range cases {
		if got := human(n); got != want {
			t.Errorf("human(%v) = %q, want %q", n, got, want)
		}
	}
}

func testUI(w, h int) *ui {
	mon := newMonitor(0)
	mon.samples = 5
	mon.rows = map[rowKey]*row{
		{app: true, root: "/Applications/Brave Browser.app"}: {name: "Brave Browser", isApp: true, pids: []int{1, 2, 3}, mine: true, rateIn: 6.6 * 1024 * 1024, rateOut: 496, totalIn: 22 << 20},
		{root: "/usr/bin/curl", pid: 42}:                     {name: "curl", pids: []int{42}, mine: true, rateIn: 300 << 10, totalIn: 1 << 20},
		{root: "/usr/sbin/mDNSResponder", pid: 498}:          {name: "mDNSResponder", pids: []int{498}, totalIn: 4096},
	}
	for k, r := range mon.rows {
		r.key = k
	}
	u := &ui{scr: &screen{}, mon: mon, sortBy: "speed"}
	u.scr.resize(w, h)
	u.refreshRows()
	u.draw()
	return u
}

func TestLayoutAndClicks(t *testing.T) {
	for _, w := range []int{110, 80} {
		u := testUI(w, 12)
		for y := 0; y < u.scr.h; y++ {
			t.Logf("|%s|", u.scr.line(y))
		}
		first := u.scr.line(listY)
		if !strings.HasPrefix(first, "> Brave Browser") || !strings.Contains(first, "6.6 MB/s") {
			t.Errorf("width %d: fastest app should be first: %q", w, first)
		}
		if got := strings.Index(u.scr.line(listY+1), "[ kill ]"); got != u.btnX0 {
			t.Errorf("width %d: button drawn at %d, click target at %d", w, got, u.btnX0)
		}
		if !strings.Contains(u.scr.line(listY+2), "[ sudo ]") {
			t.Errorf("width %d: system process should not offer kill", w)
		}

		// clicking a row's button asks about that row, and never kills by itself
		u.onEvent(event{kind: evClick, x: u.btnX0 + 2, y: listY + 1})
		if u.confirm == nil || u.confirm.name != "curl" {
			t.Fatalf("width %d: click should ask about curl: %+v", w, u.confirm)
		}
		u.draw()
		if !strings.Contains(u.scr.line(u.scr.h-2), "Kill curl (1 process)?") {
			t.Errorf("width %d: prompt: %q", w, u.scr.line(u.scr.h-2))
		}
		u.onEvent(event{kind: evKey, ch: 'n'})
		if u.confirm != nil {
			t.Errorf("width %d: n should cancel", w)
		}

		// a system row explains itself instead of asking
		u.onEvent(event{kind: evClick, x: u.btnX0 + 2, y: listY + 2})
		if u.confirm != nil || !strings.Contains(u.message, "sudo netkill") {
			t.Errorf("width %d: system row: confirm=%v message=%q", w, u.confirm, u.message)
		}
	}
}

func TestRenderIsPlainTextPlusEscapes(t *testing.T) {
	u := testUI(80, 12)
	out := u.scr.render()
	if !strings.Contains(out, "Brave Browser") || !strings.Contains(out, "\x1b[4;1H") {
		t.Errorf("render output looks wrong: %q", out[:120])
	}
}
