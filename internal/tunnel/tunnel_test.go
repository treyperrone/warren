package tunnel

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/treyperrone/warren/internal/testenv"
)

// sleeper starts a process that stays alive until the test ends, and returns its pid.
func sleeper(t *testing.T) int {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd.exe", "/C", "ping -n 30 127.0.0.1 > NUL")
	} else {
		cmd = exec.Command("sleep", "30")
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting a helper process: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd.Process.Pid
}

// pluginSleeper starts a process that isPluginProcess accepts as the real thing — one whose
// command line contains "session-manager-plugin" — and returns its pid. For tests that exercise
// Manager.load(), which checks the process identity, not just that some pid answers to
// kill(pid, 0).
//
// It runs a shell script named session-manager-plugin-testfake that blocks reading a stdin pipe
// the test holds open, so the script's path shows up in ps and /proc/<pid>/cmdline and there is
// no child process left behind when it's killed. This used to copy the `sleep` binary under that
// name. That broke on Ubuntu 26.04 (GitHub's ubuntu-latest from late 2026), where `sleep` is a
// symlink into uutils' multicall `coreutils` binary: the copy picks its tool from its own name and
// exits at once with "unknown program 'session-manager-plugin-testfake'".
func pluginSleeper(t *testing.T) int {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("isPluginProcess on windows reads Get-Process's Path, which requires a binary run from that exact path — not worth reproducing here")
	}
	dst := filepath.Join(t.TempDir(), "session-manager-plugin-testfake")
	if err := os.WriteFile(dst, []byte("#!/bin/sh\nread _\n"), 0o700); err != nil {
		t.Fatalf("writing fake plugin: %v", err)
	}
	cmd := exec.Command(dst)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe for fake plugin: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting fake plugin: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = stdin.Close()
		_, _ = cmd.Process.Wait()
	})
	return cmd.Process.Pid
}

// The bug this exists for: Alive() called proc.Signal(os.Signal(nil)), which os.Process.Signal
// rejects with "unsupported signal type" — a non-nil error — so it answered false for every
// running tunnel. Manager.Active then pruned each one as soon as it was asked, so no tunnel ever
// showed on the manager screen, its local port was never displayed, and the plugin process was
// left running with nothing tracking it.
func TestAliveIsTrueForARunningProcess(t *testing.T) {
	tun := &Tunnel{PID: sleeper(t)}
	if !tun.Alive() {
		t.Error("Alive() is false for a process that is definitely running")
	}
}

func TestAliveIsFalseForAProcessThatHasExited(t *testing.T) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd.exe", "/C", "exit 0")
	} else {
		cmd = exec.Command("true")
	}
	if err := cmd.Run(); err != nil { // Run waits, so it is reaped by the time we ask
		t.Fatalf("helper process: %v", err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("a closed-but-openable handle can still look alive on windows; see alive_windows.go")
	}

	tun := &Tunnel{PID: cmd.Process.Pid}
	if tun.Alive() {
		t.Error("Alive() is true for a process that has exited")
	}
}

// A zero pid is the zero value, which means "never started" rather than any real process — and pid
// 0 is a real process on Unix, so probing it would answer the wrong question.
func TestAliveIsFalseForAZeroPID(t *testing.T) {
	if (&Tunnel{}).Alive() {
		t.Error("Alive() is true for a tunnel with no pid")
	}
}

// The consequence that was actually visible: Active() prunes anything not alive, so a broken
// liveness check silently emptied the manager.
func TestActiveKeepsARunningTunnel(t *testing.T) {
	testenv.SetHome(t, t.TempDir())

	m := NewManager()
	m.Add(&Tunnel{PID: sleeper(t), Kind: KindRDP, LocalPort: 13389, InstanceName: "win-01"})

	live := m.Active()
	if len(live) != 1 {
		t.Fatalf("Active() returned %d tunnels, want 1 — the manager screen would show nothing", len(live))
	}
	if live[0].LocalPort != 13389 {
		t.Errorf("local port = %d, want 13389 — this is the port the user needs told", live[0].LocalPort)
	}
}

func TestActiveDropsATunnelThatIsGone(t *testing.T) {
	testenv.SetHome(t, t.TempDir())

	m := NewManager()
	m.Add(&Tunnel{PID: 0, Kind: KindSSH, LocalPort: 2222}) // never started

	if live := m.Active(); len(live) != 0 {
		t.Errorf("Active() kept %d dead tunnels", len(live))
	}
}

