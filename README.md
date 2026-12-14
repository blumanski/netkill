# netkill

See which apps are using your internet connection on a Mac, and stop the ones
that are slowing it down.

- **Live list** in the terminal: every app with its current download and
  upload speed, sorted by the heaviest first, with a kill button on each row.
- **Background alerts**: an optional watcher that shows a popup with
  **Kill / Exclude / Ignore** when an app stays above a speed limit.

A single small binary with no dependencies. No root needed, no kernel
extension, nothing leaves your Mac.

[![Support me on Ko-fi](https://ko-fi.com/img/githubbutton_sm.svg)](https://ko-fi.com/ollisblitz)

## Install

```bash
brew install blumanski/tap/netkill
```

Or build it yourself (needs Go 1.22 or newer):

```bash
git clone https://github.com/blumanski/netkill.git
cd netkill
go build -o ~/.local/bin/netkill .
```

macOS only. It reads its numbers from the `nettop` tool that ships with macOS.

## Use

| Command | What it does |
|---|---|
| `netkill` | Live list of apps by network speed |
| `netkill --once` | Print one snapshot and exit |
| `sudo netkill` | Live list that can also kill system processes |

Keys in the live list:

| Key | What it does |
|---|---|
| Up / Down | Select a row (the mouse works too) |
| `k` | Kill the selected app, then `y` to quit it, `f` to force kill, `n` to cancel |
| `x` | Turn background alerts off or on for the selected app |
| `s` | Switch sorting between current speed and total used |
| `a` | Show or hide idle apps |
| `q` | Quit |

Everything inside one `.app` bundle is one row, so killing a browser takes its
helper processes with it. Nothing is ever killed without a confirmation.

## Background alerts

| Command | What it does |
|---|---|
| `netkill watch start` | Run the watcher now and at every login |
| `netkill watch stop` | Stop it and remove it from login |
| `netkill watch status` | Show whether it is running and its recent alerts |
| `netkill watch test` | Show a sample popup (kills nothing) |
| `netkill watch` | Run the watcher in the current terminal |

The watcher alerts when an app averages more than its limit for 15 seconds.
The defaults are 2 MB/s down or 500 KB/s up. After **Ignore** it stays quiet
about that app for 10 minutes.

| Command | What it does |
|---|---|
| `netkill exclude NAME` | Never alert for this app |
| `netkill include NAME` | Alert for it again |
| `netkill limit NAME DOWN UP` | Per-app limit, e.g. `netkill limit "Brave Browser" 8MB 1MB` |
| `netkill limit default DOWN UP` | Limit for everything else (`off` means no limit) |
| `netkill config` | Show the settings file |

Settings live in `~/.config/netkill/config.json` (readable only by you) and
are picked up without a restart. The watcher runs as a login agent for your own user, not as root, and
logs to `~/Library/Logs/netkill.log`. It costs about 1% of one CPU core.

## Limits

- Speeds are sampled every few seconds, so a connection that opens and closes
  between two samples is undercounted.
- It measures bandwidth. It is not a firewall and does not tell you whether a
  connection is wanted; for that, use a tool such as LuLu or Little Snitch.
- Killing a process owned by the system needs `sudo netkill`.
- Just before a kill, netkill re-reads the process list and only signals
  processes that still have the same PID and the same program path (or belong
  to the same app). In the instant between that check and the signal, macOS
  could in theory hand the PID to a different program; this cannot be ruled
  out by any tool that kills by PID.

## License

MIT, see [LICENSE](LICENSE).
