# warren

[![ci](https://github.com/treyperrone/warren/actions/workflows/ci.yml/badge.svg)](https://github.com/treyperrone/warren/actions/workflows/ci.yml)
[![codeql](https://github.com/treyperrone/warren/actions/workflows/codeql.yml/badge.svg)](https://github.com/treyperrone/warren/actions/workflows/codeql.yml)

A single Go binary for browsing AWS accounts/roles via IAM Identity Center (SSO)
and opening SSM sessions — interactive shells, SSH tunnels, or RDP tunnels —
without needing the `aws` CLI, `session-manager-plugin` installed separately,
`fzf`, or `jq`.

## Install

### macOS or Linux — Homebrew

```sh
brew tap treyperrone/tap
brew install --cask warren
```

That's it — run `warren`. (First tap on Homebrew 6.0+ also asks you to `brew trust treyperrone/tap`, since a third-party tap runs its own code on your machine. Later, `brew upgrade warren`.) warren ships as a cask, which strips the quarantine flag on install, so macOS does not prompt on first run. If `brew` reports the cask fails to load, run `brew update` first: the cask uses Homebrew's newer `postflight_steps`.

### Windows

No package manager yet — grab the prebuilt `.zip` below.

### Prebuilt binary — macOS, Linux, or Windows

Grab the archive for your platform from the [Releases](https://github.com/treyperrone/warren/releases) page — `warren_<version>_<os>_<arch>.tar.gz`, or `.zip` on Windows — and unpack the `warren` binary onto your `PATH`:

```sh
tar xzf warren_*_darwin_arm64.tar.gz
sudo mv warren /usr/local/bin/        # or anywhere on PATH
```

`checksums.txt` in the same release verifies the download (`sha256sum -c checksums.txt`). If you download through a browser on macOS, Gatekeeper quarantines the file — clear it with `xattr -d com.apple.quarantine warren`. A `curl`/`scp` transfer or a Homebrew install never sets that attribute.

### From source — any platform

```sh
go install github.com/treyperrone/warren@latest
```

`go install` drops the binary in `$(go env GOPATH)/bin` (usually `~/go/bin`), which is not on `PATH` by default — so `warren` right after installing gives `command not found`. Run it once as `~/go/bin/warren` and it prints the exact line to add for your shell, then stops mentioning it once the directory is on `PATH`.

## Why "warren"

> **warren** *(n.)* — a network of burrows and connecting passages, with many entrances and no obvious front door. From Anglo-French *warenne*, an enclosed ground where animals were kept.

Which is the job. SSM reaches an instance with **no public IP, no bastion host, and no inbound port open** — you arrive from inside rather than at the perimeter. And there is rarely just one way in or one place to go: fifty accounts, each with its own instances, shells, and tunnels, all reachable without keeping long-lived credentials for any of them.

## Features

- AWS IAM Identity Center (SSO) auth via direct SDK calls — no CLI wrapper
- bubbletea TUI (alt-screen, no terminal ghosting) for picking account → role → instance
- Shell sessions (foreground), SSH tunnels, and RDP tunnels (backgrounded)
- SSH over SSM with **EC2 Instance Connect** and a one-time key, for roles that allow `AWS-StartSSHSession` but not port forwarding — `ssh`, `scp`, `rsync` and VS Code Remote-SSH work through `warren ssh-proxy`
- `warren ssm-shell <id>` for a session on one instance, so several can run at once in your own tmux windows or terminals
- Hand the account and role you pick to any command — `warren exec`, `warren shell`, or from the TUI
- A guided builder for read-only AWS CLI commands, with the command always on screen and editable
- Fuzzy search across everything on the row, including **any EC2 tag**
- Credentials renewed in the background while the TUI is open; browser sign-in only when unavoidable
- Sign-in opens in the browser **and profile** you choose — Chrome, Edge, Brave, Firefox, Safari — or in no browser at all, showing the device code to open anywhere
- Active tunnels persisted to `~/.warren_sessions.json` and managed from the TUI
- `session-manager-plugin` embedded so there is nothing else to install — macOS (amd64/arm64), Linux (amd64/arm64), Windows (amd64)

Each build embeds only its own platform's plugin. A Go binary targets one platform anyway, so carrying the others added ~31MB per build for code it could never execute. Linux **arm64** is included, so Graviton instances and 64-bit Raspberry Pi OS work — note that 32-bit Pi OS (`armhf`) is a different architecture with no plugin published, and warren says so rather than handing over the wrong binary.

### The embedded plugin

The `session-manager-plugin` warren embeds is **built from AWS's source** at a pinned release tag, not copied from the binaries AWS distributes. Its source is Apache-2.0, which permits redistribution; AWS's prebuilt binaries are a separate artefact whose terms are less clear (Homebrew ships it as a cask that downloads from AWS rather than rehosting it). Embedding is what makes warren work in airgapped environments, so building the source is how it does that on solid footing.

Which version is recorded in `internal/plugin/version.txt` and printed by `warren version`. Rebuild it yourself with:

```sh
./scripts/build-plugin.sh 1.2.835.0
```

A scheduled workflow watches for new plugin releases and opens a PR rebuilding from the new tag, so "embedded" does not quietly become "frozen".

## Usage

```sh
warren                     # launch the interactive picker
warren exec -- <cmd>       # pick an account and role, then run <cmd> with its credentials
warren shell [favorite]    # pick an account and role — or name a favorite — then open a shell
warren exec <fav> -- <cmd> # run <cmd> as a favorited account+role, no picker
warren ssm-shell <target>       # pick an account and role, then open an SSM shell on <target>
warren ssm-shell <fav> <target> # open an SSM shell on <target> as a favorited account+role, no picker
warren login [identity]    # sign in without the TUI: device-code by default (URL + code + OSC 52 clipboard)
warren login --browser     # the only way login opens a browser: saved browser/profile, or a picker
warren login --code        # force device-code for this run even with a saved browser default
warren login --status      # report token liveness without signing in; exit 0 live, 1 not
warren creds ...           # credential_process provider — profiles that never go stale
warren setup               # add an [sso-session] block to ~/.aws/config
warren version             # print warren's version and the embedded plugin's
warren help                # print usage
```

Authentication comes from an `sso-session` block or a named profile in `~/.aws/config` (standard AWS SSO setup). The TUI walks you through picking an SSO session, account, role, target instance, and connection type.

### Credentials and renewal

There are two clocks, and it matters which is which:

| | SSO access token | role credentials |
|---|---|---|
| lifetime | your Identity Center session duration (often 8h) | ~1h, fixed by AWS |
| stored | `~/.aws/sso/cache/` | memory only |

Both are renewed automatically while the TUI is open. Role credentials are re-fetched about ten minutes before they expire, and the SSO token is renewed silently with its refresh token when needed — so a long session keeps working without interruption, and the header shows the time remaining.

The browser sign-in is only needed when silent renewal is impossible: nothing cached yet, an expired client registration, or a revoked refresh token. Background renewal never triggers it on its own — it reports `sign-in needed` in the header instead, because a device-code prompt from a background task would be painted behind the TUI while the tool appeared to hang.

### Where sign-in opens

When a sign-in is needed, warren shows the verification URL and the device code on screen and, out of the box, **asks where to open it**: a picker lists the detected browsers (and their profiles), plus the system default and a no-browser option. Choose **Just this once** to be asked again next time, **Always for ‹session›** to save the answer for that SSO session alone — work signs in through the work profile, personal through something else — or **Always, for every session** to save it globally. Everything here is about the TUI — `warren login` is device-code by default and consults these choices only with `--browser`. The same choice lives under **⚙ Browser for SSO sign-in** on the authentication screen, where a saved default can be changed or set back to *Ask at each sign-in*:

- **A specific browser and profile.** warren detects the browsers installed on the machine (Chrome, Edge, Brave, Chromium, Firefox, Safari) and lists each one's profiles — Chromium-family profiles from `Local State`, Firefox's from `profiles.ini` — so the sign-in lands in the work profile that is already signed in to Identity Center, not whichever profile happens to be frontmost. Safari has no command-line profile selection, so it opens as-is.
- **No browser — device code only.** Nothing opens, ever; the URL and code stay on screen for you to open on any device. This is the right setting over SSH and on headless boxes, and warren also detects those cases on its own: inside an SSH session or on a Linux box with no display, it never launches a browser — and never shows the picker, since nothing it could choose would open. `WARREN_NO_BROWSER=1` forces the same behaviour for one run.

On the CLI the default is always a pure device-code sign-in: the URL and code print, the URL rides OSC 52 to your local clipboard, and no browser opens — saved overrides included, which stay the TUI's business (the output says when one is being skipped). A browser opens from `warren login` only with `--browser`, which uses your saved browser/profile when one exists and offers the picker otherwise. `--code` forces device-code for one run.

`warren login` covers named profiles too: an SSO-backed profile (modern `sso_session` or legacy inline `sso_start_url`) signs in through its underlying session, and a keys/assume-role profile — which has nothing to sign in to — has its credentials validated instead. The TUI does the same: selecting a profile whose SSO session has expired routes into the sign-in flow and then resolves the profile, rather than dead-ending on "login session has expired, please reauthenticate". An SSO session that expires **mid-use** — an API call or a tunnel that fails on a stale token after the laptop has slept — is handled the same way: warren runs the sign-in, rebuilds the same account-and-role credentials, and resumes what you were doing, instead of dropping you in the error view to navigate back by hand. Only a genuinely expired session triggers this; a plain permission error still surfaces as one.

Per-session overrides are keyed by the session's start URL, so they survive renaming the `[sso-session]` block, and each one is listed (and removable) on the same ⚙ screen. The choices are saved in `~/.warren_config.json` — warren's own file, following the same rule as everything else it owns: `~/.aws/config` is never written beyond the append-only session bootstrap.

Commands and shells started by warren do not get a frozen copy of the credentials. A parent process cannot reach into a child's environment, so instead of handing over keys, warren serves credentials from a loopback endpoint that the child reads through the standard AWS container-credential variables — and keeps refreshing what it serves. A shell left open past the hour keeps working rather than failing with `ExpiredToken`. The endpoint listens on `127.0.0.1` only and requires a per-run token, so nothing else on the machine can read from it.

Tunnels are the exception: they are started with the credentials as they stood at launch.

### S3 browsing — with drag-and-drop upload

**Browse S3 buckets** on the action screen lists what the role can see; Enter drills into folder-style levels (fully paginated, `/` fuzzy-searches like every list), Enter on an object downloads it to `~/Downloads` (never overwriting — collisions get ` (2)`-style names), and **⇪ Upload to this location** opens a path box that accepts a file **dragged onto the terminal window** — terminals paste a dropped file's path, warren cleans the quoting, and the transfer manager handles multipart for big files. Esc walks up one level at a time. Single files only by design; trees are `aws s3 sync` territory, one Build-screen away.

### Favorites

A 300-account Identity Center has maybe five destinations you actually live in. Star one with **☆ Add to favorites** on the action screen and it is pinned to the top of the picker — `★ Corp Lab / AdminRole` — where a single Enter goes straight to credentials, skipping the account and role screens (a cold token still runs the normal sign-in flow first).

Favorites can carry a whole **connection**, not just credentials: when a shell, SSH tunnel, or RDP tunnel starts, the tunnel manager offers **☆ Favorite this connection**. Selecting that pinned row later replays everything — sign-in if needed, role credentials, find the instance, start the tunnel. The instance is remembered by its **Name tag and re-resolved against what is running at launch**, never by instance id, so favorites survive ranges that rebuild their hosts; zero or ambiguous matches drop to the instance list with the reason shown. RDP tunnels also now **open your RDP client themselves** — `mstsc` on Windows, Windows App on macOS (via a generated `.rdp` file), `xfreerdp`/`remmina` on Linux when installed — with the old "point your client at localhost:PORT" line as the fallback when none is found. The connection is labelled with the instance's Name tag and the local port, so the client's window and bookmark read `web-01 (localhost-13389)` rather than `localhost-13389` — the name tells you which host, the port which tunnel. Clients open **in a window** by default (1600×1000, smart-sized so dragging the window rescales the desktop) rather than taking over the display; the **⚙ RDP sessions open in…** row on the method screen toggles that to full screen, stored as `rdp_screen` in `~/.warren_config.json`. The star also mints a CLI nickname (`corp-lab-adminrole`), so `warren exec corp-lab-adminrole -- aws s3 ls` and `warren shell corp-lab-adminrole` work with no picker and no saved AWS profile — children still read from the auto-renewing loopback endpoint, so nothing goes stale at the hour mark. Favorites live in `~/.warren_config.json`; unstar from the same action screen row. Past four bookmarks the method screen collapses them into a single **★ Favorites (N)** row — Enter, Enter still connects the first — leading to a dedicated screen that also carries the removal flow. Anywhere a favorite row renders, **x removes it** — the row says so. Picking RDP on a box that reports as Linux warns once on the row (and pauses a favorite replay); proceeding records that the box runs xrdp — keyed by account + Name tag, repave-proof — and the warning never returns for it.

Bad `[profile]` blocks can be removed without hand-editing: **✕ Remove an AWS profile** on the method screen previews the exact lines that would be deleted, takes a `.warren.bak` backup, and removes only that block — every other byte of `~/.aws/config` survives verbatim. This is one of two deliberate exceptions to warren's append-only rule, kept safe by being textual surgery rather than a parse-and-rewrite.

Retiring a whole SSO session — leaving an org, say — is the other: **✕ Remove an SSO session** on the method screen deletes the `[sso-session]` block, every `[profile]` that names it, and any favorite bookmarked through it, in one confirmed step. The preview names all of it (blocks and favorite nicknames) before anything is touched, and the same `.warren.bak` backup is taken first.

### Profiles that never go stale (`warren creds`)

For tools warren does not launch — a plain `aws` or Terraform run in another terminal — pick **Save as AWS profile** on the action screen after choosing an account and role. It appends a `[profile]` block to `~/.aws/config` whose `credential_process = warren creds …` makes every SDK and the aws CLI call warren on demand: each call vends fresh role credentials off the silently-renewed SSO token, so a one-hour org policy never strands a long task. No daemon, and no keys written to disk. When the Identity Center session itself has ended, the profile fails with a clear instruction (`run: warren login <session>`), never a hang — `warren creds` is strictly non-interactive because its caller is an SDK holding a pipe.

Sign-in output also reports lifetime as precisely as AWS allows: without a refresh token the access-token expiry **is** the hard ceiling and is printed as such; with one, the org's session ceiling is not disclosed by any API, so warren **learns** it — it records when you signed in, notices the moment silent renewal stops working, and from then on prints "org session hard-expires ~…" at sign-in and in `warren login --status`.

If no SSO session or profile is configured, warren offers to create one on startup. To add another later — a prod range alongside a lab one — either run `warren setup`, or pick **+ Add SSO session** on the authentication screen (press `esc` from the account list to get there).

`~/.aws/config` is only ever appended to, never rewritten: it is shared with the `aws` CLI, Terraform, and every SDK on the machine. A `config.warren.bak` copy is taken before each append.

The location follows the same rules the `aws` CLI uses — `AWS_CONFIG_FILE` if you set it, otherwise `~/.aws/config`, which on Windows means `%USERPROFILE%\.aws\config`. Sharing that path is what lets the SSO token cache be shared too, so signing in with one tool satisfies the other.

The running version is also shown in the TUI's header bar, next to the name.

### Keys

| key | does |
|---|---|
| `/` | search the current list — fuzzy, and matches everything shown, not just the name |
| `esc` | clear an active search; otherwise go back a screen |
| `enter` | select |
| `n` | new connection (main screen) |
| `p` | switch auth (main screen) |
| `m` | jump to the main screen (tunnel manager) — works on every screen |
| `r` | re-authenticate — shown on any list when the background renewal has given up on the SSO session |
| `?` | about — version, keys, and where to report a problem; works on every screen |
| `q` | quit — asks first; active tunnels keep running |
| `ctrl+c` | quit immediately, no confirmation |

`?` is advertised at the right-hand end of the banner, so you do not have to know it in advance. On a terminal too short to hold it, it scrolls with the arrow keys or the mouse wheel and always keeps the way out on screen. Note that scrolling your *terminal* back will not reveal it — warren runs in the alternate screen buffer, which has no scrollback, so the scrolling has to be warren's own. It shows the running warren and plugin versions plus your platform — exactly what a bug report needs — and it is reachable from wherever you happen to be rather than only from the main screen.

Search covers the description line as well as the title, so accounts match on **name or account ID**, and instances match on **name, instance ID, private IP, or instance type**. With 50 accounts on one permission set, typing the last four digits of an account ID is usually the fastest way in.

An active search is cleared when you select something, so it never carries over and filters the next screen.

Instances additionally match on **any tag**, as `key=value`. Tags aren't displayed — an instance can carry a dozen CloudFormation-managed tags, which would bury the ID and IP on the row — but they are all searchable, so `/globogym` finds every instance tagged for that client and `/env=staging` narrows to one environment. This costs no extra API call: `DescribeInstances` already returns every tag.

### Platform

Each instance row leads with its platform, so the list reads:

```
goad-dc01       [windows] i-029e7453d3a7fb42e  10.71.191.132  t3.medium
kali-01         [linux]   i-00e50be03fdd849cd  10.71.191.44   t3.small
```

The badge is fixed-width to keep the columns behind it aligned, and `/windows` narrows the list to
the hosts worth pointing an RDP client at. The longer `PlatformDetails` string — `Red Hat Enterprise
Linux`, `Windows with SQL Server Standard` — isn't displayed, since it would eat half a row, but it
is searchable, so `/red hat` works.

Like tags, this is free: `DescribeInstances` already returns `Platform` and `PlatformDetails`. AWS
sets `Platform` to `windows` for Windows and omits it otherwise, so absence means "not Windows"
rather than "Linux" — the positive Linux answer comes from `PlatformDetails`. When neither field
settles it the badge reads `[unknown]`, because a wrong `[linux]` on a Windows host would send you
to `ssh` and cost exactly the time the badge exists to save.

The connection screen names the platform too — `Connect to goad-dc01 (windows)` — but **nothing is
filtered out because of it**. Windows Server ships an optional OpenSSH server, xrdp exists for
Linux, and a lab host may be running whatever someone put there. Hiding a connection type would be
warren overruling a setup it can't see; naming the platform informs the choice instead of making it.

### Shell sessions and tmux

An SSM shell runs directly in your terminal with a header line naming the account, role, and
instance. Exiting the remote shell (`exit`) returns you to the instance list.

Where tmux is available, warren runs the session inside it so that header stays pinned as a status
bar rather than scrolling away when the remote shell clears the screen. Set `WARREN_TMUX=0` to turn
that off and get a plain printed header instead.

warren uses its own private tmux socket, so its session never shows up in your `tmux ls` and
nothing it does can disturb your own sessions. It runs `new-session` in the foreground rather than
creating a detached session and attaching to it, so the command warren waits on *is* the session:
exiting the remote shell ends it and returns you to the picker.

That detail matters because the earlier version got it wrong. It created the session detached and
ran `tmux attach-session` as the foreground command, which made your terminal a client of a session
it did not own — so exiting the remote shell destroyed the session and took the terminal with it.

tmux is skipped when `$TMUX` is already set: it refuses to nest, and you already have a status line
of your own.

### Several sessions at once

Port forwards already multiplex. `RDP` and `SSH` run the plugin as a background process and warren
keeps the terminal, so you can have an RDP forward to a Windows box and an SSH forward to another
host up simultaneously — both appear on the manager screen with the port to point a client at.
`SSH` is a forward only: warren hands you the `ssh -p <port> user@localhost` line and you run it
wherever you like.

**Enter on an active tunnel** opens a small menu rather than killing it outright. For an RDP
tunnel it leads with **Reconnect**, with **☆ Favorite this connection** under it and an
explicit **Disconnect** last. What Reconnect does depends on whether warren watched this
tunnel come up:

- Started **this run** of warren — it just points your RDP client at the port again, after
  the window was closed, the box rebooted, or the session was booted. The port forward is
  still there; nothing else needs doing.
- **Survived from a previous run** (warren remembers tunnels across restarts — see below):
  its plugin process being alive proves nothing about the SSM channel behind it, which
  routinely dies out from under an otherwise-running plugin — an expired SSO session, SSM's
  own idle timeout — and used to mean the RDP client just spun until its own timeout. Reconnect
  now rebuilds it instead: re-authenticate if the token needs it, a fresh port forward, then
  the client. The row says which behavior to expect before you pick it.

Restart-survival itself got sturdier alongside this: a persisted tunnel's process is now
checked to actually *be* the session-manager-plugin, not just some process — a reused pid
(routine after a reboot) used to restore as a tunnel pointing at nothing.

The manager itself was previously reachable only by starting a connection. Whenever a tunnel
is live, an **Active tunnels (N)** row appears on the action screen and the method screen, so
a tunnel that outlived a re-auth — or a warren restart — is always one keypress away. After
an auto re-auth, warren lands you back on the manager rather than the picker if anything is
still running.

An SSM shell is different, because it is interactive: it needs a terminal for as long as the session
lasts. warren opens it in a **new window** where it can, and the TUI stays usable, so several
sessions can be open at once. What counts as a window depends on where warren is running:

| where warren runs | what happens |
| --- | --- |
| `$WARREN_TERMINAL` set | that command opens the window |
| inside tmux | a new tmux window |
| macOS | a new Terminal.app window, whichever emulator you started from |
| Linux/BSD with a display | the first of `x-terminal-emulator`, `gnome-terminal`, `konsole`, `xfce4-terminal`, `alacritty`, `kitty`, `wezterm`, `xterm` |
| **anything headless** | the session runs in place, as before |

That last row is the important one, and it isn't a shortcoming to work around. A window is created by
a terminal emulator, which needs a display server to draw into. Over SSH to a headless box there is
none, so *no* process running there can make a window — warren included. It runs the session in place
and the `?` screen says why, rather than appearing to do nothing.

On macOS it is always Terminal.app, even from iTerm or Ghostty. `open -a` only reliably *runs* a
script rather than merely opening it in apps that register as a terminal handler, which not every
emulator does — and Terminal.app ships with the OS, so it is always there. Detection can't be
exhaustive anyway, which is what `WARREN_TERMINAL` is for: it overrides everything above. The value
is an argv prefix and the script path is appended last:

```sh
export WARREN_TERMINAL="wezterm start --"
export WARREN_TERMINAL="kitty --hold"
export WARREN_TERMINAL="open -a Ghostty"
```

warren launches the window and forgets it. It doesn't track the session, because knowing when the
session ended would mean holding the pty — which is to say writing a small tmux, badly.

`warren ssm-shell <target>` is the same thing without the picker: it takes an account and role
exactly as the TUI does, opens a session on one target, and gets out of the way. Use it when you
want to choose the layout yourself, or when there's no window to open:

```sh
# a tmux window per box, on a headless host
tmux new-window warren ssm-shell i-0123456789abcdef0
tmux new-window warren ssm-shell i-abcdef0123456789a

# or just a second terminal, or a second SSH connection to the same host
warren ssm-shell i-0123456789abcdef0
```

`warren ssm-shell <favorite> <target>` skips the account/role picker too, the same way `exec`
and `shell` do — the target still has to be named explicitly, since a favorite bookmarks an
account+role, not an instance. Between the two, ssm-shell is fully scriptable: no picker,
either way.

Each concurrent shell is a real Session Manager session: it counts against your account's
concurrent-session limit and appears in Session Manager history.

To open the window, warren writes a short shell script to `~/.cache/warren/launch` (or the platform
equivalent) and hands the path to the terminal, because every emulator disagrees about how to accept
a command and the plugin's arguments are JSON that a second layer of quoting mangles. That script
carries the session token, so it is written `0600` and removed two minutes later; anything a crash
leaves behind is swept by the next launch. The same token is already visible in `ps` for the running
plugin, so this doesn't create an exposure that didn't exist — it does extend it to the filesystem
briefly, which is the cost of the feature.

### SSH over SSM with EC2 Instance Connect

Some roles allow SSH over SSM (`AWS-StartSSHSession`) but not port forwarding
(`AWS-StartPortForwardingSession`), often so the instance's audit log records SSH sessions
instead of opaque tunnels. warren's **SSH tunnel** is a port forward, so on those roles it fails
with `not authorized to perform: ssm:StartSession on … document/AWS-StartPortForwardingSession`,
and warren now says which connection type to use instead.

**SSH (Instance Connect)** on the connection screen, and `warren ssh-proxy` on the command line,
connect without a port forward:

1. warren makes an **ephemeral ed25519 key** for this connection and pushes its public half with
   `ec2-instance-connect:SendSSHPublicKey`. The instance accepts it for 60 seconds, which only
   has to cover the login.
2. It opens `AWS-StartSSHSession` with the bundled plugin and bridges it to ssh as the
   ProxyCommand. No `aws` CLI and no separately installed plugin.
3. The private key exists only while you are connected: connections open to the same favorite
   at once share it (each pushes it again), and the last one to close deletes it, so the next
   connection starts from a fresh key. From the TUI, each connection gets its own key in a
   private temporary directory. Nothing long-lived is needed in `~/.ssh`. (If a proxy is killed
   outright, its key stays until the next connection to that favorite closes, or, if it ran on another
   machine or container sharing this `~/.ssh`, until one closes 10 minutes later. That key can't log
   in on its own: Instance Connect stops accepting it 60 seconds after the last push.) One rare
   race remains: a new connection that starts in the same few milliseconds that the previous
   last connection deletes the key can fail once with `Permission denied (publickey)`; run it
   again. On Windows, OpenSSH ends the ProxyCommand without letting it clean up, so warren
   deletes the key as soon as the SSM session ends rather than after a grace; if ssh ends the
   proxy first, the key stays in `~/.ssh/warren/` and the next connection reuses it.

The OS user comes from `--user`, else the favorite's saved user, else the instance's
**`ssh-user` tag**, else `ec2-user`. A role that pins `ec2:osuser` to one account is the usual
reason to pass `--user`; a refused push says so.

To make `ssh <favorite>` work everywhere (scp, rsync, VS Code Remote-SSH), favorite an SSH
connection, then:

```
warren ssh-config my-box            # print the Host block
warren ssh-config my-box --write    # append it to ~/.ssh/config (append-only; an existing Host my-box is left alone)
ssh my-box
scp file.txt my-box:/tmp/
```

The block runs `warren ssh-proxy my-box --user <user>` with the user written into it, not ssh's
`%r`: a ProxyCommand runs through a shell, and older OpenSSH passed a user from the command line
or a git URL into `%r` unchecked. For another user, run `warren ssh-config my-box --user other`
on a second nickname rather than `ssh other@my-box`. It
sets `IdentitiesOnly` (so agent keys are not offered ahead of the one-time key and cut short by
`MaxAuthTries`), and no connection sharing: each connection runs its own proxy, so closing one
terminal never waits on, or drops, a VS Code session. Each favorite keeps its own `known_hosts` under `~/.ssh/warren/`, emptied
when its Name tag resolves to a new instance id, so a repaved box is trusted on first use instead
of failing with "REMOTE HOST IDENTIFICATION HAS CHANGED"; a changed key on the same instance is
still refused. Keys a `Host *` block names with `IdentityFile` are still offered first; if the server
cuts the login short, move the warren block above that one. The TUI's own connection uses no
ssh-agent at all, so it can't hit that, but it doesn't forward the agent either.

To use a long-lived key instead, pass `--key ~/.ssh/id_ed25519` to `ssh-proxy` or `ssh-config`.
Plain SSH that does not go through SSM is not touched: warren only runs for hosts whose
ProxyCommand names it, and an Instance Connect key is added beside `authorized_keys`, never in
place of it.

Requirements on the instance: the **ec2-instance-connect** package (shipped on Amazon Linux 2 and
2023 and on Ubuntu; Kali and Debian need it installed) and an SSM agent that supports
`AWS-StartSSHSession`. The role needs `ssm:StartSession` on `document/AWS-StartSSHSession` and the
instance, and `ec2-instance-connect:SendSSHPublicKey`. `ec2:DescribeInstances` is used for the
Name and `ssh-user` tags; with an instance id it is optional.

## Running AWS CLI commands

**This is the one part of warren that needs the `aws` CLI installed.** Sign-in, SSM shells, SSH and RDP tunnels all go through the AWS SDK and the embedded `session-manager-plugin`, so they work on a machine with no AWS tooling at all. The two features below shell out to `aws`, so they need it.

It is not bundled: AWS CLI v2 ships its own Python runtime and is around a quarter of a gigabyte installed, which would make a 22MB binary something nobody would download in order to supply a program most people running AWS tooling already have. If it is missing, the two entries say so on the row rather than failing when you pick them, and `?` reports the detected version — or `not installed`.

Either v1 or v2 works. The credential endpoint uses the standard container-credential variables, which botocore has supported for loopback addresses since 1.5.27, so any v1 from 2017 onward can read them. v2 is what gets tested.


warren can hand the account and role you pick to any command, so you don't have to configure a profile per account just to run one query. There are two ways in.

**From the TUI.** Once you've picked an account and role, a *What next?* screen appears:

| choice | does |
|---|---|
| **Browse EC2 instances** | the usual flow — connect to a host over SSM |
| **Run AWS CLI commands** | a shell holding those credentials; run as many commands as you like, `exit` returns to the TUI |
| **Build an AWS CLI command** | pick a service and a task, fill in the blanks, see the command, run it |

**From the command line**, when you already know what you want:

```sh
warren exec -- aws s3 ls
warren exec -- aws ec2 describe-instances --query 'Reservations[].Instances[].InstanceId'
warren shell
```

Either way the credentials only ever live in the environment of the process warren starts. Nothing is written to `~/.aws/config`, nothing lands in your shell history, and they die with that process.

### The command builder

Covers **EC2** (find instances by partial tag, describe one, security groups, volumes, snapshots, console output), **S3** (buckets, objects, policy, encryption), **IAM** (who am I, roles, a role's attached and inline policies), **SSM** (which hosts are actually reachable, recent run-command history), and **CloudWatch Logs** (log groups, read a group).

The assembled command is always on screen, and `ctrl+e` makes it editable before it runs. That's the point: the recipe list is a starting point, not an attempt to cover AWS. If your task isn't there, start from the nearest one and edit it — and because you see the real command every time, you gradually stop needing the menu.

The command runs on the real terminal, and warren waits for a keypress before taking the screen back — without that, output would be hidden the moment the TUI redraws. It also says what happened, because a CLI that prints nothing is ambiguous if you don't already know the service:

```
$ aws s3 ls
No output. The command succeeded, so this account simply has none of what you asked for.

$ aws s3api get-bucket-policy --bucket other-teams-bucket
An error occurred (AccessDenied) when calling the GetBucketPolicy operation: User
arn:aws:sts::195170887130:assumed-role/AdminRole/trey is not authorized to perform:
s3:GetBucketPolicy
Command failed (exit 254).
```

AWS's own error is passed straight through, byte for byte — error code and wording untouched — and the exit code is the real one. warren adds a line below it, never in place of it, and does not guess at a cause when AWS has already given one.

Two exceptions, where it adds something AWS can't say:

- A denial that **names no action** (`You are not authorized to perform this operation`) gets a note that it's *often* a policy above the account — an SCP — rather than the role. AWS deliberately won't reveal org structure in a denial, so this is a possibility, not a diagnosis.
- **Expired credentials** get told to press `esc` and pick the role again, since the fix is specific to this tool.

`warren exec` deliberately does none of this — there, stdout belongs to your pipeline.

Recipes are **read-only** — `describe`, `list`, `get`. A builder aimed at people who wouldn't spot a destructive command shouldn't be able to produce one, so anything that changes state you type yourself in the shell.

A child process can't change its parent shell's environment, which is why this is a wrapper rather than something that "logs your shell in". Inside `warren shell`, `$WARREN_SESSION` names the account and role — worth putting in your prompt, since an authenticated shell otherwise looks exactly like an unauthenticated one.

`exec` keeps stdout clean for the wrapped command and sends the picker and the identity line to stderr, so pipes and exit codes behave:

```sh
warren exec -- aws s3api list-buckets --output json | jq -r '.Buckets[].Name'
warren exec -- aws sts get-caller-identity && echo "worked"
```

## Status

Functional but early — see the AWS SDK's own docs for SSO/Identity Center setup if you haven't configured it yet.

One known rough edge: on Windows, tunnel liveness is inferred from whether the process handle can still be opened, so a tunnel can show as active slightly longer than it really is. A stale row, not a lost one.

## Development

Pushing any branch runs the full check set, and the results show up three places: a pass/fail tick beside the commit, the run itself under **Actions**, and — for anything gosec or CodeQL finds — an alert with file and line context under **Security → Code scanning**.

| check | what it covers |
|---|---|
| `go test` on Linux, macOS and Windows | the plugin is extracted and exec'd per-platform, and the tmux wrapper is skipped on Windows, so one OS is not enough |
| `go test -race` | the credential endpoint and its renewal goroutine |
| `gofmt`, `go vet`, `staticcheck` | formatting and correctness |
| `govulncheck` | only vulnerabilities warren actually reaches, so a finding is real work |
| `gosec` | reported to the Security tab and gating the job |
| `go mod verify` | dependency checksums |
| CodeQL | `security-and-quality`, plus weekly so improved queries reach unchanged code |

### Running checks locally

Building from source needs the Go version in `go.mod` (currently 1.26.6) or newer — Go's toolchain directive fetches it automatically if your installed `go` is older, so this is rarely something to think about, but it explains a build behaving oddly on an old, manually-managed Go install. Everything CI runs can be reproduced locally:

```sh
go test ./...                # what "go test" checks
go test ./... -race          # what "go test -race" checks
gofmt -l .                   # unformatted files, if any (no exit code of its own)
go vet ./...
go install honnef.co/go/tools/cmd/staticcheck@v0.7.0 && staticcheck ./...
go install golang.org/x/vuln/cmd/govulncheck@v1.1.4 && govulncheck ./...
go install github.com/securego/gosec/v2/cmd/gosec@v2.22.10 && gosec -exclude=G104,G204,G304 -severity=medium ./...
go mod verify
```

The tool versions above are pinned to match `.github/workflows/ci.yml` exactly — a newer release of any of them can find something the CI run at HEAD does not, and vice versa.

### Cutting a release

Tags are the trigger. Push a `v*` tag and the release workflow runs the same checks above, then goreleaser builds all five platforms, publishes a GitHub Release with archives and `checksums.txt`, and regenerates `Casks/warren.rb` in [`treyperrone/homebrew-tap`](https://github.com/treyperrone/homebrew-tap):

```sh
git tag -a v1.0.0 -m "first release"
git push origin v1.0.0
```

Nothing else is manual. The Homebrew cask push needs a `HOMEBREW_TAP_TOKEN` Actions secret — a fine-grained PAT with `contents: write` on the tap repo, since the workflow's default token cannot reach another repo. A pre-release tag or a **workflow_dispatch** dry run (which builds a snapshot and uploads the archives as run artifacts, publishing nothing) skips the cask push.

A GitHub Release publishes before the cask push runs, so if `HOMEBREW_TAP_TOKEN` has expired or the push otherwise fails, the release still looks complete on the Releases page — a separate workflow step checks `Casks/warren.rb` in the tap actually shows the new version and fails the job (in red, after the fact) if it doesn't. If that happens, the archives and checksums already published are fine as-is — no need for a new tag. Rotate the token, then either bring `Casks/warren.rb` in the tap up to date by hand for that one release, or re-run goreleaser locally against the existing tag, skipping the stages that already succeeded.

The release is gated on the CI workflow rather than its own copy of the checks, so a tag can never publish something the checks would have rejected.

## License

Apache License 2.0 — see [LICENSE](LICENSE).

warren embeds AWS's [session-manager-plugin](https://github.com/aws/session-manager-plugin), which is also Apache-2.0. Attribution for it and for every other dependency is in [NOTICE](NOTICE) and [THIRD-PARTY-NOTICES.md](THIRD-PARTY-NOTICES.md), both of which ship inside the release archives.
