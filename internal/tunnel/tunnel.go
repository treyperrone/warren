package tunnel

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/treyperrone/warren/internal/awscfg"
	"github.com/treyperrone/warren/internal/homedir"
	"github.com/treyperrone/warren/internal/plugin"
	"github.com/treyperrone/warren/internal/procgroup"
)

type Kind string

const (
	KindRDP   Kind = "RDP"
	KindSSH   Kind = "SSH"
	KindShell Kind = "Shell"
)

// Tunnel represents an active SSM connection.
type Tunnel struct {
	PID          int
	Kind         Kind
	InstanceID   string
	InstanceName string
	LocalPort    int
	AuthLabel    string
	SSHUser      string

	// StartURL, AccountID, AccountName, and RoleName are the SSO session, account, and role
	// this tunnel's credentials came from — everything needed to reassume them later. Empty
	// for a profile-flow connection, which has no session to replay.
	StartURL    string
	AccountID   string
	AccountName string
	RoleName    string

	// Restored is true for a tunnel that survived to this launch of warren from a previous
	// one — loaded from the state file rather than created by this process. Reconnect uses
	// it to decide whether the tunnel can be trusted at face value: warren watched one it
	// started come up, but a restored one's SSM channel commonly dies out from under an
	// otherwise-still-running plugin process (an expired SSO session, SSM's own idle
	// timeout), with nothing here to notice until a client spins on a dead port.
	Restored bool

	cmd *exec.Cmd
}

func (t *Tunnel) Label() string {
	switch t.Kind {
	case KindShell:
		return fmt.Sprintf("[%-5s] %-30s %s", t.Kind, t.InstanceName, t.AuthLabel)
	case KindSSH:
		user := t.SSHUser
		if user == "" {
			user = "?"
		}
		return fmt.Sprintf("[%-5s] %-30s localhost:%-6d  ssh -p %d %s@localhost", t.Kind, t.InstanceName, t.LocalPort, t.LocalPort, user)
	default:
		return fmt.Sprintf("[%-5s] %-30s localhost:%-6d %s", t.Kind, t.InstanceName, t.LocalPort, t.AuthLabel)
	}
}

// Hint is the second line of a manager row: what to do with this tunnel now it is up.
//
// The row used to read "PID 12345", which answers a question nobody has. A forwarded port is only
// useful once you know what to point at it, and for RDP in particular "localhost:13389" in the
// title is not obviously the thing to paste into a client. The pid stays for killing something by
// hand if it ever comes to that.
func (t *Tunnel) Hint() string {
	switch t.Kind {
	case KindRDP:
		return fmt.Sprintf("point your RDP client at localhost:%d  •  PID %d", t.LocalPort, t.PID)
	case KindSSH:
		user := t.SSHUser
		if user == "" {
			user = "<user>"
		}
		return fmt.Sprintf("ssh -p %d %s@localhost  •  PID %d", t.LocalPort, user, t.PID)
	default:
		return fmt.Sprintf("PID %d", t.PID)
	}
}

func (t *Tunnel) Alive() bool {
	if t.PID == 0 {
		return false
	}
	return aliveByPID(t.PID)
}

func (t *Tunnel) Kill() error {
	if t.cmd != nil && t.cmd.Process != nil {
		return t.cmd.Process.Kill()
	}
	// No cmd handle means this tunnel was loaded from disk, not spawned by this process — its
	// PID was verified to be the plugin once, at load() time, but could have been reused by an
	// unrelated process any time since (the plugin exiting on its own, or SSM's idle timeout).
	// Re-check right before signaling: kill(pid, 0) can't tell a reused PID from the original,
	// but the process's own command line still can, and getting this wrong means SIGKILL-ing
	// whatever now holds that number.
	if !isPluginProcess(t.PID) {
		return nil
	}
	proc, err := os.FindProcess(t.PID)
	if err != nil {
		return err
	}
	return proc.Kill()
}

// Manager tracks all active tunnels and persists them to a state file.
type Manager struct {
	mu      sync.Mutex
	tunnels []*Tunnel
	file    string
}

