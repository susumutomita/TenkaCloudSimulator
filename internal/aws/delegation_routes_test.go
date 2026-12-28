package aws

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/delegation"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const delegateAll = `permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);
`

func delegationFile(t *testing.T, document string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegation.cedar")
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func policyRoutes(t *testing.T, document string) ([]string, error) {
	t.Helper()
	policy, err := LoadDelegation(delegationFile(t, document))
	if err != nil {
		t.Fatal(err)
	}
	return DelegationRoutes(policy)
}

func move(service string) string {
	return `forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"` + service + `");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"` + service + `");
`
}

// Both configuration forms must build the same table. The emulator is not
// opened, so compare owners before the connection is made.
func TestDelegationPolicyMatchesRouteFlags(t *testing.T) {
	expose := `permit (principal == Emulator::"aws", action == Action::"expose", resource) when { resource in [Feature::"browser.endpoints", Feature::"cloudfront.viewers", Feature::"sts.assumed-roles"] };
permit (principal == Emulator::"tenka", action == Action::"expose", resource) when { resource in [Feature::"cloudformation.resources", Feature::"iam.policy-conditions", Feature::"wafv2.cloudfront"] };
`
	for name, tc := range map[string]struct {
		document string
		flags    []string
	}{
		"all aws":   {delegateAll, []string{"*=aws-emulator"}},
		"all tenka": {`permit (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision"], resource);`, []string{"*=tenka"}},
		"split services": {delegateAll + move("ssm") + move("iam"),
			[]string{"*=aws-emulator", "ssm=tenka", "iam=tenka"}},
		"project group": {delegateAll + move("ssm") + move("codebuild") + expose, []string{
			"*=aws-emulator", "ssm=tenka", "codebuild=tenka", "codebuild.projects=aws-emulator", "browser.endpoints=aws-emulator",
			"cloudfront.viewers=aws-emulator", "sts.assumed-roles=aws-emulator", "cloudformation.resources=tenka", "iam.policy-conditions=tenka", "wafv2.cloudfront=tenka"}},
		"whole service": {delegateAll + strings.ReplaceAll(move("codebuild"), "resource ==", "resource in"),
			[]string{"*=aws-emulator", "codebuild=tenka"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := policyRoutes(t, tc.document)
			if err != nil {
				t.Fatal(err)
			}
			if want := expandedRoutes(tc.flags); !slices.Equal(sortedRoutes(got), want) {
				t.Fatalf("policy routes\n%v\nwant\n%v", sortedRoutes(got), want)
			}
		})
	}
}

// Each case has a literal owner, so a change of the names that belong together
// cannot pass unnoticed. The condition does not depend on the request.
func TestDelegationPolicyKeepsNamesTogether(t *testing.T) {
	for condition, want := range map[string]delegation.Owner{
		`ResourceType::"AWS::Cognito::IdentityPool" in Service::"cognito-idp"`:  delegation.Tenka,
		`ResourceType::"AWS::ECR::PublicRepository" in Service::"ecr"`:          delegation.Tenka,
		`ResourceType::"AWS::ECR::PublicRepository" in Service::"AWS::ECR"`:     delegation.Tenka,
		`ResourceType::"AWS::StepFunctions::StateMachine" in Service::"states"`: delegation.Tenka,
		`Service::"AWS::ECR" in Service::"ecr"`:                                 delegation.AWS,
	} {
		guarded := strings.ReplaceAll(move("ssm"), ");", ") when { "+condition+" };")
		policy, err := LoadDelegation(delegationFile(t, delegateAll+guarded))
		if err != nil {
			t.Errorf("%s: %v", condition, err)
			continue
		}
		if owner, err := policy.Serve("ssm"); owner != want || err != nil {
			t.Errorf("%s: %s serves ssm, want %s, error %v", condition, owner, want, err)
		}
	}
}

