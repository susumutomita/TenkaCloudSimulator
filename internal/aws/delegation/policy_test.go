package delegation

import (
	"slices"
	"strings"
	"testing"
)

var universe = Universe{
	Services:   []string{"codebuild", "dynamodb", "ec2", "iam", "s3"},
	Operations: map[string][]string{"codebuild": {"CreateProject", "ListProjects"}},
	Features:   map[string]Owner{"browser.endpoints": AWS, "cloudfront.viewers": AWS, "stack.extension": Tenka},
}

const base = `permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);
`

const ec2 = `forbid (principal == Emulator::"aws", action, resource in Service::"ec2");
permit (principal == Emulator::"tenka", action, resource in Service::"ec2");
`

func parse(t *testing.T, document string) *Policy {
	t.Helper()
	p, err := Parse("test.cedar", []byte(document), universe)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOneStatementPairMovesAWholeService(t *testing.T) {
	for document, want := range map[string]Owner{base: AWS, base + ec2: Tenka} {
		p := parse(t, document)
		if got, err := p.Serve("ec2"); got != want || err != nil {
			t.Errorf("serve ec2: %q %v, want %q", got, err, want)
		}
		if got, err := p.Provision("AWS::EC2::Instance"); got != want || err != nil {
			t.Errorf("provision instance: %q %v, want %q", got, err, want)
		}
		if got, err := p.Serve("dynamodb"); got != AWS || err != nil {
			t.Errorf("unrelated service moved: %q %v", got, err)
		}
		if got, err := p.Provision("AWS::IAM::Role"); got != AWS || err != nil {
			t.Errorf("unrelated type moved: %q %v", got, err)
		}
	}
}

func TestProvisioningMovesWithoutTheService(t *testing.T) {
	p := parse(t, base+`forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::IAM::Role");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::IAM::Role");`)
	if got, err := p.Provision("AWS::IAM::Role"); got != Tenka || err != nil {
		t.Errorf("provision role: %q %v", got, err)
	}
	if got, err := p.Serve("iam"); got != AWS || err != nil {
		t.Errorf("serve iam: %q %v", got, err)
	}
	if got, err := p.Provision("AWS::IAM::Policy"); got != AWS || err != nil {
		t.Errorf("sibling type moved: %q %v", got, err)
	}
}

func TestOperationMovesOutOfItsService(t *testing.T) {
	p := parse(t, base+`forbid (principal == Emulator::"aws", action, resource == Service::"codebuild");
permit (principal == Emulator::"tenka", action, resource == Service::"codebuild");`)
	if got, err := p.Serve("codebuild"); got != Tenka || err != nil {
		t.Errorf("serve codebuild: %q %v", got, err)
	}
	if got, err := p.ServeOperation("codebuild", "CreateProject"); got != AWS || err != nil {
		t.Errorf("project operation: %q %v", got, err)
	}
	if _, err := p.Serve("sns"); err == nil {
		t.Error("accepted a service that cannot be routed")
	}
	if _, err := p.ServeOperation("codebuild", "StartBuild"); err == nil {
		t.Error("accepted an operation that cannot be routed separately")
	}
}

func TestMovingEverythingInAServiceIncludesItsOperations(t *testing.T) {
	p := parse(t, base+strings.ReplaceAll(ec2, `"ec2"`, `"codebuild"`))
	if got, err := p.ServeOperation("codebuild", "CreateProject"); got != Tenka || err != nil {
		t.Errorf("project operation: %q %v", got, err)
	}
}

func TestFeaturesAreOffByDefault(t *testing.T) {
	if on, err := parse(t, base).Exposed("browser.endpoints"); on || err != nil {
		t.Errorf("default: %t %v", on, err)
	}
	p := parse(t, base+`permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"browser.endpoints");`)
	if on, err := p.Exposed("browser.endpoints"); !on || err != nil {
		t.Errorf("explicit: %t %v", on, err)
	}
	for _, sibling := range []string{"cloudfront.viewers", "stack.extension"} {
		if on, err := p.Exposed(sibling); on || err != nil {
			t.Errorf("sibling feature %s: %t %v", sibling, on, err)
		}
	}
	if _, err := p.Exposed("missing"); err == nil {
		t.Error("accepted an unknown feature")
	}
}

func TestAmbiguousOrUnknownDocumentsAreRejected(t *testing.T) {
	for name, tc := range map[string]struct{ document, message string }{
		"empty":             {"", "no statements"},
		"syntax":            {"permit (", "invalid delegation policy"},
		"no owner":          {`permit (principal == Emulator::"aws", action, resource == Service::"s3");`, "no emulator may serve"},
		"two owners":        {base + `permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"s3");`, "more than one emulator may serve"},
		"unknown service":   {base + `forbid (principal == Emulator::"tenka", action, resource in Service::"dynamo");`, `unknown name Service::"dynamo"`},
		"unknown emulator":  {base + `permit (principal == Emulator::"cloud", action, resource);`, `unknown name Emulator::"cloud"`},
		"unknown action":    {base + `permit (principal == Emulator::"tenka", action == Action::"read", resource);`, `unknown name Action::"read"`},
		"unknown feature":   {base + `permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"browser.endpoint");`, `unknown name Feature::"browser.endpoint"`},
		"unknown entity":    {base + `permit (principal == User::"aws", action, resource);`, `unknown name User::"aws"`},
		"unsupported split": {base + `forbid (principal == Emulator::"aws", action, resource == Operation::"dynamodb:PutItem");`, `unknown name Operation::"dynamodb:PutItem"`},
		"name in condition": {base + `forbid (principal, action, resource) when { resource in Service::"typo" };`, `unknown name Service::"typo"`},
		"unknown type":      {base + `forbid (principal == Emulator::"aws", action, resource is Servise);`, "unknown entity type Servise"},
		"type in condition": {base + `forbid (principal == Emulator::"aws", action, resource) when { resource is Servise };`, "unknown entity type Servise"},
		"empty name":        {base + `forbid (principal == Emulator::"aws", action, resource == Service::"");`, "unknown name Service"},
		"evaluation error":  {base + `forbid (principal, action, resource) when { resource.tier == "x" };`, "cannot evaluate"},
		"tenka feature":     {base + `permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"browser.endpoints");`, "no tenka implementation"},
		"aws feature":       {base + `permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"stack.extension");`, "no aws implementation"},
		"serve only":        {`permit (principal == Emulator::"aws", action == Action::"serve", resource);`, "no emulator may provision"},
		"wildcard type":     {base + `forbid (principal == Emulator::"tenka", action, resource == ResourceType::"AWS::EC2::*");`, "unknown name ResourceType"},
		"open namespace":    {base + `forbid (principal == Emulator::"aws", action, resource in Service::"AWS::SNS");`, "no emulator may provision ResourceType::\"AWS::SNS::*\""},
		"oversized":         {base + strings.Repeat("// padding\n", 8<<10), "exceeds"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse("test.cedar", []byte(tc.document), universe)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error %v, want %q", err, tc.message)
			}
		})
	}
}

