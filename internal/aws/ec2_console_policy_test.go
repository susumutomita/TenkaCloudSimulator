package aws

import (
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestConsoleInstanceDiscoveryPolicy(t *testing.T) {
	const (
		read        = `{"Effect":"Allow","Action":"ec2:DescribeInstances","Resource":"*"}`
		session     = `{"Effect":"Allow","Action":"ssm:TerminateSession","Resource":"arn:aws:ssm:*:*:session/${aws:userid}-*","Condition":{"StringLike":{"ssm:resourceTag/aws:ssmmessages:session-id":"${aws:userid}*"}}}`
		deny        = `{"Effect":"Deny","Action":"ec2:Describe*","Resource":"*"}`
		conditional = `"Action":"ec2:DescribeInstances","Resource":"*","Condition":{"StringEquals":{"aws:userid":"viewer"}}}`
	)
	for _, tc := range []struct {
		name, statements string
		want             bool
	}{
		{"session last", read + "," + session, true},
		{"session first", session + "," + read, true},
		{"missing permission", session, false},
		{"explicit deny", read + "," + deny, false},
		{"deny first", deny + "," + session + "," + read, false},
		{"unknown deny", read + `,{"Effect":"Deny",` + conditional, false},
		{"unknown allow", `{"Effect":"Allow",` + conditional, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[` + tc.statements + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			if got := canDescribeConsoleInstance(p); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