// A team can group types in a list, as this document does.
func TestDelegationPolicyWithGroupedNames(t *testing.T) {
	types := `[ResourceType::"AWS::IAM::Role", ResourceType::"AWS::Lambda::Function",
   ResourceType::"AWS::S3::BucketPolicy"].contains(resource)`
	document := "// 担当の一覧。\n//   IAM ロール  追加の権限\n" + delegateAll +
		`forbid (principal == Emulator::"aws", action == Action::"provision", resource) when {
  ` + types + `
};
permit (principal == Emulator::"tenka", action == Action::"provision", resource) when {
  ` + types + `
};
permit (principal == Emulator::"aws", action == Action::"expose", resource) when {
  [Feature::"cloudfront.viewers", Feature::"browser.endpoints"].contains(resource)
};
`
	policy, err := LoadDelegation(delegationFile(t, document))
	if err != nil {
		t.Fatal(err)
	}
	for kind, want := range map[string]delegation.Owner{"AWS::IAM::Role": delegation.Tenka, "AWS::S3::BucketPolicy": delegation.Tenka, "AWS::S3::Bucket": delegation.AWS} {
		if owner, err := policy.Provision(kind); owner != want || err != nil {
			t.Errorf("%s: %s %v, want %s", kind, owner, err, want)
		}
	}
	for feature, want := range map[string]bool{"browser.endpoints": true, "cloudfront.viewers": true, "sts.assumed-roles": false} {
		if on, err := policy.Exposed(feature); on != want || err != nil {
			t.Errorf("%s: %t %v", feature, on, err)
		}
	}
}

func sortedRoutes(routes []string) []string {
	result := slices.Clone(routes)
	slices.Sort(result)
	return result
}

// Apply the documented wildcard rule: exact assignments win, and only
// services are expanded.
func expandedRoutes(flags []string) []string {
	exact := map[string]string{}
	for _, flag := range flags {
		name, owner, _ := strings.Cut(flag, "=")
		exact[name] = owner
	}
	if owner, ok := exact["*"]; ok {
		for _, service := range delegationUniverse().Services {
			if exact[service] == "" {
				exact[service] = owner
			}
		}
	}
	var result []string
	for name, owner := range exact {
		result = append(result, name+"="+owner)
	}
	return sortedRoutes(result)
}

