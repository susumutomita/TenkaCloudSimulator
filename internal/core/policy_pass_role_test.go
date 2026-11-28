package core

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestPassedToServiceExactContext(t *testing.T) {
	const role = "arn:aws:iam::000000000000:role/compute"
	document := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:PassRole","Resource":"arn:aws:iam::000000000000:role/compute","Condition":{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}}]}`
	policy, err := ParsePolicy([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	for _, trial := range []struct {
		name, action, resource string
		values                 PolicyContext
		want                   string
	}{
		{"exact", "iam:PassRole", role, PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}, "allowed"},
		{"missing", "iam:PassRole", role, nil, "implicitDeny"},
		{"empty", "iam:PassRole", role, PolicyContext{"iam:PassedToService": ""}, "implicitDeny"},
		{"wrong service", "iam:PassRole", role, PolicyContext{"iam:PassedToService": "lambda.amazonaws.com"}, "implicitDeny"},
		{"wrong role", "iam:PassRole", role + "-other", PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}, "implicitDeny"},
		{"wrong account", "iam:PassRole", "arn:aws:iam::111111111111:role/compute", PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}, "implicitDeny"},
		{"other action", "pcs:CreateComputeNodeGroup", role, PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}, "implicitDeny"},
		{"key case", "iam:PassRole", role, PolicyContext{"IAM:PASSEDTOSERVICE": "ec2.amazonaws.com"}, "allowed"},
		{"value case", "iam:PassRole", role, PolicyContext{"iam:PassedToService": "EC2.amazonaws.com"}, "implicitDeny"},
		{"duplicate context", "iam:PassRole", role, PolicyContext{"iam:PassedToService": "ec2.amazonaws.com", "IAM:PASSEDTOSERVICE": "ec2.amazonaws.com"}, "implicitDeny"},
	} {
		t.Run(trial.name, func(t *testing.T) {
			if got := EvaluateWithContext(policy, trial.action, trial.resource, trial.values); got != trial.want {
				t.Fatalf("decision=%s want=%s", got, trial.want)
			}
		})
	}
	policy.Statement = append(policy.Statement, Statement{Effect: "Deny", Action: StringList{"iam:PassRole"}, Resource: StringList{role}, Condition: PolicyConditions{"StringEquals": {"iam:PassedToService": {"ec2.amazonaws.com"}}}})
	if got := EvaluateWithContext(policy, "iam:PassRole", role, PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}); got != "explicitDeny" {
		t.Fatalf("conditional deny lost: %s", got)
	}
	policy.Statement[0].Condition = nil
	if got := Evaluate(policy, "iam:PassRole", role); got != "implicitDeny" {
		t.Fatalf("old nil-context conditional-Deny boundary changed: %s", got)
	}
}

func TestPassedToServiceUnsupportedConditions(t *testing.T) {
	for _, condition := range []string{
		`{"StringLike":{"iam:PassedToService":"ec2.amazonaws.com"}}`,
		`{"StringEquals":{"iam:PassedToService":""}}`,
		`{"StringEquals":{"iam:PassedToService":[]}}`,
		`{"StringEquals":{"iam:PassedToService":"${aws:userid}"}}`,
		`{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com","IAM:PASSEDTOSERVICE":"ec2.amazonaws.com"}}`,
		`{"ArnEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}`,
		`{"StringEquals":{"iam:AWSServiceName":"ec2.amazonaws.com"}}`,
	} {
		if _, err := ParsePolicy([]byte(fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:PassRole","Resource":"*","Condition":%s}]}`, condition))); err == nil {
			t.Fatalf("unsupported combination accepted: %s", condition)
		}
	}
	// Typed policies cannot bypass the parser and hide an unsupported Deny.
	policy := Policy{Version: "2012-10-17", Statement: Statements{
		{Effect: "Allow", Action: StringList{"*"}, Resource: StringList{"*"}},
		{Effect: "Deny", Action: StringList{"iam:PassRole"}, Resource: StringList{"*"}, Condition: PolicyConditions{"StringLike": {"iam:PassedToService": {"ec2.amazonaws.com"}}}},
	}}
	if got := EvaluateWithContext(policy, "iam:PassRole", "*", PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}); got != "implicitDeny" {
		t.Fatalf("typed unsupported deny disappeared: %s", got)
	}
}

