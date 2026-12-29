package tunnel

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/treyperrone/warren/internal/plugin"
)

// SSHSessionDocument is the SSM document that carries an SSH connection over stdin/stdout. It is
// a separate permission from port forwarding (AWS-StartPortForwardingSession): a role can allow
// one and not the other, and roles that want SSH audited on the box allow only this one.
const SSHSessionDocument = "AWS-StartSSHSession"

// SSHSessionCmd calls StartSession with AWS-StartSSHSession and returns the plugin command that
// bridges the session to its own stdin and stdout, which is what an ssh ProxyCommand needs.
//
// The plugin picks that stdio mode itself: AWS-StartSSHSession sets no "type" parameter, so the
// plugin's port session falls through to StandardStreamForwarding rather than opening a local
// listener (session-manager-plugin src/sessionmanagerplugin/session/portsession/portsession.go).
func SSHSessionCmd(ctx context.Context, instanceID string, port int, sess sessionCreds) (*exec.Cmd, error) {
	pluginBin, err := plugin.Path()
	if err != nil {
		return nil, fmt.Errorf("plugin: %w", err)
	}
	params := map[string][]string{"portNumber": {fmt.Sprintf("%d", port)}}
	respJSON, endpoint, err := startSSMSession(ctx, instanceID, SSHSessionDocument, params, sess)
	if err != nil {
		return nil, err
	}
	req, err := json.Marshal(map[string]any{
		"Target":       instanceID,
		"DocumentName": SSHSessionDocument,
		"Parameters":   params,
	})
	if err != nil {
		return nil, err
	}
	_, _, _, region := sess.Creds()
	cmd := exec.Command(pluginBin, respJSON, region, "StartSession", "", string(req), endpoint)
	cmd.Env = append(os.Environ(), sess.Env()...)
	return cmd, nil
}

var deniedDocument = regexp.MustCompile(`document/([A-Za-z0-9_.-]+)`)

// ExplainStartSessionDenied names which SSM permission a refused StartSession was missing.
//
// AWS's message is accurate but buries the one detail that tells you what to do: which
// document was refused. The connection types are separate permissions, so the useful answer is
// usually "this role allows a different one", and saying which saves reading an IAM policy.
// Errors that are not denials pass through unchanged.
// requested is the document the call asked for ("" for the default shell), used when AWS's
// message doesn't name one.
func ExplainStartSessionDenied(err error, requested string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if !(strings.Contains(msg, "AccessDeniedException") || strings.Contains(msg, "not authorized to perform")) {
		return err
	}
	doc := ""
	if m := deniedDocument.FindStringSubmatch(msg); m != nil {
		doc = m[1]
	} else if !onInstance(msg) {
		doc = requested
	}
	var why string
	switch doc {
	case "AWS-StartPortForwardingSession":
		why = "this role can't open port-forwarding sessions (ssm:StartSession on AWS-StartPortForwardingSession " +
			"was denied), which the SSH and RDP tunnels use. For SSH, if the role allows SSH over SSM, use " +
			"\"SSH (Instance Connect)\" or `warren ssh-proxy` instead; RDP has no alternative without port forwarding"
	case SSHSessionDocument:
		why = "this role can't open SSH sessions over SSM (ssm:StartSession on AWS-StartSSHSession was denied). " +
			"Try the SSH tunnel (port forwarding) or a shell session"
	case "SSM-SessionManagerRunShell", "":
		if onInstance(msg) {
			why = "this role can't start SSM sessions on this instance (ssm:StartSession on the instance was denied)"
		} else {
			why = "this role can't open SSM shell sessions (ssm:StartSession was denied)"
		}
	default:
		why = fmt.Sprintf("this role can't use the SSM document %s (ssm:StartSession was denied)", doc)
	}
	return &deniedError{why: why, err: err}
}

type deniedError struct {
	why string
	err error
}

func (e *deniedError) Error() string { return e.why + ": " + e.err.Error() }
func (e *deniedError) Unwrap() error { return e.err }

// onInstance reports a denial on the instance itself (a tag-scoped policy, say) rather than on a
// document: no other connection type would fare better, so none should be suggested.
func onInstance(msg string) bool {
	return strings.Contains(msg, ":instance/") || strings.Contains(msg, ":managed-instance/")
}
