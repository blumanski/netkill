// Background watcher: samples like the interactive list, and pops up a
// Kill / Exclude / Ignore dialog when an app stays over its limit.
//
// It runs as a per-user LaunchAgent, not as root: watching needs no
// privileges, and a dialog can only be shown from the user's login session.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ----------------------------------------------------------------- config

type appLimit struct {
	Down string `json:"down"`
	Up   string `json:"up"`
}

type config struct {
	IntervalSeconds float64             `json:"interval_seconds"`
	SustainSeconds  float64             `json:"sustain_seconds"`
	CooldownMinutes float64             `json:"cooldown_minutes"`
	PopupSeconds    int                 `json:"popup_seconds"`
	Default         appLimit            `json:"default"`
	Apps            map[string]appLimit `json:"apps"`
	Exclude         []string            `json:"exclude"`
}

func defaultConfig() config {
	return config{
		IntervalSeconds: 3,
		SustainSeconds:  15,
		CooldownMinutes: 10,
		PopupSeconds:    60,
		Default:         appLimit{Down: "2MB", Up: "500KB"},
		Apps:            map[string]appLimit{},
		Exclude:         []string{},
	}
}

func configPath() string {
	if p := os.Getenv("NETKILL_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "netkill", "config.json")
}

// parseRate reads "500KB", "2MB", "1.5 mb/s" into bytes per second.
// "off", "none" and "0" mean no limit.
func parseRate(s string) (float64, error) {
	t := strings.TrimSpace(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "/s"))
	switch t {
	case "", "off", "none", "0":
		return 0, nil
	}
	i := 0
	for i < len(t) && (t[i] == '.' || (t[i] >= '0' && t[i] <= '9')) {
		i++
	}
	mult := map[string]float64{"": 1, "b": 1, "k": 1 << 10, "kb": 1 << 10,
		"m": 1 << 20, "mb": 1 << 20, "g": 1 << 30, "gb": 1 << 30}
	n, err := strconv.ParseFloat(t[:i], 64)
	m, ok := mult[strings.TrimSpace(t[i:])]
	if err != nil || !ok {
		return 0, fmt.Errorf("cannot read the rate %q (use for example 500KB, 2MB or off)", s)
	}
	return n * m, nil
}

