package tunnel

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestExplainStartSessionDeniedNamesTheDocument(t *testing.T) {
	cases := map[string]string{
		"arn:aws:ssm:us-east-1::document/AWS-StartPortForwardingSession": "SSH (Instance Connect)",
		"arn:aws:ssm:us-east-1::document/AWS-StartSSHSession":            "can't open SSH sessions over SSM",
		"arn:aws:ec2:us-east-1:123456789012:instance/i-0abc":             "on this instance",
	}
	for resource, want := range cases {
		raw := fmt.Errorf("StartSession: operation error SSM: StartSession, api error AccessDeniedException: "+
			"User: arn:aws:sts::1:assumed-role/R/u is not authorized to perform: ssm:StartSession on resource: %s", resource)
		got := ExplainStartSessionDenied(raw, "")
		if !strings.Contains(got.Error(), want) {
			t.Errorf("%s: %q lacks %q", resource, got, want)
		}
		if !errors.Is(got, raw) {
			t.Errorf("%s: explanation must wrap the original error", resource)
		}
	}
}

func TestExplainStartSessionDeniedPassesOtherErrorsThrough(t *testing.T) {
	raw := errors.New("StartSession: ExpiredTokenException: the security token included in the request is expired")
	if got := ExplainStartSessionDenied(raw, ""); got != raw {
		t.Errorf("got %v, want the error unchanged (re-auth detection depends on it)", got)
	}
	if ExplainStartSessionDenied(nil, "") != nil {
		t.Error("nil in, non-nil out")
	}
}

func TestDeniedWithoutAResourceFallsBackToTheRequestedDocument(t *testing.T) {
	raw := errors.New("StartSession: AccessDeniedException: User: x is not authorized to perform: ssm:StartSession because no identity-based policy allows the ssm:StartSession action")
	if got := ExplainStartSessionDenied(raw, "AWS-StartPortForwardingSession"); !strings.Contains(got.Error(), "port-forwarding") {
		t.Errorf("a port forward's denial was explained as %q", got)
	}
}

func TestAnInstanceDenialIsNotBlamedOnTheDocument(t *testing.T) {
	raw := errors.New("StartSession: AccessDeniedException: User: x is not authorized to perform: ssm:StartSession on resource: arn:aws:ec2:us-east-1:1:instance/i-0abc")
	got := ExplainStartSessionDenied(raw, "AWS-StartPortForwardingSession").Error()
	if !strings.Contains(got, "on this instance") || strings.Contains(got, "Instance Connect") {
		t.Errorf("instance denial explained as %q", got)
	}
}