func TestDelegationPolicySelectsNativeOwners(t *testing.T) {
	routes, err := policyRoutes(t, `permit (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision"], resource);`)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewServiceRoutes(routes, "")
	if err != nil {
		t.Fatal(err)
	}
	// The wildcard flag has its own list of services.
	wildcard, err := NewServiceRoutes([]string{"*=tenka"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(r.external, wildcard.external) || r.others || wildcard.others || r.browser || r.viewers {
		t.Fatalf("routes %v, want %v", r.external, wildcard.external)
	}
}

func TestThePolicyDecidesServicesThatTenkaDoesNotKnow(t *testing.T) {
	native := `permit (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision"], resource);`
	for name, tc := range map[string]struct {
		document string
		want     map[string]bool
	}{
		"the default is aws": {delegateAll + move("ssm") + move("kms"), map[string]bool{"monitoring": true, "newer-service": true, "ssm": false, "kms": false, "s3": true, "IoTSecuredTunneling": true}},
		"one is with aws": {native + `forbid (principal == Emulator::"tenka", action, resource == Service::"monitoring");
permit (principal == Emulator::"aws", action, resource == Service::"monitoring");`, map[string]bool{"monitoring": true, "newer-service": false, "sns": false, "kms": false, "s3": false}},
	} {
		flags, err := policyRoutes(t, tc.document)
		if err != nil {
			t.Fatal(err)
		}
		routes, err := assignRoutes(flags)
		if err != nil {
			t.Fatal(err)
		}
		for service, want := range tc.want {
			if got := routes.delegated(service); got != want {
				t.Errorf("%s: %s delegated: %v", name, service, got)
			}
			// Tenka's own key operations have no route.
			if got := routes.enabled(service); got != (want || routable(service)) {
				t.Errorf("%s: %s enabled: %v", name, service, got)
			}
		}
		for _, service := range []string{"", "*", "a/b", "CloudFormation", "STS", "Monitoring", "sts.assumed-roles", strings.Repeat("a", 65)} {
			if routes.delegated(service) || routes.enabled(service) {
				t.Errorf("%s: %q has an owner", name, service)
			}
		}
	}
	if (*ServiceRoutes)(nil).delegated("s3") {
		t.Error("no routes delegate s3")
	}
	for flag, message := range map[string]string{"monitering=aws-emulator": "invalid --aws-route", "monitoring=tenka": "tenka does not serve signed monitoring requests"} {
		if _, err := assignRoutes([]string{flag}); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("%s: %v", flag, err)
		}
	}
	flags, err := policyRoutes(t, delegateAll+move("monitoring"))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckServiceRoutes(flags); err == nil || err.Error() != "tenka does not serve signed monitoring requests" {
		t.Errorf("a policy gives tenka a service it lacks: %v", err)
	}
	if _, err := assignRoutes([]string{"monitoring=aws-emulator", "monitoring=aws-emulator"}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("a repeated route: %v", err)
	}
}

func TestDelegationPolicyRejectsImpossibleSplits(t *testing.T) {
	operation := `forbid (principal == Emulator::"aws", action, resource == Operation::"codebuild:CreateProject");
permit (principal == Emulator::"tenka", action, resource == Operation::"codebuild:CreateProject");
`
	group := `forbid (principal == Emulator::"aws", action, resource) when { resource is Operation };
permit (principal == Emulator::"tenka", action == Action::"serve", resource) when { resource is Operation };
`
	native := `permit (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision"], resource)`
	policy, err := LoadDelegation(delegationFile(t, native+";"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := policy.Table()
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, row := range rows {
		if namespace, ok := strings.CutSuffix(row.Resource, "::*"); ok {
			listed = append(listed, `Service::"`+namespace+`"`)
		}
	}
	other := ` unless { action == Action::"serve" || resource in [` + strings.Join(listed, ", ") + `] };`
	for name, tc := range map[string]struct{ document, message string }{
		"unlisted types": {native + `unless { action == Action::"provision" && !(resource in [` + strings.Join(listed, ", ") + `]) };
permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource)` + other, "tenka serves cloudformation and cannot leave * to aws"},
		"one operation":       {delegateAll + move("codebuild") + operation, "unsupported split: codebuild"},
		"group without owner": {delegateAll + group, "unsupported split: codebuild"},
		"stack resource": {delegateAll + `forbid (principal == Emulator::"aws", action, resource == ResourceType::"AWS::EC2::Instance");
permit (principal == Emulator::"tenka", action, resource == ResourceType::"AWS::EC2::Instance");`, "aws serves cloudformation and cannot leave AWS::EC2::Instance to tenka"},
		"stack namespace": {delegateAll + strings.ReplaceAll(move("ec2"), `action == Action::"serve", resource ==`, "action, resource in"), "cannot leave AWS::EC2::* to tenka"},
		"native stacks":   {delegateAll + move("cloudformation"), "tenka serves cloudformation and cannot leave"},
		"reversed split": {`permit (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision"], resource);
forbid (principal == Emulator::"tenka", action, resource == ResourceType::"AWS::IAM::Role");
permit (principal == Emulator::"aws", action, resource == ResourceType::"AWS::IAM::Role");`, "tenka serves cloudformation and cannot leave AWS::IAM::Role to aws"},
	} {
		t.Run(name, func(t *testing.T) {
			if routes, err := policyRoutes(t, tc.document); err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("routes %v, error %v, want %q", routes, err, tc.message)
			}
		})
	}
}

func TestLoadDelegationRejectsUnusableFiles(t *testing.T) {
	folder := t.TempDir()
	missing := filepath.Join(folder, "fixture\nsecond line.cedar")
	for path, message := range map[string]string{
		missing: fmt.Sprintf("delegation policy %q: ", missing),
		folder:  fmt.Sprintf("delegation policy %q: not a regular file", folder),
		delegationFile(t, delegateAll+strings.Repeat("// padding\n", 8<<10)):                                            "exceeds 65536 bytes",
		delegationFile(t, delegateAll+`forbid (principal == Emulator::"aws", action, resource == Service::"unknown");`): `Service::"unknown"`,
	} {
		_, err := LoadDelegation(path)
		if err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("error %v, want %q", err, message)
		}
		if path == missing && (strings.Count(err.Error(), "second line") != 1 || strings.Contains(err.Error(), "\n")) {
			t.Errorf("the message repeats the path: %q", err)
		}
	}
}

// watchedFile runs a change in front of one of the calls that read a file.
type watchedFile struct {
	*os.File
	change     func()
	calls, at  int
	laterParts int // reads that did not start at the beginning
}

func (f *watchedFile) step() {
	if f.calls++; f.calls == f.at {
		f.change()
	}
}

func (f *watchedFile) Stat() (os.FileInfo, error) {
	f.step()
	return f.File.Stat()
}

func (f *watchedFile) ReadAt(p []byte, offset int64) (int, error) {
	f.step()
	if offset > 0 {
		f.laterParts++
	}
	return f.File.ReadAt(p, offset)
}

func TestPolicyThatChangesDuringTheReadIsRefused(t *testing.T) {
	// Longer than one part of a read, with an owner at each end.
	complete := delegateAll + move("ssm") + strings.Repeat("// padding\n", 200) + move("ssm")
	other := strings.ReplaceAll(complete, "ssm", "sqs")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-time.Hour)
	// read changes the file in front of one call and returns the calls made.
	read := func(document string, keepTime bool, at int) (string, *watchedFile, error) {
		path := delegationFile(t, complete)
		check(os.Chtimes(path, past, past))
		file, err := os.Open(path)
		check(err)
		defer file.Close()
		watched := &watchedFile{File: file, at: at, change: func() {
			check(os.WriteFile(path, []byte(document), 0o600))
			if keepTime {
				check(os.Chtimes(path, past, past))
			}
		}}
		result, err := readUnchanged(watched)
		return string(result), watched, err
	}
	document, unchanged, err := read("", false, 0)
	if err != nil || document != complete {
		t.Fatalf("unchanged: %q %v", document, err)
	}
	if unchanged.laterParts < 2 {
		t.Fatalf("the file is read in %d calls", unchanged.calls)
	}
	refused := func(err error) bool { return err != nil && err.Error() == "the file changed while it was read" }
	for at := 2; at <= unchanged.calls; at++ {
		// Some file systems keep coarse times, so a new size alone must be enough.
		for name, document := range map[string]string{"cut short": delegateAll, "grown": complete + "// more\n", "emptied": ""} {
			if got, _, err := read(document, true, at); !refused(err) {
				t.Errorf("%s at call %d: %q %v", name, at, got, err)
			}
		}
		if got, _, err := read(other, false, at); !refused(err) {
			t.Errorf("same size at call %d: %q %v", at, got, err)
		}
		// With the old size and time, one finished document may be returned,
		// but never parts of two.
		if got, _, err := read(other, true, at); !refused(err) && (err != nil || got != complete && got != other) {
			t.Errorf("same size and time at call %d: %q %v", at, got, err)
		}
	}
}