type persistEntry struct {
	PID          int    `json:"pid"`
	Kind         string `json:"kind"`
	InstanceID   string `json:"instance_id"`
	InstanceName string `json:"instance_name"`
	LocalPort    int    `json:"local_port"`
	AuthLabel    string `json:"auth_label"`
	SSHUser      string `json:"ssh_user,omitempty"`
	StartURL     string `json:"start_url,omitempty"`
	AccountID    string `json:"account_id,omitempty"`
	AccountName  string `json:"account_name,omitempty"`
	RoleName     string `json:"role_name,omitempty"`
}

func NewManager() *Manager {
	f := filepath.Join(homedir.Dir(), ".warren_sessions.json")
	m := &Manager{file: f}
	m.load()
	return m
}

// readEntries reads and parses the state file, returning (nil, nil) if it doesn't exist yet or
// is unreadable/corrupt — a crash mid-write is the ordinary way to produce the latter, and it
// must read as "nothing persisted" rather than propagate a parse error nobody would act on.
func readEntries(file string) []persistEntry {
	data, err := readFileRetrying(file)
	if err != nil {
		return nil
	}
	var entries []persistEntry
	if json.Unmarshal(data, &entries) != nil {
		return nil
	}
	return entries
}

// readFileRetrying is os.ReadFile with a few retries — the read-side counterpart to
// renameReplacingExisting's write-side retries, below. A second warren process's save()
// replacing this exact file can leave a brief window on Windows where it is momentarily gone
// or locked mid-swap (MoveFileEx onto an existing destination isn't the single atomic swap
// POSIX rename is); without a retry, that single unlucky poll reads as "no tunnels" — the same
// wrong conclusion a truncated read would produce, and the reason save() writes atomically in
// the first place.
func readFileRetrying(path string) ([]byte, error) {
	const attempts = 40
	var lastErr error
	for i := 0; i < attempts; i++ {
		data, err := os.ReadFile(path)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if i < attempts-1 {
			time.Sleep(20 * time.Millisecond)
		}
	}
	return nil, lastErr
}

func (m *Manager) load() {
	for _, e := range readEntries(m.file) {
		// aliveByPID, not proc.Signal(os.Signal(nil)) — that returns "unsupported signal type"
		// for every process, so this loop discarded every persisted tunnel and warren came back
		// up believing it had none. The same mistake was fixed in Alive(); this copy survived it,
		// which is why both now go through one function.
		if !(&Tunnel{PID: e.PID}).Alive() {
			continue
		}
		// A live PID is not enough: PIDs get reused, most commonly across a reboot. The
		// process warren finds at that number may have nothing to do with the tunnel that
		// used to be there — kill(pid, 0) cannot tell the difference, but the process's own
		// command line can. Skipping this means a restored row that looks fine and points at
		// nothing.
		if !isPluginProcess(e.PID) {
			continue
		}
		m.tunnels = append(m.tunnels, &Tunnel{
			PID:          e.PID,
			Kind:         Kind(e.Kind),
			InstanceID:   e.InstanceID,
			InstanceName: e.InstanceName,
			LocalPort:    e.LocalPort,
			AuthLabel:    e.AuthLabel,
			SSHUser:      e.SSHUser,
			StartURL:     e.StartURL,
			AccountID:    e.AccountID,
			AccountName:  e.AccountName,
			RoleName:     e.RoleName,
			Restored:     true,
		})
	}
}