func (c *config) validate() error {
	limits := []appLimit{c.Default}
	for _, l := range c.Apps {
		limits = append(limits, l)
	}
	for _, l := range limits {
		for _, s := range []string{l.Down, l.Up} {
			if _, err := parseRate(s); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *config) normalize() {
	if c.IntervalSeconds < 1 {
		c.IntervalSeconds = 1
	}
	if c.SustainSeconds < c.IntervalSeconds {
		c.SustainSeconds = c.IntervalSeconds
	}
	if c.CooldownMinutes < 0 {
		c.CooldownMinutes = 0
	}
	if c.PopupSeconds < 2 {
		c.PopupSeconds = 2
	}
	if c.Apps == nil {
		c.Apps = map[string]appLimit{}
	}
	if c.Exclude == nil {
		c.Exclude = []string{}
	}
}

// loadConfig returns the saved settings on top of the defaults. On any
// problem it returns the defaults together with the error.
func loadConfig() (config, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(configPath())
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err == nil {
		if err = json.Unmarshal(data, &cfg); err == nil {
			err = cfg.validate()
		}
	}
	if err != nil {
		return defaultConfig(), fmt.Errorf("%s: %w", configPath(), err)
	}
	cfg.normalize()
	return cfg, nil
}

func saveConfig(cfg config) error {
	cfg.normalize()
	sort.Strings(cfg.Exclude)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	path := configPath()
	// Private to the user: the file says which apps are watched and which are not.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil { // WriteFile keeps the mode of a leftover tmp file
		return err
	}
	return os.Rename(tmp, path)
}

func (c *config) excluded(name string) bool {
	for _, e := range c.Exclude {
		if strings.EqualFold(e, name) {
			return true
		}
	}
	return false
}

// limitsFor returns the limits in bytes per second (0 = no limit). An app
// entry overrides the default per direction; a blank value falls back to it.
func (c *config) limitsFor(name string) (down, up float64) {
	down, _ = parseRate(c.Default.Down)
	up, _ = parseRate(c.Default.Up)
	for k, l := range c.Apps {
		if strings.EqualFold(k, name) {
			if strings.TrimSpace(l.Down) != "" {
				down, _ = parseRate(l.Down)
			}
			if strings.TrimSpace(l.Up) != "" {
				up, _ = parseRate(l.Up)
			}
		}
	}
	return down, up
}

// setExcluded adds or removes an app from the exclude list on disk.
func setExcluded(name string, on bool) (changed bool, err error) {
	cfg, err := loadConfig()
	if err != nil {
		return false, err
	}
	kept := cfg.Exclude[:0:0]
	for _, e := range cfg.Exclude {
		if !strings.EqualFold(e, name) {
			kept = append(kept, e)
		}
	}
	was := len(kept) != len(cfg.Exclude)
	if on {
		kept = append(kept, name)
	}
	if was == on {
		return false, nil
	}
	cfg.Exclude = kept
	return true, saveConfig(cfg)
}

// mutedNames is the exclude list as a lower-cased set, for the list view.
func mutedNames() map[string]bool {
	cfg, _ := loadConfig()
	muted := map[string]bool{}
	for _, e := range cfg.Exclude {
		muted[strings.ToLower(e)] = true
	}
	return muted
}

func showRate(n float64) string {
	if n <= 0 {
		return "no limit"
	}
	return human(n) + "/s"
}

// ---------------------------------------------------------------- watcher

type point struct {
	t       time.Time
	in, out int64
}

type alert struct {
	row            row
	avgIn, avgOut  float64
	limIn, limOut  float64
	windowSeconds  float64
	popupSeconds   int
	cooldownMinute float64
}

type watcher struct {
	cfg        config
	cfgMod     time.Time
	hist       map[rowKey][]point
	quietUntil map[string]time.Time // lower-cased app name
	lastT      time.Time
	busy       bool // a popup is open
}

func newWatcher(cfg config) *watcher {
	return &watcher{cfg: cfg, hist: map[rowKey][]point{}, quietUntil: map[string]time.Time{}}
}

// check records one sample per row and returns the worst offender: the app
// whose average over the last SustainSeconds is furthest over its limit.
// Averaging over a window means a page load does not fire, but a large burst
// or a steady stream does.
func (w *watcher) check(rows []row, now time.Time) *alert {
	sustain := time.Duration(w.cfg.SustainSeconds * float64(time.Second))
	seen := map[rowKey]bool{}
	var best *alert
	bestScore := 1.0
	for i := range rows {
		r := &rows[i]
		seen[r.key] = true
		pts, known := w.hist[r.key]
		if !known && !w.lastT.IsZero() {
			// first seen now: everything it has used happened since the last sample
			pts = append(pts, point{w.lastT, 0, 0})
		}
		pts = append(pts, point{now, r.totalIn, r.totalOut})
		for len(pts) > 2 && now.Sub(pts[1].t) >= sustain {
			pts = pts[1:]
		}
		w.hist[r.key] = pts

		first := pts[0]
		span := now.Sub(first.t)
		if span < sustain*9/10 {
			continue
		}
		if w.cfg.excluded(r.name) || now.Before(w.quietUntil[strings.ToLower(r.name)]) {
			continue
		}
		avgIn := float64(r.totalIn-first.in) / span.Seconds()
		avgOut := float64(r.totalOut-first.out) / span.Seconds()
		limIn, limOut := w.cfg.limitsFor(r.name)
		score := 0.0
		if limIn > 0 {
			score = avgIn / limIn
		}
		if limOut > 0 && avgOut/limOut > score {
			score = avgOut / limOut
		}
		if score > bestScore {
			bestScore = score
			best = &alert{row: *r, avgIn: avgIn, avgOut: avgOut, limIn: limIn, limOut: limOut,
				windowSeconds: span.Seconds(), popupSeconds: w.cfg.PopupSeconds,
				cooldownMinute: w.cfg.CooldownMinutes}
		}
	}
	for key := range w.hist {
		if !seen[key] {
			delete(w.hist, key)
		}
	}
	w.lastT = now
	return best
}

func (w *watcher) quiet(name string, until time.Time) {
	w.quietUntil[strings.ToLower(name)] = until
}

func (w *watcher) reloadConfig() {
	info, err := os.Stat(configPath())
	if err != nil {
		if !w.cfgMod.IsZero() { // the file was removed: back to the defaults
			w.cfgMod, w.cfg = time.Time{}, defaultConfig()
			log.Printf("settings file is gone, using the defaults")
		}
		return
	}
	if info.ModTime().Equal(w.cfgMod) {
		return
	}
	w.cfgMod = info.ModTime()
	cfg, err := loadConfig()
	if err != nil {
		log.Printf("config problem, keeping the previous settings: %v", err)
		return
	}
	w.cfg = cfg
	log.Printf("settings: default %s down / %s up, averaged over %gs, %d app limits, %d excluded",
		showRate(mustRate(cfg.Default.Down)), showRate(mustRate(cfg.Default.Up)),
		cfg.SustainSeconds, len(cfg.Apps), len(cfg.Exclude))
}

func mustRate(s string) float64 {
	n, _ := parseRate(s)
	return n
}

func (a *alert) message() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s is using a lot of internet.\n\n", a.row.name)
	fmt.Fprintf(&b, "Down %s, up %s, averaged over the last %.0f seconds.\n",
		speed(a.avgIn), speed(a.avgOut), a.windowSeconds)
	fmt.Fprintf(&b, "Its limit is %s down, %s up.\n\n", showRate(a.limIn), showRate(a.limOut))
	if a.row.mine {
		fmt.Fprintf(&b, "Kill quits it now (%s). ", plural(len(a.row.pids)))
	} else {
		b.WriteString("This is a system process, so it can only be killed with: sudo netkill\n\n")
	}
	fmt.Fprintf(&b, "Exclude stops alerts for it. Ignore asks again in %.0f minutes.", a.cooldownMinute)
	return b.String()
}