// stubFile fails at a chosen step or reports a size that the content lacks.
type stubFile struct {
	reads []io.ReaderAt
	stats []func() (os.FileInfo, error)
}

func (f *stubFile) Stat() (os.FileInfo, error) {
	next := f.stats[0]
	f.stats = f.stats[1:]
	return next()
}

func (f *stubFile) ReadAt(p []byte, offset int64) (int, error) {
	if offset == 0 && len(f.reads) > 1 {
		defer func() { f.reads = f.reads[1:] }()
	}
	return f.reads[0].ReadAt(p, offset)
}

type failedRead struct{}

func (failedRead) ReadAt([]byte, int64) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestPolicyThatCannotBeReadIsRefused(t *testing.T) {
	complete := delegateAll + move("ssm")
	path := delegationFile(t, complete)
	good := func() (os.FileInfo, error) { return os.Stat(path) }
	gone := func() (os.FileInfo, error) { return nil, io.ErrClosedPipe }
	for name, tc := range map[string]struct {
		file *stubFile
		want error
	}{
		"first look":  {&stubFile{nil, []func() (os.FileInfo, error){gone}}, io.ErrClosedPipe},
		"first read":  {&stubFile{[]io.ReaderAt{failedRead{}, strings.NewReader(complete)}, []func() (os.FileInfo, error){good, good}}, io.ErrUnexpectedEOF},
		"second read": {&stubFile{[]io.ReaderAt{strings.NewReader(complete), failedRead{}}, []func() (os.FileInfo, error){good, good}}, io.ErrUnexpectedEOF},
		"second look": {&stubFile{[]io.ReaderAt{strings.NewReader(complete)}, []func() (os.FileInfo, error){good, gone}}, io.ErrClosedPipe},
		"short reads": {&stubFile{[]io.ReaderAt{strings.NewReader(delegateAll)}, []func() (os.FileInfo, error){good, good}}, nil},
	} {
		if document, err := readUnchanged(tc.file); err == nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: %q %v", name, document, err)
		}
	}
}

