package delegation

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go"
)

var universe = Universe{
	Services:   []string{"codebuild", "dynamodb", "ec2", "iam", "s3"},
	Others:     []string{"monitoring", "sns"},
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
	if _, err := p.Serve("sms"); err == nil {
		t.Error("accepted an unknown service")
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
		"syntax":            {"permit (", `unsupported syntax in delegation policy "test.cedar" at line:column 1:9`},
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
		"tenka feature":     {base + `permit (principal == Emulator::"tenka", action == Action::"expose", resource == Feature::"browser.endpoints");`, "no tenka implementation"},
		"aws feature":       {base + `permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"stack.extension");`, "no aws implementation"},
		"serve only":        {`permit (principal == Emulator::"aws", action == Action::"serve", resource);`, "no emulator may provision"},
		"wildcard type":     {base + `forbid (principal == Emulator::"tenka", action, resource == ResourceType::"AWS::EC2::*");`, "unknown name ResourceType"},
		"open namespace":    {base + `forbid (principal == Emulator::"aws", action, resource in Service::"AWS::SNS");`, "no emulator may provision ResourceType::\"AWS::SNS::*\""},
		"listed namespaces": {strings.Replace(base, `action in [Action::"serve", Action::"provision"]`, `action == Action::"serve"`, 1) + everySpace(), `no emulator may provision ResourceType::"*"`},
		"service as owner":  {base + `forbid (principal == Service::"s3", action, resource);`, `Service::"s3" cannot stand in the principal scope`},
		"service as action": {base + `forbid (principal, action == Service::"s3", resource);`, `Service::"s3" cannot stand in the action scope`},
		"wrong member type": {base + `forbid (principal, action, resource is Operation in Service::"s3");`, "statement at line 2 can never apply"},
		"served feature":    {base + `forbid (principal, action == Action::"serve", resource == Feature::"browser.endpoints");`, "statement at line 2 can never apply"},
		"bare namespace":    {base + `forbid (principal, action, resource == Service::"AWS::EC2");`, "statement at line 2 can never apply"},
		"operation inside":  {base + `forbid (principal, action, resource is Service) when { Operation::"codebuild:CreateProject" in resource };`, `no emulator may serve Service::"codebuild"`},
		"type inside":       {base + `forbid (principal, action, resource is Service) when { ResourceType::"AWS::EC2::Instance" in resource };`, `no emulator may serve Service::"ec2"`},
		"many mistakes":     {base + strings.Repeat(`forbid (principal, action, resource == Service::"typo");`, 12), "and 2 more"},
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

// everySpace permits provisioning only in the namespaces with a signing name.
func everySpace() string {
	var spaces []string
	for namespace := range signingNames {
		spaces = append(spaces, `Service::"`+namespace+`"`)
	}
	return `permit (principal == Emulator::"aws", action == Action::"provision", resource) when { resource in [` + strings.Join(spaces, ", ") + `] };`
}

func TestEachClauseNamesItsOwnKinds(t *testing.T) {
	names := map[string]string{"Emulator": "aws", "Action": "serve", "Service": "s3", "Operation": "codebuild:CreateProject", "Feature": "browser.endpoints", "ResourceType": "AWS::S3::Bucket"}
	refusal := func(document, message string) {
		t.Helper()
		if _, err := Parse("test.cedar", []byte(base+document), universe); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("%s: error %v, want %q", document, err, message)
		}
	}
	for kind, id := range names {
		name := kind + `::"` + id + `"`
		if kind != "Emulator" {
			message := name + " cannot stand in the principal scope"
			refusal(`forbid (principal == `+name+`, action, resource);`, message)
			refusal(`forbid (principal in `+name+`, action, resource);`, message)
			refusal(`forbid (principal is Emulator in `+name+`, action, resource);`, message)
			refusal(`forbid (principal is `+kind+`, action, resource);`, "entity type "+kind+" cannot stand in the principal scope")
		}
		if kind != "Action" {
			message := name + " cannot stand in the action scope"
			refusal(`forbid (principal, action == `+name+`, resource);`, message)
			refusal(`forbid (principal, action in `+name+`, resource);`, message)
			// The other names in the list make the statement apply.
			refusal(`forbid (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision", `+name+`], resource);`, message)
			refusal(`forbid (principal == Emulator::"tenka", action in [`+name+`, Action::"expose"], resource);`, message)
		}
		if kind == "Emulator" || kind == "Action" {
			message := name + " cannot stand in the resource scope"
			refusal(`forbid (principal, action, resource == `+name+`);`, message)
			refusal(`forbid (principal, action, resource in `+name+`);`, message)
			refusal(`forbid (principal, action, resource is Service in `+name+`);`, message)
			refusal(`forbid (principal, action, resource is `+kind+`);`, "entity type "+kind+" cannot stand in the resource scope")
			continue
		}
		parse(t, base+`forbid (principal == Emulator::"tenka", action, resource == `+name+`);`)
		parse(t, base+`forbid (principal == Emulator::"tenka", action, resource is `+kind+`);`)
	}
	parse(t, base+`forbid (principal is Emulator in Emulator::"tenka", action in [Action::"serve", Action::"expose"], resource) when { principal != Action::"serve" && action != Service::"s3" && !(resource is Emulator) };`)
}

// The limit cuts unknown names. A known name has at most three parts of 64
// characters and is printed whole.
func TestUnknownNamesAreCutToEightyBytes(t *testing.T) {
	long := strings.Repeat("fixtureMarker", 100)
	part := long[:64]
	for name, tc := range map[string]struct{ resource, message string }{
		"long name":         {`== Service::"` + long + `"`, `unknown name Service::"` + long[:80] + `…" in`},
		"long wide name":    {`== Service::"` + strings.Repeat("所", 400) + `"`, `unknown name Service::"` + strings.Repeat("所", 26) + `…" in`},
		"longest name":      {`== Service::"` + long[:80] + `"`, `unknown name Service::"` + long[:80] + `" in`},
		"long kind":         {`== ` + long + `::"x"`, `unknown name ` + long[:80] + `…::"x"`},
		"long entity type":  {`is ` + long, `unknown entity type ` + long[:80] + `… in`},
		"longest component": {`== ResourceType::"AWS::` + part + `::` + part + `"`, `no emulator may provision ResourceType::"AWS::` + part + `::` + part + `"`},
		"long component":    {`== ResourceType::"AWS::EC2::` + long[:65] + `"`, `unknown name ResourceType::"AWS::EC2::` + long[:65] + `" in`},
		"long namespace":    {`in Service::"AWS::` + long[:65] + `"`, `unknown name Service::"AWS::` + long[:65] + `" in`},
	} {
		_, err := Parse("test.cedar", []byte(base+`forbid (principal, action, resource `+tc.resource+`);`), universe)
		if err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: error %v, want %q", name, err, tc.message)
		}
	}
}

