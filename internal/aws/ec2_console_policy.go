package aws

import "github.com/susumutomita/TenkaCloudSimulator/internal/core"

// The v0.3.7 evaluator treats unavailable context as policy-wide. For this
// read alone, evaluate each statement independently so an unrelated session
// variable cannot cancel a grant. A possible Deny still wins in either order.
func canDescribeConsoleInstance(policy core.Policy) bool {
	allowed := false
	for i := range policy.Statement {
		one := core.Policy{Version: policy.Version, Statement: policy.Statement[i : i+1]}
		switch core.Evaluate(one, "ec2:DescribeInstances", "*") {
		case "explicitDeny":
			return false
		case "allowed":
			allowed = true
		}
	}
	return allowed
}