func TestMalformedResourceTypesHaveNoOwner(t *testing.T) {
	p := parse(t, base+ec2)
	if _, err := p.Default("AWS::EC2::VPC"); err == nil {
		t.Error("accepted a type as a namespace")
	}
	for _, kind := range []string{"", "Custom::", "Custom::Thing::Extra", "Custom::*", "custom::Thing", "AWS::EC2", "AWS::EC2::VPC::Extra", "aws::ec2::vpc", "AWS::EC2::*"} {
		if _, err := p.Provision(kind); err == nil {
			t.Errorf("accepted resource type %q", kind)
		}
	}
	if owner, err := p.Provision("Custom::Thing"); owner != AWS || err != nil {
		t.Errorf("custom resource type: %q %v", owner, err)
	}
}

func TestTableListsEveryDecision(t *testing.T) {
	rows, err := parse(t, base+ec2+`forbid (principal == Emulator::"tenka", action, resource == ResourceType::"AWS::IAM::Role");
permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"cloudfront.viewers");`).Table()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []Row{
		{"serve", "ec2", Tenka}, {"serve", "s3", AWS}, {"serve", "codebuild:CreateProject", AWS},
		{"provision", "AWS::EC2::*", Tenka}, {"provision", "AWS::S3::*", AWS}, {"provision", "AWS::IAM::Role", AWS}, {"expose", "cloudfront.viewers", AWS},
	} {
		if !slices.Contains(rows, want) {
			t.Errorf("missing %v in %v", want, rows)
		}
	}
	if len(rows) != len(universe.Services)+2+len(signingNames)+2 {
		t.Errorf("unexpected rows %v", rows)
	}
}
