package aws

import (
	"errors"
	"strings"
	"testing"
)

func TestExplainSendSSHPublicKeyNamesTheUser(t *testing.T) {
	raw := errors.New("api error AccessDeniedException: User: x is not authorized to perform: ec2-instance-connect:SendSSHPublicKey")
	got := ExplainSendSSHPublicKey(raw, "ubuntu")
	for _, want := range []string{"SendSSHPublicKey was denied", `"ubuntu"`, "user list"} {
		if !strings.Contains(got.Error(), want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if !errors.Is(got, raw) {
		t.Error("must wrap the original error")
	}
}
