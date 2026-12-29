package aws

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2instanceconnect"

	"github.com/treyperrone/warren/internal/awscfg"
)

// SendSSHPublicKey pushes pubKey to instanceID for osUser with EC2 Instance Connect. The
// instance accepts it for 60 seconds, which only has to cover the SSH login itself: an
// established session does not need the key again.
func SendSSHPublicKey(ctx context.Context, sess *Session, instanceID, osUser, pubKey string) error {
	cfg, err := awscfg.Load(ctx,
		config.WithRegion(sess.Region),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			sess.AccessKeyID, sess.SecretAccessKey, sess.SessionToken,
		)),
	)
	if err != nil {
		return err
	}
	out, err := ec2instanceconnect.NewFromConfig(cfg).SendSSHPublicKey(ctx, &ec2instanceconnect.SendSSHPublicKeyInput{
		InstanceId:     aws.String(instanceID),
		InstanceOSUser: aws.String(osUser),
		SSHPublicKey:   aws.String(pubKey),
	})
	if err != nil {
		return ExplainSendSSHPublicKey(err, osUser)
	}
	if out != nil && !out.Success {
		return fmt.Errorf("EC2 Instance Connect did not accept the key for %s on %s", osUser, instanceID)
	}
	return nil
}

// ExplainSendSSHPublicKey turns a refused key push into the reason, ahead of AWS's own text.
// A role built for Instance Connect commonly pins ec2:osuser to one account, so the user named
// is the first thing to check.
func ExplainSendSSHPublicKey(err error, osUser string) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "AccessDenied") || strings.Contains(msg, "not authorized to perform"):
		return fmt.Errorf("this role can't push SSH keys with EC2 Instance Connect as %q "+
			"(ec2-instance-connect:SendSSHPublicKey was denied). The role may allow only certain OS users "+
			"(ec2:osuser): choose an OS user it allows (another row in warren's user list, ssh-proxy --user <name>, or an ssh-user tag on the instance): %w", osUser, err)
	case strings.Contains(msg, "EC2InstanceNotFound"):
		return fmt.Errorf("EC2 Instance Connect can't find the instance in this region: %w", err)
	case strings.Contains(msg, "EC2InstanceUnavailable") || strings.Contains(msg, "EC2InstanceStateInvalid"):
		return fmt.Errorf("the instance isn't ready for EC2 Instance Connect (is it running, with the "+
			"ec2-instance-connect package installed?): %w", err)
	}
	return fmt.Errorf("SendSSHPublicKey: %w", err)
}