type answer int

const (
	ansIgnore answer = iota
	ansKill
	ansExclude
)

func parseAnswer(out string) answer {
	switch {
	case strings.Contains(out, "gave up:true"):
		return ansIgnore
	case strings.Contains(out, "button returned:Kill"):
		return ansKill
	case strings.Contains(out, "button returned:Exclude"):
		return ansExclude
	}
	return ansIgnore
}

// askDialog shows the popup and waits for a click. The text is passed as an
// argument, never spliced into the script, so app names cannot break it.
// Ignore is the default button, so pressing Return never kills anything.
func askDialog(message string, canKill bool, seconds int) (answer, error) {
	buttons := `{"Exclude", "Ignore", "Kill"}`
	if !canKill {
		buttons = `{"Exclude", "Ignore"}`
	}
	show := fmt.Sprintf(`display dialog (item 1 of argv) with title "netkill" buttons %s `+
		`default button "Ignore" with icon caution giving up after %d`, buttons, seconds)
	out, err := exec.Command("/usr/bin/osascript",
		"-e", "on run argv", "-e", "tell me to activate", "-e", show, "-e", "end run",
		message).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return ansIgnore, fmt.Errorf("popup failed: %s", strings.TrimSpace(string(exit.Stderr)))
		}
		return ansIgnore, err
	}
	return parseAnswer(string(out)), nil
}