// No permitted condition fails, so give the evaluator one that does.
func TestAFailedEvaluationStopsTheStartup(t *testing.T) {
	p := parse(t, base)
	set, err := cedar.NewPolicySetFromBytes("test.cedar", []byte(base+`forbid (principal, action, resource == Service::"s3") when { resource["fixtureMarker\nsecond line"] == 1 };`))
	if err != nil {
		t.Fatal(err)
	}
	p.set = set
	_, err = p.Table()
	if want := `cannot evaluate the delegation policy statement at line 2 for serve Service::"s3"`; err == nil || err.Error() != want {
		t.Errorf("error %v, want %s", err, want)
	}
}

func TestErrorsNeverQuoteAnUnrelatedFile(t *testing.T) {
	for _, document := range []string{"fixtureMarker", "fixtureMarker = 1", `permit (principal, action, resource) fixtureMarker;`, `"fixtureMarker`, "permit (principal, action, resource) when { fixtureMarker };", "@fixtureMarker",
		"\"fixtureMarker", "permit (principal, action, resource) when { \"fixtureMarker\\q\" };", "permit (principal, action, resource) when { \"fixtureMarker\\u{zz}\" };", "fixtureMarker\x00", "/* fixtureMarker"} {
		if _, err := Parse("test.cedar", []byte(document), universe); err == nil || !strings.Contains(err.Error(), "at line:column 1:") || strings.Contains(err.Error(), "fixtureMarker") {
			t.Errorf("%q: error %v", document, err)
		}
	}
}

func TestPolicyKeepsItsOwnUniverse(t *testing.T) {
	shared := Universe{Services: slices.Clone(universe.Services), Others: slices.Clone(universe.Others), Operations: map[string][]string{"codebuild": {"CreateProject", "ListProjects"}}, Features: maps.Clone(universe.Features)}
	p, err := Parse("test.cedar", []byte(base), shared)
	if err != nil {
		t.Fatal(err)
	}
	before, err := p.Table()
	if err != nil {
		t.Fatal(err)
	}
	shared.Services[0], shared.Others[0], shared.Operations["codebuild"][0] = "sns", "oam", "StartBuild"
	delete(shared.Operations, "codebuild")
	clear(shared.Features)
	if after, err := p.Table(); err != nil || !slices.Equal(after, before) {
		t.Errorf("table changed to %v %v", after, err)
	}
	if _, err := p.Exposed("browser.endpoints"); err != nil {
		t.Error(err)
	}
	if _, err := p.Serve("monitoring"); err != nil {
		t.Error(err)
	}
}

func TestFurtherServicesFollowTheDocument(t *testing.T) {
	p := parse(t, base+strings.ReplaceAll(ec2, `Service::"ec2"`, `Service::"monitoring"`))
	rows, err := p.Table()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []Row{{"serve", "*", AWS}, {"serve", "monitoring", Tenka}, {"serve", "ec2", AWS}} {
		if !slices.Contains(rows, want) {
			t.Errorf("missing %v in %v", want, rows)
		}
	}
	if slices.ContainsFunc(rows, func(row Row) bool { return row.Resource == "sns" }) {
		t.Errorf("a service without a statement has a row in %v", rows)
	}
	for service, want := range map[string]Owner{"monitoring": Tenka, "sns": AWS} {
		if owner, err := p.Serve(service); owner != want || err != nil {
			t.Errorf("%s: %s %v, want %s", service, owner, err, want)
		}
	}
}

func TestMalformedResourceTypesHaveNoOwner(t *testing.T) {
	p := parse(t, base+ec2)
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
		{"serve", "*", AWS}, {"serve", "ec2", Tenka}, {"serve", "s3", AWS}, {"serve", "codebuild:CreateProject", AWS},
		{"provision", "*", AWS}, {"provision", "AWS::EC2::*", Tenka}, {"provision", "AWS::S3::*", AWS}, {"provision", "AWS::IAM::Role", AWS}, {"expose", "cloudfront.viewers", AWS},
	} {
		if !slices.Contains(rows, want) {
			t.Errorf("missing %v in %v", want, rows)
		}
	}
	if len(rows) != 1+len(universe.Services)+2+1+len(signingNames)+2 {
		t.Errorf("unexpected rows %v", rows)
	}
}
