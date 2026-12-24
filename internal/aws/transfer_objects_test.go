package aws

import (
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestTransferSessionRefusesWhatItCannotEvaluate(t *testing.T) {
	for rest, usable := range map[string]bool{`"*"`: true, `"*","Condition":{}`: true, `"arn:aws:s3:::${transfer:HomeBucket}/*"`: true,
		`"arn:aws:s3:::b/${transfer:HomeFolder}"`: false, `"arn:aws:s3:::b/${transfer:Other}"`: false, `"*","Resource":"*"`: false, `null`: false,
		`"*","Condition":null`: false, `"*","condition":null`: false, `"*","Condition":"x"`: false, `"*","Condition":7`: false,
		`"*","Condition":[{"StringEquals":{"s3:prefix":"a"}}]`: false, `"*","Condition":{"StringEquals":"a"}`: false, `"*","Condition":{"StringEquals":{"aws:username":"a"}}`: false,
		`"*","Condition":{"StringLike":{"s3:prefix":[]}}`: false, `"*","Condition":{"StringLike":{"s3:prefix":null}}`: false, `"*","Condition":{"StringLike":{"s3:prefix":[null]}}`: false,
		`"*","Condition":{"StringLike":{"s3:prefix":["a",7]}}`: false, `"*","Condition":{"StringLike":{"s3:prefix":"${aws:username}"}}`: false} {
		// The home directory holds a pattern, which no variable may bring in.
		may, err := transferSession(catalog.TransferUser{HomeDirectory: "/b/*", Policy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":` + rest + `}]}`})
		if (err == nil) != usable || usable && !may("s3:GetObject", "arn:aws:s3:::b/k", "") {
			t.Errorf("Resource %s: %v", rest, err)
		}
	}
	// Only a listing has a prefix, also when its prefix is empty.
	may, err := transferSession(catalog.TransferUser{Policy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*","Condition":{"StringLike":{"s3:prefix":"*"}}}]}`})
	if err != nil || !may("s3:ListBucket", "arn:aws:s3:::b", "") || may("s3:GetObject", "arn:aws:s3:::b/k", "") {
		t.Errorf("a condition on the prefix decides more than listings: %v", err)
	}
}

func TestTransferDecisionIsThatOfThePolicy(t *testing.T) {
	statements := []core.Statement{{Effect: "Allow", Action: core.StringList{"ec2:*", "S3:get*"}, Resource: core.StringList{"a*", "b"}}, {Effect: "Deny", Action: core.StringList{"*Object"}, Resource: core.StringList{"ab"}},
		{Effect: "Allow", Action: core.StringList{"s3:PutObject"}, Resource: core.StringList{"c"}}, {Effect: "Allow", Action: core.StringList{"ec2:*"}, Resource: core.StringList{"${aws:username}"}}}
	for size := range len(statements) + 1 {
		policy := core.Policy{Statement: statements[:size]}
		decide := transferDecision(policy)
		for _, action := range []string{"s3:GetObject", "s3:PutObject", "s3:ListBucket"} {
			for _, resource := range []string{"a", "ab", "b", "c"} {
				if want := core.Evaluate(policy, action, resource) == "allowed"; decide(action, resource) != want {
					t.Errorf("%d statements, %s on %s: want %v", size, action, resource, want)
				}
			}
		}
	}
}
