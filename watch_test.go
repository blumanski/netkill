package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tempConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("NETKILL_CONFIG", path)
	return path
}

func TestStableExe(t *testing.T) {
	prefix, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mk := func(path string) string {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	link := func(target, name string) string {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	// A Homebrew layout: bin/netkill -> Cellar/netkill/1.0/bin/netkill, opt/netkill -> Cellar/netkill/1.0
	keg := filepath.Join(prefix, "Cellar", "netkill", "1.0")
	real := mk(filepath.Join(keg, "bin", "netkill"))
	bin := link(real, filepath.Join(prefix, "bin", "netkill"))
	link(keg, filepath.Join(prefix, "opt", "netkill"))
	want := filepath.Join(prefix, "opt", "netkill", "bin", "netkill")
	for _, from := range []string{bin, real} {
		if got := stableExe(from); got != want {
			t.Errorf("stableExe(%s) = %s, want %s", from, got, want)
		}
	}
	// No opt link: fall back to the real file.
	lone := mk(filepath.Join(prefix, "other", "Cellar", "netkill", "1.0", "bin", "netkill"))
	if got := stableExe(lone); got != lone {
		t.Errorf("without an opt link: %s", got)
	}
	// An ordinary install: just resolve the symlink.
	plain := mk(filepath.Join(prefix, "home", "netkill"))
	if got := stableExe(link(plain, filepath.Join(prefix, "home", "nk"))); got != plain {
		t.Errorf("plain symlink: %s", got)
	}
}

func TestConfigIsPrivate(t *testing.T) {
	path := tempConfig(t)
	// An older version left the file readable by everyone; saving tightens it.
	if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tmp", []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(defaultConfig()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("settings file mode is %o, want 600", mode)
	}
	if _, err := loadConfig(); err != nil {
		t.Errorf("settings no longer load: %v", err)
	}
}

func TestParseRate(t *testing.T) {
	cases := map[string]float64{"2MB": 2 << 20, "500KB": 500 << 10, "1.5 mb/s": 1.5 * (1 << 20),
		"800k": 800 << 10, "1g": 1 << 30, "4096": 4096, "off": 0, "": 0, "0": 0}
	for in, want := range cases {
		if got, err := parseRate(in); err != nil || got != want {
			t.Errorf("parseRate(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"fast", "2XB", "MB"} {
		if _, err := parseRate(bad); err == nil {
			t.Errorf("parseRate(%q) should fail", bad)
		}
	}
}

func TestConfigRoundTrip(t *testing.T) {
	path := tempConfig(t)
	cfg, err := loadConfig()
	if err != nil || cfg.Default.Down != "2MB" || cfg.SustainSeconds != 15 {
		t.Fatalf("missing file should give defaults: %+v %v", cfg, err)
	}
	if changed, err := setExcluded("Brave Browser", true); !changed || err != nil {
		t.Fatalf("exclude: %v %v", changed, err)
	}
	if changed, _ := setExcluded("brave browser", true); changed {
		t.Error("excluding twice (any case) should be a no-op")
	}
	cfg, _ = loadConfig()
	if !cfg.excluded("BRAVE BROWSER") || len(cfg.Exclude) != 1 {
		t.Errorf("exclude list: %v", cfg.Exclude)
	}
	if !mutedNames()["brave browser"] {
		t.Error("mutedNames should reflect the file")
	}
	if changed, _ := setExcluded("Brave Browser", false); !changed {
		t.Error("include should change the file")
	}
	if cfg, _ = loadConfig(); cfg.excluded("Brave Browser") {
		t.Error("still excluded after include")
	}

	// a partial file keeps the other defaults; a broken one is reported
	os.WriteFile(path, []byte(`{"default": {"down": "9MB"}, "apps": {"Dropbox": {"up": "off"}}}`), 0o644)
	cfg, err = loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if d, u := cfg.limitsFor("anything"); d != 9<<20 || u != 500<<10 {
		t.Errorf("default limits: %v %v", d, u)
	}
	if d, u := cfg.limitsFor("dropbox"); d != 9<<20 || u != 0 {
		t.Errorf("app limits (blank falls back, off disables): %v %v", d, u)
	}
	os.WriteFile(path, []byte(`{"default": {"down": "lots"}}`), 0o644)
	if cfg, err = loadConfig(); err == nil || cfg.Default.Down != "2MB" {
		t.Errorf("bad rate should fall back to defaults with an error: %+v %v", cfg, err)
	}
}

func TestCommands(t *testing.T) {
	tempConfig(t)
	for _, args := range [][]string{
		{"exclude", "Dropbox", "Steam"}, {"include", "Steam"},
		{"limit", "Brave Browser", "8MB", "1MB"}, {"limit", "default", "3MB", "off"}, {"config"}, {"version"},
	} {
		if handled, err := runCommand(args); !handled || err != nil {
			t.Fatalf("%v: handled=%v err=%v", args, handled, err)
		}
	}
	cfg, _ := loadConfig()
	if !cfg.excluded("Dropbox") || cfg.excluded("Steam") {
		t.Errorf("exclude list: %v", cfg.Exclude)
	}
	if d, u := cfg.limitsFor("brave browser"); d != 8<<20 || u != 1<<20 {
		t.Errorf("app limit: %v %v", d, u)
	}
	if d, u := cfg.limitsFor("other"); d != 3<<20 || u != 0 {
		t.Errorf("default limit: %v %v", d, u)
	}
	if _, err := runCommand([]string{"limit", "X", "fast", "1MB"}); err == nil {
		t.Error("bad rate should be rejected")
	}
	if _, err := runCommand([]string{"frobnicate"}); err == nil {
		t.Error("unknown command should be rejected")
	}
	if handled, _ := runCommand([]string{"--once"}); handled {
		t.Error("flags belong to the live list")
	}
}

// feed drives the watcher with one app downloading at a steady rate.
func feed(w *watcher, name string, rate int64, from, seconds int, start time.Time) (fired []int) {
	key := rowKey{root: "/x/" + name, pid: 7}
	for s := from; s <= from+seconds; s += 3 {
		r := row{key: key, name: name, mine: true, pids: []int{7}, totalIn: rate * int64(s)}
		if a := w.check([]row{r}, start.Add(time.Duration(s)*time.Second)); a != nil {
			fired = append(fired, s)
			w.quiet(name, start.Add(time.Duration(s)*time.Second+10*time.Minute))
		}
	}
	return fired
}

func TestSpikeRules(t *testing.T) {
	start := time.Now()
	cfg := defaultConfig() // 2MB down, 15s window, 3s samples

	// over the limit: fires once the full window is covered, then stays quiet
	w := newWatcher(cfg)
	fired := feed(w, "Hog", 3<<20, 0, 60, start)
	if len(fired) != 1 || fired[0] < 13 || fired[0] > 18 {
		t.Errorf("should fire once after ~15s: %v", fired)
	}

	// under the limit never fires
	if fired := feed(newWatcher(cfg), "Calm", 1<<20, 0, 60, start); len(fired) != 0 {
		t.Errorf("under the limit fired: %v", fired)
	}

	// excluded never fires
	cfg.Exclude = []string{"hog"}
	if fired := feed(newWatcher(cfg), "Hog", 3<<20, 0, 60, start); len(fired) != 0 {
		t.Errorf("excluded app fired: %v", fired)
	}

	// a per-app limit overrides the default
	cfg = defaultConfig()
	cfg.Apps["Hog"] = appLimit{Down: "5MB"}
	if fired := feed(newWatcher(cfg), "Hog", 3<<20, 0, 60, start); len(fired) != 0 {
		t.Errorf("app with a higher limit fired: %v", fired)
	}

	// a short burst inside an otherwise quiet window: 12 MB in 3s is 0.8 MB/s over 15s
	w = newWatcher(defaultConfig())
	key := rowKey{root: "/x/burst", pid: 9}
	var total int64
	for s := 0; s <= 45; s += 3 {
		if s == 21 {
			total += 12 << 20
		}
		r := row{key: key, name: "Burst", pids: []int{9}, totalIn: total}
		if a := w.check([]row{r}, start.Add(time.Duration(s)*time.Second)); a != nil {
			t.Errorf("a page-load sized burst fired at %ds", s)
		}
	}

	// upload has its own, lower limit
	w = newWatcher(defaultConfig())
	key = rowKey{root: "/x/up", pid: 3}
	var got *alert
	for s := 0; s <= 30; s += 3 {
		r := row{key: key, name: "Uploader", pids: []int{3}, totalOut: int64(s) * (700 << 10)}
		if a := w.check([]row{r}, start.Add(time.Duration(s)*time.Second)); a != nil && got == nil {
			got = a
		}
	}
	if got == nil || got.avgOut < 600<<10 {
		t.Fatalf("700 KB/s upload should fire: %+v", got)
	}
	msg := got.message()
	if !strings.Contains(msg, "Uploader is using a lot of internet") || !strings.Contains(msg, "500.0 KB/s up") ||
		!strings.Contains(msg, "sudo netkill") {
		t.Errorf("message for a system process: %q", msg)
	}

	// a process that vanishes is forgotten
	w.check(nil, start.Add(time.Hour))
	if len(w.hist) != 0 {
		t.Errorf("history not pruned: %v", w.hist)
	}
}

func TestParseAnswer(t *testing.T) {
	cases := map[string]answer{
		"button returned:Kill, gave up:false\n":    ansKill,
		"button returned:Exclude, gave up:false\n": ansExclude,
		"button returned:Ignore, gave up:false\n":  ansIgnore,
		"button returned:, gave up:true\n":         ansIgnore,
		"":                                         ansIgnore,
	}
	for out, want := range cases {
		if got := parseAnswer(out); got != want {
			t.Errorf("parseAnswer(%q) = %v, want %v", out, got, want)
		}
	}
}

func startSleep(t *testing.T) (*exec.Cmd, row) {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	time.Sleep(200 * time.Millisecond)
	return cmd, row{key: rowKey{root: "/bin/sleep", pid: cmd.Process.Pid}, name: "sleep",
		mine: true, pids: []int{cmd.Process.Pid}}
}

func TestHandleAlertAnswers(t *testing.T) {
	tempConfig(t)
	reply := func(ans answer) func(string, bool, int) (answer, error) {
		return func(msg string, canKill bool, _ int) (answer, error) {
			if !canKill || !strings.Contains(msg, "sleep is using a lot of internet") {
				t.Errorf("popup: canKill=%v msg=%q", canKill, msg)
			}
			return ans, nil
		}
	}

	// Ignore and Exclude must leave the process alone
	cmd, r := startSleep(t)
	if res := handleAlert(alert{row: r}, reply(ansIgnore)); res.text != "ignored sleep" {
		t.Errorf("ignore: %q", res.text)
	}
	if res := handleAlert(alert{row: r}, reply(ansExclude)); res.text != "excluded sleep from alerts" {
		t.Errorf("exclude: %q", res.text)
	}
	if cfg, _ := loadConfig(); !cfg.excluded("sleep") {
		t.Error("Exclude should be saved to the settings file")
	}
	procs, _ := readProcs()
	if len(members(r.key, procs)) != 1 {
		t.Fatal("process should still be alive after Ignore and Exclude")
	}

	// Kill ends it
	res := handleAlert(alert{row: r}, reply(ansKill))
	if res.text != "killed sleep (1 process)" {
		t.Errorf("kill: %q", res.text)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("process survived Kill")
	}
}

// The real popup, only on request: NETKILL_GUI_TEST=1 go test -run Popup
func TestPopupOnScreen(t *testing.T) {
	if os.Getenv("NETKILL_GUI_TEST") == "" {
		t.Skip("set NETKILL_GUI_TEST=1 to show a real popup for 3 seconds")
	}
	a := alert{row: row{name: "Example App", mine: true, pids: []int{1, 2}}, avgIn: 6 << 20,
		limIn: 2 << 20, limOut: 500 << 10, windowSeconds: 15, cooldownMinute: 10}
	ans, err := askDialog("THIS IS ONLY A TEST - it closes by itself.\n\n"+a.message(), true, 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("answer: %v (0 = ignore or timeout, 1 = kill, 2 = exclude)", ans)
}