func (m *Manager) save() {
	var entries []persistEntry
	seen := make(map[int]bool, len(m.tunnels))
	for _, t := range m.tunnels {
		if t.Alive() {
			entries = append(entries, persistEntry{
				PID:          t.PID,
				Kind:         string(t.Kind),
				InstanceID:   t.InstanceID,
				InstanceName: t.InstanceName,
				LocalPort:    t.LocalPort,
				AuthLabel:    t.AuthLabel,
				SSHUser:      t.SSHUser,
				StartURL:     t.StartURL,
				AccountID:    t.AccountID,
				AccountName:  t.AccountName,
				RoleName:     t.RoleName,
			})
			seen[t.PID] = true
		}
	}
	// A second warren process on the same box has its own in-memory tunnel list and calls
	// save() independently — a plain overwrite here would silently drop whatever it persisted
	// since this process last loaded. Folding in still-live entries already on disk turns
	// "whoever saves last wins" into "the union survives" without needing a cross-process
	// lock for the common case.
	for _, e := range readEntries(m.file) {
		if seen[e.PID] {
			continue
		}
		if !(&Tunnel{PID: e.PID}).Alive() {
			continue
		}
		entries = append(entries, e)
		seen[e.PID] = true
	}
	data, _ := json.MarshalIndent(entries, "", "  ")
	writeFileAtomic(m.file, data, 0600)
}

// writeFileAtomic writes to a temp file in the same directory and renames it into place, so a
// crash or a concurrent reader never observes a truncated or half-written state file — the
// rename is what os.WriteFile's truncate-then-write cannot offer.
func writeFileAtomic(path string, data []byte, perm os.FileMode) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".warren_sessions-*.tmp")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name()) // no-op once the rename below succeeds
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	if tmp.Close() != nil {
		return
	}
	renameReplacingExisting(tmp.Name(), path)
}