// killHard asks every process of a row to quit, then force kills whatever is
// still alive after a three second grace period.
func killHard(r *row) (sent, denied int) {
	sent, denied = killRow(r, syscall.SIGTERM)
	for i := 0; i < 10; i++ {
		time.Sleep(300 * time.Millisecond)
		procs, err := readProcs()
		if err != nil {
			return sent, denied
		}
		if len(members(r.key, procs)) <= denied {
			return sent, denied
		}
	}
	killRow(r, syscall.SIGKILL)
	return sent, denied
}

type outcome struct {
	name string
	text string
}

// handleAlert shows the popup and carries out the answer.
func handleAlert(a alert, ask func(string, bool, int) (answer, error)) outcome {
	ans, err := ask(a.message(), a.row.mine, a.popupSeconds)
	switch {
	case err != nil:
		return outcome{a.row.name, err.Error()}
	case ans == ansKill:
		sent, denied := killHard(&a.row)
		text := fmt.Sprintf("killed %s (%s)", a.row.name, plural(sent))
		if denied > 0 {
			text += fmt.Sprintf(", %s need sudo", plural(denied))
		}
		return outcome{a.row.name, text}
	case ans == ansExclude:
		if _, err := setExcluded(a.row.name, true); err != nil {
			return outcome{a.row.name, "could not exclude " + a.row.name + ": " + err.Error()}
		}
		return outcome{a.row.name, "excluded " + a.row.name + " from alerts"}
	}
	return outcome{a.row.name, "ignored " + a.row.name}
}

func runWatch() error {
	log.SetFlags(log.Ldate | log.Ltime)
	log.SetOutput(os.Stdout)
	cfg, err := loadConfig()
	if err != nil {
		log.Printf("config problem, using the defaults: %v", err)
	}
	w := newWatcher(cfg)
	mon := newMonitor(0)
	results := make(chan outcome, 1)
	lastErr := ""
	log.Printf("netkill watch started (pid %d), settings in %s", os.Getpid(), configPath())
	for {
		w.reloadConfig()
		if err := mon.step(); err != nil {
			if err.Error() != lastErr {
				lastErr = err.Error()
				log.Printf("sampling failed: %v", err)
			}
		} else {
			lastErr = ""
			now := time.Now()
			if a := w.check(mon.snapshot("speed", true), now); a != nil && !w.busy {
				w.busy = true
				cooldown := time.Duration(w.cfg.CooldownMinutes * float64(time.Minute))
				w.quiet(a.row.name, now.Add(cooldown+time.Duration(a.popupSeconds)*time.Second))
				log.Printf("alert: %s down %s up %s over %.0fs (limit %s / %s)", a.row.name,
					speed(a.avgIn), speed(a.avgOut), a.windowSeconds, showRate(a.limIn), showRate(a.limOut))
				go func(a alert) { results <- handleAlert(a, askDialog) }(*a)
			}
		}
		next := time.After(time.Duration(w.cfg.IntervalSeconds * float64(time.Second)))
	wait:
		for {
			select {
			case res := <-results:
				w.busy = false
				w.quiet(res.name, time.Now().Add(time.Duration(w.cfg.CooldownMinutes*float64(time.Minute))))
				log.Printf("answer: %s", res.text)
			case <-next:
				break wait
			}
		}
	}
}

// ------------------------------------------------------------ login agent

const agentLabel = "local.netkill.watch"

func agentPaths() (plist, logFile string) {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", agentLabel+".plist"),
		filepath.Join(home, "Library", "Logs", "netkill.log")
}