func TestContextDecisionSnapshotPreservesOldAndCapturedPolicy(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identities := NewIdentities(store)
	policy, err := ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"pcs:GetCluster","Resource":"*"},{"Effect":"Allow","Action":"iam:PassRole","Resource":"arn:aws:iam::000000000000:role/compute","Condition":{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = identities.Set("learner", policy); err != nil {
		t.Fatal(err)
	}
	old, err := identities.DecisionSnapshot(context.Background(), "learner")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := identities.DecisionSnapshotWithContext(context.Background(), "learner")
	if err != nil {
		t.Fatal(err)
	}
	values := PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}
	if got := snapshot("iam:PassRole", "arn:aws:iam::000000000000:role/compute", values); got != "allowed" {
		t.Fatal(got)
	}
	for _, action := range []string{"iam:PassRole", "pcs:GetCluster", "s3:GetObject"} {
		if old(action, "*") != Evaluate(policy, action, "*") || snapshot(action, "*", nil) != old(action, "*") {
			t.Fatal("old nil-context behavior changed")
		}
	}
	replacement := Policy{Version: "2012-10-17", Statement: Statements{{Effect: "Deny", Action: StringList{"*"}, Resource: StringList{"*"}}}}
	if err = identities.Set("learner", replacement); err != nil {
		t.Fatal(err)
	}
	fresh, err := identities.DecisionSnapshotWithContext(context.Background(), "learner")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot("iam:PassRole", "arn:aws:iam::000000000000:role/compute", values) != "allowed" || fresh("iam:PassRole", "arn:aws:iam::000000000000:role/compute", values) != "explicitDeny" {
		t.Fatal("snapshot reread mutable stored policy or fresh policy ignored replacement")
	}
	absent, err := identities.DecisionSnapshotWithContext(context.Background(), "absent")
	if err != nil || absent("iam:PassRole", "*", values) != "implicitDeny" {
		t.Fatal("missing principal inherited authority")
	}
	admin, err := identities.DecisionSnapshotWithContext(context.Background(), Administrator)
	if err != nil || admin("iam:PassRole", "*", nil) != "allowed" {
		t.Fatal("owner behavior changed")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if failed, err := identities.DecisionSnapshotWithContext(canceled, "learner"); err == nil || failed != nil {
		t.Fatal("canceled policy lookup returned a usable snapshot")
	}
	if _, err = store.Database().Exec(`ALTER TABLE identity_policies RENAME TO unavailable_policies`); err != nil {
		t.Fatal(err)
	}
	if failure, err := identities.DecisionSnapshotWithContext(context.Background(), "learner"); err == nil || failure != nil {
		t.Fatal("failed policy store yielded authority")
	}
	if failure, err := identities.DecisionSnapshot(context.Background(), "learner"); err == nil || failure != nil {
		t.Fatal("old snapshot failed-open on unavailable store")
	}
}

func TestContextSnapshotSupportedKeysOnlyForRelevantStatements(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identities := NewIdentities(store)
	const cluster = "arn:aws:pcs:us-east-1:000000000000:cluster/pcs_example"
	const role = "arn:aws:iam::000000000000:role/compute"
	supports := func(action, resource, key string) bool {
		if strings.EqualFold(key, "iam:PassedToService") {
			return true
		} // known absent on ordinary PCS actions
		return strings.HasPrefix(action, "pcs:") && strings.HasPrefix(resource, "arn:aws:pcs:") && strings.HasPrefix(strings.ToLower(key), "aws:resourcetag/")
	}
	base := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"pcs:CreateComputeNodeGroup","Resource":"` + cluster + `"},{"Effect":"Allow","Action":"iam:PassRole","Resource":"` + role + `","Condition":{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}}`
	set := func(extra string) func(string, string, PolicyContext) string {
		t.Helper()
		policy, err := ParsePolicy([]byte(base + extra + ` ]}`))
		if err != nil {
			t.Fatal(err)
		}
		if err = identities.Set("learner", policy); err != nil {
			t.Fatal(err)
		}
		snapshot, err := identities.DecisionSnapshotWithContextSupport(context.Background(), "learner", supports)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	mixed := set(`,{"Effect":"Deny","Action":"ssm:StartSession","Resource":"*","Condition":{"StringEquals":{"ssm:resourceTag/session":"private"}}}`)
	if mixed("pcs:CreateComputeNodeGroup", cluster, PolicyContext{}) != "allowed" || mixed("iam:PassRole", role, PolicyContext{"iam:PassedToService": "ec2.amazonaws.com"}) != "allowed" {
		t.Fatal("unrelated conditional statement poisoned permitted mixed-policy decisions")
	}
	legacy, err := identities.DecisionSnapshot(context.Background(), "learner")
	if err != nil {
		t.Fatal(err)
	}
	if legacy("pcs:CreateComputeNodeGroup", cluster) != "implicitDeny" {
		t.Fatal("old nil-context caller changed mixed-policy behavior")
	}
	if mixed("iam:PassRole", role, PolicyContext{"iam:PassedToService": "ec2.amazonaws.com", "IAM:PASSEDTOSERVICE": "ec2.amazonaws.com"}) != "implicitDeny" {
		t.Fatal("ambiguous context was treated as missing under another Allow")
	}
	relevant := set(`,{"Effect":"Deny","Action":"pcs:CreateComputeNodeGroup","Resource":"` + cluster + `","Condition":{"StringEquals":{"ssm:resourceTag/session":"private"}}}`)
	if relevant("pcs:CreateComputeNodeGroup", cluster, PolicyContext{}) != "implicitDeny" {
		t.Fatal("unevaluable relevant conditional Deny disappeared")
	}
	unrelatedResource := set(`,{"Effect":"Deny","Action":"pcs:CreateComputeNodeGroup","Resource":"arn:aws:pcs:us-west-2:000000000000:cluster/other","Condition":{"StringEquals":{"ssm:resourceTag/session":"private"}}}`)
	if unrelatedResource("pcs:CreateComputeNodeGroup", cluster, PolicyContext{}) != "allowed" {
		t.Fatal("irrelevant resource condition blocked actual permitted resource")
	}
	knownMissing := set(`,{"Effect":"Deny","Action":"pcs:CreateComputeNodeGroup","Resource":"` + cluster + `","Condition":{"StringEquals":{"aws:ResourceTag/team":"red"}}}`)
	if knownMissing("pcs:CreateComputeNodeGroup", cluster, PolicyContext{}) != "allowed" {
		t.Fatal("known absent tag changed normal positive-condition semantics")
	}
	if knownMissing("pcs:CreateComputeNodeGroup", cluster, PolicyContext{"aws:ResourceTag/team": "red"}) != "explicitDeny" {
		t.Fatal("actual relevant conditional Deny lost")
	}
	unconditional := set(`,{"Effect":"Deny","Action":"pcs:CreateComputeNodeGroup","Resource":"` + cluster + `"}`)
	if unconditional("pcs:CreateComputeNodeGroup", cluster, PolicyContext{}) != "explicitDeny" {
		t.Fatal("unconditional Deny lost")
	}
	uncertainVariable := set(`,{"Effect":"Deny","Action":"pcs:CreateComputeNodeGroup","Resource":"arn:aws:pcs:us-east-1:000000000000:cluster/${aws:userid}"}`)
	if uncertainVariable("pcs:CreateComputeNodeGroup", cluster, PolicyContext{}) != "implicitDeny" {
		t.Fatal("unevaluable relevant resource variable was silently discarded")
	}
	if empty, err := identities.DecisionSnapshotWithContextSupport(context.Background(), "learner", nil); err == nil || empty != nil {
		t.Fatal("missing trusted support policy inherited authority")
	}
	onlyConditional, err := ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"pcs:CreateComputeNodeGroup","Resource":"*","Condition":{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = identities.Set("other", onlyConditional); err != nil {
		t.Fatal(err)
	}
	other, err := identities.DecisionSnapshotWithContextSupport(context.Background(), "other", supports)
	if err != nil {
		t.Fatal(err)
	}
	if other("pcs:CreateComputeNodeGroup", cluster, PolicyContext{}) != "implicitDeny" {
		t.Fatal("PassRole service context was invented for an ordinary PCS action")
	}
}

func TestContextSnapshotKnownDenySurvivesUnsupportedCondition(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identities := NewIdentities(store)
	for _, effect := range []string{"Allow", "Deny"} {
		for _, conditional := range []bool{false, true} {
			condition := ""
			values := PolicyContext{}
			if conditional {
				condition = `,"Condition":{"StringEquals":{"iam:PassedToService":"ec2.amazonaws.com"}}`
				values["iam:PassedToService"] = "ec2.amazonaws.com"
			}
			raw := fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"iam:PassRole","Resource":"*"%s},{"Effect":%q,"Action":"iam:PassRole","Resource":"*","Condition":{"StringEquals":{"ssm:resourceTag/session":"private"}}}]}`, condition, effect)
			policy, err := ParsePolicy([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if err = identities.Set("learner", policy); err != nil {
				t.Fatal(err)
			}
			decide, err := identities.DecisionSnapshotWithContextSupport(context.Background(), "learner", func(_, _, key string) bool { return strings.EqualFold(key, "iam:PassedToService") })
			if err != nil {
				t.Fatal(err)
			}
			if got := decide("iam:PassRole", "arn:aws:iam::000000000000:role/compute", values); got != "explicitDeny" {
				t.Fatalf("known Deny lost to unsupported %s, conditional=%t: %s", effect, conditional, got)
			}
			policy.Statement[0], policy.Statement[1] = policy.Statement[1], policy.Statement[0]
			if err = identities.Set("learner", policy); err != nil {
				t.Fatal(err)
			}
			reversed, err := identities.DecisionSnapshotWithContextSupport(context.Background(), "learner", func(_, _, key string) bool { return strings.EqualFold(key, "iam:PassedToService") })
			if err != nil {
				t.Fatal(err)
			}
			if got := reversed("iam:PassRole", "arn:aws:iam::000000000000:role/compute", values); got != "explicitDeny" {
				t.Fatalf("known Deny depended on statement order: %s", got)
			}
		}
	}
}