// Active() rewrites the persisted list, so a broken liveness check does not just hide tunnels from
// this process — it erases them from the file the next run reads.
func TestActivePersistsSurvivingTunnels(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	m := NewManager()
	m.Add(&Tunnel{PID: sleeper(t), Kind: KindRDP, LocalPort: 13389, InstanceName: "win-01"})
	m.Active()

	data, err := os.ReadFile(filepath.Join(home, ".warren_sessions.json"))
	if err != nil {
		t.Fatalf("session file not written: %v", err)
	}
	if len(data) == 0 || string(data) == "null" || string(data) == "[]" {
		t.Errorf("session file records no tunnels: %q", data)
	}
}

func TestFreePortReturnsSomethingUsable(t *testing.T) {
	// 13389 is the RDP base, which is where the reported port comes from.
	got := FreePort(13389)
	if got < 13389 || got >= 13389+100 {
		t.Errorf("FreePort(13389) = %d, outside the range it searches", got)
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", got))
	if err != nil {
		t.Errorf("port %d reported free but cannot be bound: %v", got, err)
		return
	}
	_ = ln.Close()
}

// A forwarded port is only useful once you know what to point at it. The row used to read
// "PID 12345", which answers a question nobody asked.
func TestHintSaysWhatToDoWithTheTunnel(t *testing.T) {
	rdp := (&Tunnel{Kind: KindRDP, LocalPort: 13389, PID: 42}).Hint()
	for _, want := range []string{"13389", "RDP client"} {
		if !strings.Contains(rdp, want) {
			t.Errorf("RDP hint %q does not mention %q", rdp, want)
		}
	}

	ssh := (&Tunnel{Kind: KindSSH, LocalPort: 2222, SSHUser: "ec2-user", PID: 42}).Hint()
	for _, want := range []string{"ssh -p 2222", "ec2-user@localhost"} {
		if !strings.Contains(ssh, want) {
			t.Errorf("SSH hint %q does not mention %q", ssh, want)
		}
	}

	// An unknown user must not render as an empty @localhost that looks like a broken command.
	if got := (&Tunnel{Kind: KindSSH, LocalPort: 2222}).Hint(); strings.Contains(got, " @localhost") {
		t.Errorf("SSH hint with no user reads as a broken command: %q", got)
	}

	// The port is what the user needs, so it must appear even for kinds without a tailored hint.
	if got := (&Tunnel{Kind: KindShell, PID: 42}).Hint(); !strings.Contains(got, "42") {
		t.Errorf("shell hint %q loses the pid", got)
	}
}

// The bug this guards: load() checked liveness with proc.Signal(os.Signal(nil)), the same mistake
// Alive() had. That call returns "unsupported signal type" for every process, so every persisted
// tunnel was dropped and a restarted warren showed an empty manager while the forwarders were still
// running and still holding their ports. The fix routes both paths through Alive().
func TestManagerRestoresLiveTunnelsFromDisk(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	pid := pluginSleeper(t)
	entries := fmt.Sprintf(`[{"pid":%d,"kind":"RDP","instance_id":"i-0abc",`+
		`"instance_name":"goad-dc01","local_port":13389,"auth_label":"acct/Role"}]`, pid)
	if err := os.WriteFile(filepath.Join(home, ".warren_sessions.json"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager()

	live := m.Active()
	if len(live) != 1 {
		t.Fatalf("restored %d tunnels from disk, want 1 — a restarted warren loses track of running forwarders", len(live))
	}
	if live[0].LocalPort != 13389 {
		t.Errorf("local port = %d, want 13389", live[0].LocalPort)
	}
	if live[0].Kind != KindRDP {
		t.Errorf("kind = %q, want RDP", live[0].Kind)
	}
}

// A tunnel whose process is gone must not be restored, or the manager shows ports that nothing is
// listening on.
func TestManagerDropsDeadTunnelsFromDisk(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	entries := `[{"pid":0,"kind":"RDP","instance_id":"i-0abc","local_port":13389}]`
	if err := os.WriteFile(filepath.Join(home, ".warren_sessions.json"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}

	if live := NewManager().Active(); len(live) != 0 {
		t.Errorf("restored %d dead tunnels", len(live))
	}
}

// The case a live PID alone cannot catch: the process the persisted PID now names is real
// and running, but it is not the plugin — the PID was reused, which happens routinely across
// a reboot. Restoring it anyway used to show a tunnel pointing at nothing: the manager screen
// said it was there, and pointing an RDP client at its port hung until the client's own
// timeout, because kill(pid, 0) cannot tell a reused PID from the original process.
func TestManagerDropsATunnelWhosePIDWasReused(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	pid := sleeper(t) // alive, but not the plugin
	entries := fmt.Sprintf(`[{"pid":%d,"kind":"RDP","instance_id":"i-0abc","local_port":13389}]`, pid)
	if err := os.WriteFile(filepath.Join(home, ".warren_sessions.json"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}

	if live := NewManager().Active(); len(live) != 0 {
		t.Errorf("restored %d tunnels whose pid belongs to an unrelated process", len(live))
	}
}

// A tunnel loaded from the state file is marked Restored — it is what Reconnect uses to
// decide whether a tunnel can be trusted at face value, or needs rebuilding first.
func TestRestoredTunnelIsMarkedRestored(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	pid := pluginSleeper(t)
	entries := fmt.Sprintf(`[{"pid":%d,"kind":"RDP","instance_id":"i-0abc","local_port":13389}]`, pid)
	if err := os.WriteFile(filepath.Join(home, ".warren_sessions.json"), []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}

	live := NewManager().Active()
	if len(live) != 1 {
		t.Fatalf("restored %d tunnels, want 1", len(live))
	}
	if !live[0].Restored {
		t.Error("Restored = false for a tunnel loaded from disk")
	}
}

// Kill() on a tunnel with no cmd handle (loaded from disk, not spawned by this process) must
// re-verify the PID is still the plugin before signaling it — the same PID-reuse window
// isPluginProcess already closes at load() can reopen at any point afterward (the plugin
// exiting on its own, or SSM's idle timeout), and Kill() is the one place a wrong guess here
// does real damage: SIGKILL to an unrelated process.
func TestKillRefusesAPIDThatIsNoLongerThePlugin(t *testing.T) {
	pid := sleeper(t) // alive, but not the plugin
	tun := &Tunnel{PID: pid}

	if err := tun.Kill(); err != nil {
		t.Errorf("Kill() = %v, want nil — refusing to signal is not itself an error", err)
	}
	if !aliveByPID(pid) {
		t.Error("Kill() signaled a process that was never the plugin")
	}
}

// The ordinary case: a restored tunnel whose PID genuinely is still the plugin process must
// still be killable. Uses its own fake-plugin process (rather than pluginSleeper) so the test
// can Wait() on it directly — kill(pid, 0), what aliveByPID checks, still reports a killed but
// unreaped child as alive, which would make this test flaky/hang rather than prove anything.
func TestKillSignalsAGenuineRestoredPlugin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("isPluginProcess on windows reads Get-Process's Path, which requires the copy below to be run from that exact path — not worth reproducing here")
	}
	src, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("no sleep binary on PATH: %v", err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("reading %s: %v", src, err)
	}
	dst := filepath.Join(t.TempDir(), "session-manager-plugin-testfake")
	if err := os.WriteFile(dst, data, 0o700); err != nil {
		t.Fatalf("writing fake plugin: %v", err)
	}
	cmd := exec.Command(dst, "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting fake plugin: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})

	tun := &Tunnel{PID: cmd.Process.Pid}
	if err := tun.Kill(); err != nil {
		t.Fatalf("Kill() = %v, want nil", err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		// Exited — Kill() actually reached it.
	case <-time.After(2 * time.Second):
		t.Fatal("Kill() returned nil but the plugin process was never signaled")
	}
}

// A tunnel added this run — the ordinary path, via StartPortForward — is not Restored, and
// its identity round-trips through a save/load cycle so a later run can still rebuild it.
func TestAddedTunnelIsNotRestoredAndIdentityPersists(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	m := NewManager()
	live := &Tunnel{
		PID: pluginSleeper(t), Kind: KindRDP, LocalPort: 13389, InstanceID: "i-0abc",
		InstanceName: "win-01", StartURL: "https://ex.awsapps.com/start",
		AccountID: "111111111111", AccountName: "cr-lab", RoleName: "AdminRole",
	}
	m.Add(live)
	if live.Restored {
		t.Error("Restored = true for a tunnel this run started")
	}

	// Round-trip: a second Manager reading the file this one just wrote.
	m2 := NewManager()
	got := m2.Active()
	if len(got) != 1 {
		t.Fatalf("second manager restored %d tunnels, want 1", len(got))
	}
	if got[0].StartURL != live.StartURL || got[0].AccountID != live.AccountID ||
		got[0].AccountName != live.AccountName || got[0].RoleName != live.RoleName {
		t.Errorf("identity did not round-trip: got %+v, want the fields on %+v", got[0], live)
	}
	if !got[0].Restored {
		t.Error("Restored = false after loading from disk")
	}
}

// Two warren processes on the same box each hold their own in-memory tunnel list. Before the
// merge-on-save fix, whichever process called save() last silently overwrote the other's
// tunnel out of the state file — its plugin process kept running, but no warren instance knew
// about it anymore.
func TestSaveMergesTunnelsPersistedByAnotherProcess(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	// Two managers created before either has written anything — as if two warren processes
	// started around the same time, each with an empty view of the state file.
	m1 := NewManager()
	m2 := NewManager()

	a := &Tunnel{PID: pluginSleeper(t), Kind: KindRDP, LocalPort: 13389, InstanceID: "i-0aaa", InstanceName: "a"}
	m1.Add(a) // disk now has [a]; m2 never reloaded, so its in-memory list is still empty

	b := &Tunnel{PID: pluginSleeper(t), Kind: KindRDP, LocalPort: 13390, InstanceID: "i-0bbb", InstanceName: "b"}
	m2.Add(b) // must not clobber a's entry on disk

	entries := readEntries(filepath.Join(home, ".warren_sessions.json"))
	if len(entries) != 2 {
		t.Fatalf("state file has %d entries, want 2 (a and b) — one process's save() clobbered the other's", len(entries))
	}
	var gotA, gotB bool
	for _, e := range entries {
		gotA = gotA || e.PID == a.PID
		gotB = gotB || e.PID == b.PID
	}
	if !gotA || !gotB {
		t.Errorf("entries = %+v, want both pid %d and pid %d present", entries, a.PID, b.PID)
	}
}

// A crash or a concurrent reader must never observe a truncated state file — save() writes to
// a temp file and renames it into place rather than truncating in place.
func TestSaveWritesAtomically(t *testing.T) {
	home := t.TempDir()
	testenv.SetHome(t, home)

	m := NewManager()
	m.Add(&Tunnel{PID: pluginSleeper(t), Kind: KindRDP, LocalPort: 13389, InstanceID: "i-0abc", InstanceName: "a"})

	dir := home
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".warren_sessions-") && strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file %q — writeFileAtomic did not clean up or the rename never happened", e.Name())
		}
	}
	if got := readEntries(filepath.Join(home, ".warren_sessions.json")); len(got) != 1 {
		t.Fatalf("state file has %d entries after Add, want 1", len(got))
	}
}

// Windows's MoveFileEx onto an existing destination isn't the single atomic swap POSIX rename
// is, and can transiently fail under contention from a second warren process. This proves
// renameReplacingExisting retries rather than giving up on the first failure, using a
// destination directory that doesn't exist as a stand-in for "doomed no matter how many times
// we try," since that is reliably reproducible on any OS, unlike the real Windows race.
func TestRenameReplacingExistingRetries(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	renameReplacingExisting(src, filepath.Join(dir, "does-not-exist", "dest"))
	elapsed := time.Since(start)

	const wantMinimum = 39 * 20 * time.Millisecond // 40 attempts, 39 waits between them
	if elapsed < wantMinimum {
		t.Errorf("gave up after %s, want at least %s — looks like it did not retry", elapsed, wantMinimum)
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source file gone after a rename that never succeeded: %v", err)
	}
}

func TestReadFileRetryingRetries(t *testing.T) {
	start := time.Now()
	_, err := readFileRetrying(filepath.Join(t.TempDir(), "never-existed"))
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("readFileRetrying = nil error, want one for a file that never exists")
	}
	const wantMinimum = 39 * 20 * time.Millisecond
	if elapsed < wantMinimum {
		t.Errorf("gave up after %s, want at least %s — looks like it did not retry", elapsed, wantMinimum)
	}
}

// Tunnels must outlive warren, which is what the Quit row promises. ctrl-c sends SIGINT to the whole
// foreground process group, so a plugin sharing warren's group died with it — see internal/procgroup.
func TestBackgroundPluginIsDetachedFromWarrensProcessGroup(t *testing.T) {
	cmd := backgroundPluginCmd("/bin/sh", []string{"-c", ":"}, nil)
	if cmd.SysProcAttr == nil {
		t.Fatal("background plugin shares warren's process group, so ctrl-c would kill every tunnel")
	}
}