func agentPlist(exe, logFile string) string {
	esc := html.EscapeString
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>` + agentLabel + `</string>
	<key>ProgramArguments</key>
	<array><string>` + esc(exe) + `</string><string>watch</string></array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>ProcessType</key><string>Background</string>
	<key>StandardOutPath</key><string>` + esc(logFile) + `</string>
	<key>StandardErrorPath</key><string>` + esc(logFile) + `</string>
</dict>
</plist>
`
}

func launchctl(args ...string) (string, error) {
	out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func guiDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func notRoot() error {
	if os.Geteuid() == 0 {
		return errors.New("run this without sudo: the popups have to come from your own login session")
	}
	return nil
}

// stableExe is the path the login agent should run. Symlinks are resolved,
// except that a Homebrew install (PREFIX/Cellar/NAME/VERSION/...) is named
// through PREFIX/opt/NAME, which keeps pointing at the current version after
// an upgrade.
func stableExe(exe string) string {
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return exe
	}
	const cellar = "/Cellar/"
	if i := strings.Index(resolved, cellar); i >= 0 {
		// parts: NAME, VERSION, path inside the version folder
		if parts := strings.SplitN(resolved[i+len(cellar):], "/", 3); len(parts) == 3 {
			opt := filepath.Join(resolved[:i], "opt", parts[0], parts[2])
			if other, err := filepath.EvalSymlinks(opt); err == nil && other == resolved {
				return opt
			}
		}
	}
	return resolved
}

// watchStart installs the login agent and (re)starts it.
func watchStart() error {
	if err := notRoot(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe = stableExe(exe)
	if _, err := os.Stat(configPath()); errors.Is(err, os.ErrNotExist) {
		if err := saveConfig(defaultConfig()); err != nil {
			return err
		}
	}
	plist, logFile := agentPaths()
	for _, dir := range []string{filepath.Dir(plist), filepath.Dir(logFile)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(plist, []byte(agentPlist(exe, logFile)), 0o644); err != nil {
		return err
	}
	launchctl("bootout", guiDomain()+"/"+agentLabel) // stop a previous copy, if any
	var out string
	for try := 0; try < 15; try++ {
		if out, err = launchctl("bootstrap", guiDomain(), plist); err == nil {
			fmt.Println("netkill watch is running and will start again at every login.")
			fmt.Println("settings:", configPath())
			fmt.Println("log:     ", logFile)
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("could not start the login agent: %s", out)
}

func watchStop() error {
	if err := notRoot(); err != nil {
		return err
	}
	plist, _ := agentPaths()
	launchctl("bootout", guiDomain()+"/"+agentLabel)
	if err := os.Remove(plist); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Println("netkill watch is stopped and will not start at login.")
	return nil
}

func watchStatus() error {
	plist, logFile := agentPaths()
	out, err := launchctl("print", guiDomain()+"/"+agentLabel)
	switch {
	case err != nil:
		fmt.Println("netkill watch is not running. Start it with: netkill watch start")
	case strings.Contains(out, "state = running"):
		pid := ""
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) == 3 && f[0] == "pid" {
				pid = " (pid " + f[2] + ")"
			}
		}
		fmt.Println("netkill watch is running" + pid + ".")
	default:
		fmt.Println("netkill watch is installed but not running right now.")
	}
	if _, err := os.Stat(plist); err == nil {
		fmt.Println("starts at login: yes")
	} else {
		fmt.Println("starts at login: no")
	}
	fmt.Println("settings:", configPath())
	fmt.Println("log:     ", logFile)
	if data, err := os.ReadFile(logFile); err == nil {
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) > 8 {
			lines = lines[len(lines)-8:]
		}
		fmt.Println("\nlast log lines:")
		for _, l := range lines {
			fmt.Println("  " + l)
		}
	}
	return nil
}

// watchTest shows a sample popup. Nothing is killed or excluded.
func watchTest() error {
	cfg, _ := loadConfig()
	limIn, limOut := cfg.limitsFor("Example App")
	a := alert{row: row{name: "Example App", mine: true, pids: []int{0, 0, 0}},
		avgIn: 6.6 * (1 << 20), avgOut: 40 << 10, limIn: limIn, limOut: limOut,
		windowSeconds: cfg.SustainSeconds, cooldownMinute: cfg.CooldownMinutes}
	ans, err := askDialog("THIS IS ONLY A TEST - nothing will be killed.\n\n"+a.message(), true, cfg.PopupSeconds)
	if err != nil {
		return err
	}
	fmt.Println("you chose:", [...]string{"Ignore (or no answer)", "Kill", "Exclude"}[ans])
	return nil
}

// ---------------------------------------------------------------- commands

const usageText = `netkill - show which apps are using your internet, and kill them.

  netkill                       live list (k kill, x mute alerts, q quit)
  netkill --once                print one snapshot and exit
  sudo netkill                  live list that can also kill system processes

background alerts:
  netkill watch start           run the watcher now and at every login
  netkill watch stop            stop it and remove it from login
  netkill watch status          is it running, and what did it do lately
  netkill watch test            show a sample popup (kills nothing)
  netkill watch                 run the watcher in this terminal

alert settings:
  netkill exclude NAME...       never alert for these apps
  netkill include NAME...       alert for them again
  netkill limit NAME DOWN UP    per-app limit, e.g. netkill limit "Brave Browser" 8MB 1MB
  netkill limit default DOWN UP limit for everything else (use off for no limit)
  netkill config                show the settings file

  netkill version               print the version
`

// version is set at build time: go build -ldflags "-X main.version=1.2.3"
var version = "dev"

// runCommand handles the subcommands. handled is false for the live list.
func runCommand(args []string) (handled bool, err error) {
	rest := args[1:]
	switch args[0] {
	case "help", "-h", "--help", "-help":
		fmt.Print(usageText)
		return true, nil
	case "version", "--version", "-version":
		fmt.Println("netkill", version)
		return true, nil
	case "watch":
		sub := ""
		if len(rest) > 0 {
			sub = rest[0]
		}
		switch sub {
		case "":
			return true, runWatch()
		case "start", "restart":
			return true, watchStart()
		case "stop":
			return true, watchStop()
		case "status":
			return true, watchStatus()
		case "test":
			return true, watchTest()
		}
		return true, fmt.Errorf("unknown: netkill watch %s (try netkill help)", sub)
	case "exclude", "include":
		if len(rest) == 0 {
			return true, fmt.Errorf("which app? e.g. netkill %s \"Brave Browser\"", args[0])
		}
		for _, name := range rest {
			changed, err := setExcluded(name, args[0] == "exclude")
			if err != nil {
				return true, err
			}
			switch {
			case !changed:
				fmt.Printf("%s: no change\n", name)
			case args[0] == "exclude":
				fmt.Printf("%s: excluded from alerts\n", name)
			default:
				fmt.Printf("%s: alerts are back on\n", name)
			}
		}
		return true, nil
	case "limit":
		if len(rest) != 3 {
			return true, errors.New(`usage: netkill limit NAME DOWN UP   e.g. netkill limit "Brave Browser" 8MB 1MB`)
		}
		for _, s := range rest[1:] {
			if _, err := parseRate(s); err != nil {
				return true, err
			}
		}
		cfg, err := loadConfig()
		if err != nil {
			return true, err
		}
		if strings.EqualFold(rest[0], "default") {
			cfg.Default = appLimit{rest[1], rest[2]}
		} else {
			for k := range cfg.Apps {
				if strings.EqualFold(k, rest[0]) {
					delete(cfg.Apps, k)
				}
			}
			cfg.Apps[rest[0]] = appLimit{rest[1], rest[2]}
		}
		if err := saveConfig(cfg); err != nil {
			return true, err
		}
		fmt.Printf("%s: alert above %s down or %s up\n", rest[0],
			showRate(mustRate(rest[1])), showRate(mustRate(rest[2])))
		return true, nil
	case "config":
		cfg, err := loadConfig()
		if err != nil {
			return true, err
		}
		cfg.normalize()
		data, _ := json.MarshalIndent(cfg, "", "  ")
		fmt.Printf("%s\n%s\n", configPath(), data)
		return true, nil
	}
	if !strings.HasPrefix(args[0], "-") {
		return true, fmt.Errorf("unknown command %q (try netkill help)", args[0])
	}
	return false, nil
}