func TestContextSnapshotKnownResourceAndValueAlternatives(t *testing.T) {
	store, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identities := NewIdentities(store)
	const role = "arn:aws:iam::000000000000:role/AWSPCSCompute"
	cases := []struct {
		name, resource, condition string
		values                    PolicyContext
		want                      string
	}{
		{"known resource first", `["` + role + `","arn:aws:iam::000000000000:role/${aws:userid}"]`, ``, PolicyContext{}, "explicitDeny"},
		{"known resource last", `["arn:aws:iam::000000000000:role/${aws:userid}","` + role + `"]`, ``, PolicyContext{}, "explicitDeny"},
		{"unknown resource only", `["arn:aws:iam::000000000000:role/${aws:userid}"]`, ``, PolicyContext{}, "implicitDeny"},
		{"all known unrelated resources", `["arn:aws:iam::000000000000:role/Other"]`, ``, PolicyContext{}, "allowed"},
		{"known condition first", `"*"`, `,"Condition":{"StringEquals":{"aws:ResourceTag/Team":["blue","${aws:userid}"]}}`, PolicyContext{"aws:ResourceTag/Team": "blue"}, "explicitDeny"},
		{"known condition last", `"*"`, `,"Condition":{"StringEquals":{"aws:ResourceTag/Team":["${aws:userid}","blue"]}}`, PolicyContext{"aws:ResourceTag/Team": "blue"}, "explicitDeny"},
		{"unknown condition only", `"*"`, `,"Condition":{"StringEquals":{"aws:ResourceTag/Team":["${aws:userid}"]}}`, PolicyContext{"aws:ResourceTag/Team": "blue"}, "implicitDeny"},
		{"known absent key", `"*"`, `,"Condition":{"StringEquals":{"aws:ResourceTag/Team":["blue","${aws:userid}"]}}`, PolicyContext{}, "allowed"},
		{"known false AND unknown", `"*"`, `,"Condition":{"StringEquals":{"aws:ResourceTag/Team":["red"],"ssm:resourceTag/session":["private"]}}`, PolicyContext{"aws:ResourceTag/Team": "blue"}, "implicitDeny"},
	}
	for _, trial := range cases {
		t.Run(trial.name, func(t *testing.T) {
			raw := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iam:PassRole","Resource":"` + role + `"},{"Effect":"Deny","Action":"iam:PassRole","Resource":` + trial.resource + trial.condition + `}]}`
			policy, err := ParsePolicy([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if err = identities.Set("learner", policy); err != nil {
				t.Fatal(err)
			}
			decide, err := identities.DecisionSnapshotWithContextSupport(context.Background(), "learner", func(_, _, key string) bool { return strings.EqualFold(key, "aws:ResourceTag/Team") })
			if err != nil {
				t.Fatal(err)
			}
			if got := decide("iam:PassRole", role, trial.values); got != trial.want {
				t.Fatalf("decision=%s want=%s", got, trial.want)
			}
		})
	}
}