// renameReplacingExisting is os.Rename with a few retries: POSIX rename onto an existing
// destination is a single atomic swap, but Windows's MoveFileEx has to delete-then-create
// under the hood, which a concurrent reader (a second warren process, mid-load or mid-save)
// can transiently contend with, failing the rename outright rather than just racing a reader
// for which state it sees. A silently-dropped rename is worse than a delayed one: the write is
// lost outright rather than merely late, so this is worth a few retries where a plain
// os.WriteFile never needed any.
func renameReplacingExisting(oldpath, newpath string) {
	const attempts = 40
	for i := 0; i < attempts; i++ {
		if os.Rename(oldpath, newpath) == nil {
			return
		}
		if i < attempts-1 {
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func (m *Manager) Add(t *Tunnel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tunnels = append(m.tunnels, t)
	m.save()
}

func (m *Manager) Remove(t *Tunnel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var kept []*Tunnel
	for _, existing := range m.tunnels {
		if existing != t {
			kept = append(kept, existing)
		}
	}
	m.tunnels = kept
	m.save()
}

// Active returns only live tunnels, pruning dead ones.
func (m *Manager) Active() []*Tunnel {
	m.mu.Lock()
	defer m.mu.Unlock()
	var live []*Tunnel
	for _, t := range m.tunnels {
		if t.Alive() {
			live = append(live, t)
		}
	}
	m.tunnels = live
	m.save()
	return live
}

// FreePort finds the lowest available port at or above base.
func FreePort(base int) int {
	for port := base; port < base+100; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			ln.Close()
			return port
		}
	}
	return base
}

// WaitPort polls until the port accepts connections or timeout.
func WaitPort(port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err == nil {
			conn.Close()
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("port %d never opened after %s", port, timeout)
}

// sessionCreds is the minimal interface we need from aws.Session.
type sessionCreds interface {
	Env() []string
	Creds() (accessKey, secretKey, sessionToken, region string)
}

// pluginResponse is the JSON the session-manager-plugin expects as its first argument.
type pluginResponse struct {
	SessionID  string `json:"SessionId"`
	TokenValue string `json:"TokenValue"`
	StreamURL  string `json:"StreamUrl"`
}

// startSSMSession calls the SSM StartSession API and returns the plugin response
// JSON and the endpoint URL needed to invoke the plugin.
func startSSMSession(ctx context.Context, instanceID, documentName string, params map[string][]string, sess sessionCreds) (string, string, error) {
	ak, sk, st, region := sess.Creds()
	cfg, err := awscfg.Load(ctx,
		config.WithRegion(region),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(ak, sk, st)),
	)
	if err != nil {
		return "", "", err
	}
	client := ssm.NewFromConfig(cfg)

	input := &ssm.StartSessionInput{
		Target: aws.String(instanceID),
	}
	if documentName != "" {
		input.DocumentName = aws.String(documentName)
	}
	if len(params) > 0 {
		input.Parameters = params
	}

	out, err := client.StartSession(ctx, input)
	if err != nil {
		// Named, not just passed on: which document was refused is what tells you which other
		// connection type this role does allow.
		return "", "", ExplainStartSessionDenied(fmt.Errorf("StartSession: %w", err), documentName)
	}

	resp := pluginResponse{
		SessionID:  aws.ToString(out.SessionId),
		TokenValue: aws.ToString(out.TokenValue),
		StreamURL:  aws.ToString(out.StreamUrl),
	}
	respJSON, err := json.Marshal(resp)
	if err != nil {
		return "", "", err
	}

	endpoint := fmt.Sprintf("https://ssm.%s.amazonaws.com", region)
	return string(respJSON), endpoint, nil
}

// ShellCmd calls SSM StartSession then returns an exec.Cmd ready to run the
// plugin interactively. The caller should use tea.ExecProcess.
func ShellCmd(ctx context.Context, instanceID string, sess sessionCreds) (*exec.Cmd, error) {
	pluginBin, err := plugin.Path()
	if err != nil {
		return nil, fmt.Errorf("plugin: %w", err)
	}

	respJSON, endpoint, err := startSSMSession(ctx, instanceID, "", nil, sess)
	if err != nil {
		return nil, err
	}

	_, _, _, region := sess.Creds()
	cmd := exec.Command(pluginBin,
		respJSON,
		region,
		"StartSession",
		"",
		fmt.Sprintf(`{"Target":"%s"}`, instanceID),
		endpoint,
	)
	cmd.Env = append(os.Environ(), sess.Env()...)
	return cmd, nil
}

// backgroundPluginCmd builds the plugin command for a tunnel that has to outlive warren.
//
// The process group is the point. The screen says "active tunnels keep running" beside Quit, and
// with `q` they did — but ctrl-c does not signal warren, it sends SIGINT to the whole foreground
// process group, and a child of exec.Command inherits that group. So ctrl-c silently killed every
// tunnel, and so did an SSH disconnect via SIGHUP. Detaching the child is what makes the promise on
// screen true for both ways of quitting.
//
// Stdout and Stderr stay nil: this runs unattended, and its output would otherwise land on top of
// the TUI. Killing it still works by pid, which is what Tunnel.Kill does.
func backgroundPluginCmd(bin string, args, env []string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = procgroup.Detached()
	return cmd
}

// StartPortForward calls SSM StartSession then launches the plugin in the
// background for port forwarding.
func StartPortForward(ctx context.Context, instanceID string, remotePort, localPort int, sess sessionCreds) (*Tunnel, error) {
	pluginBin, err := plugin.Path()
	if err != nil {
		return nil, fmt.Errorf("plugin: %w", err)
	}

	params := map[string][]string{
		"portNumber":      {fmt.Sprintf("%d", remotePort)},
		"localPortNumber": {fmt.Sprintf("%d", localPort)},
	}
	respJSON, endpoint, err := startSSMSession(ctx, instanceID, "AWS-StartPortForwardingSession", params, sess)
	if err != nil {
		return nil, err
	}

	_, _, _, region := sess.Creds()
	reqJSON := fmt.Sprintf(
		`{"Target":"%s","DocumentName":"AWS-StartPortForwardingSession","Parameters":{"portNumber":["%d"],"localPortNumber":["%d"]}}`,
		instanceID, remotePort, localPort,
	)

	cmd := backgroundPluginCmd(pluginBin,
		[]string{
			respJSON,
			region,
			"StartSession",
			"",
			reqJSON,
			endpoint,
		},
		append(os.Environ(), sess.Env()...),
	)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start plugin: %w", err)
	}
	return &Tunnel{
		PID: cmd.Process.Pid,
		cmd: cmd,
	}, nil
}