func TestWriteDelegationListsOwners(t *testing.T) {
	policy, err := LoadDelegation(delegationFile(t, delegateAll+move("ssm")+
		`permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"cloudfront.viewers");`))
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := WriteDelegation(&output, policy); err != nil {
		t.Fatal(err)
	}
	lines := map[string]bool{}
	for _, line := range strings.Split(output.String(), "\n") {
		lines[strings.Join(strings.Fields(line), " ")] = true
	}
	for _, want := range []string{"serve ssm tenka", "serve dynamodb aws", "serve codebuild:CreateProject aws", "provision AWS::EC2::* aws", "provision * aws", "expose cloudfront.viewers aws"} {
		if !lines[want] {
			t.Errorf("missing %q in\n%s", want, output.String())
		}
	}
	if strings.Count(output.String(), "expose") != 1 {
		t.Errorf("want only the route that is on\n%s", output.String())
	}
}

func TestDelegationTypesFollowThePolicy(t *testing.T) {
	sample, err := DefaultDelegation(false)
	if err != nil {
		t.Fatal(err)
	}
	// Operators start from this copy.
	if document, err := os.ReadFile(filepath.Join("..", "..", "docs", "aws-delegation.cedar")); err != nil || !bytes.Equal(document, defaultDelegation) {
		t.Errorf("docs/aws-delegation.cedar differs from the default policy: %v", err)
	}
	browser, err := DefaultDelegation(true)
	if err != nil {
		t.Fatal(err)
	}
	for policy, more := range map[*delegation.Policy][]string{sample: nil, browser: {"browser.endpoints=aws-emulator", "cloudfront.viewers=aws-emulator", "cognito.federation=tenka"}} {
		routes, err := DelegationRoutes(policy)
		if err == nil {
			err = CheckServiceRoutes(routes)
		}
		if err != nil {
			t.Fatalf("the default policy does not start: %v %v", routes, err)
		}
		optional := slices.DeleteFunc(routes, func(route string) bool { return !strings.Contains(route, ".") })
		want := slices.Sorted(slices.Values(append([]string{"codebuild.projects=aws-emulator", "iam.policy-conditions=tenka", "sts.assumed-roles=aws-emulator"}, more...)))
		if slices.Sort(optional); !slices.Equal(optional, want) {
			t.Errorf("optional routes: %v, want %v", optional, want)
		}
		for service, want := range map[string]delegation.Owner{"ssm": delegation.AWS, "codebuild": delegation.Tenka, "shield": delegation.AWS} {
			if owner, err := policy.Serve(service); err != nil || owner != want {
				t.Errorf("%s serves %s: %v", owner, service, err)
			}
		}
	}
	// Only a policy of the operator gives these types to Tenka, see "Fill gaps
	// in emulator stacks" in docs/aws-service-routing.md.
	explicit := []string{"AWS::ApiGateway::Method"}
	most := slices.DeleteFunc(slices.Clone(provision.Types), func(kind string) bool { return slices.Contains(explicit, kind) })
	if types, err := DelegationTypes(browser); err != nil || !slices.Equal(types, most) {
		t.Errorf("default policy for browsers: %v %v", types, err)
	}
	role := `forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::IAM::Role");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::IAM::Role");`
	for name, tc := range map[string]struct {
		document string
		want     []string
	}{
		"one type": {delegateAll + role, []string{"AWS::IAM::Role"}}, "none": {delegateAll, nil},
		"native stacks need no preparation": {`permit (principal == Emulator::"tenka", action in [Action::"serve", Action::"provision"], resource);`, nil},
	} {
		policy, err := LoadDelegation(delegationFile(t, tc.document))
		if err != nil {
			t.Fatal(err)
		}
		if types, err := DelegationTypes(policy); err != nil || !slices.Equal(types, tc.want) {
			t.Errorf("%s: %v %v", name, types, err)
		}
	}
	// The names of distributions need routes for browsers.
	most = slices.DeleteFunc(most, func(kind string) bool { return kind == "AWS::CloudFront::Distribution" })
	if types, err := DelegationTypes(sample); err != nil || !slices.Equal(types, most) {
		t.Errorf("default policy: %v %v", types, err)
	}
}
