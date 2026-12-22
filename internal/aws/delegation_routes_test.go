package aws

import (
	"bytes"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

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
permit (principal == Emulator::"tenka", action == Action::"expose", resource) when { resource in [Feature::"cloudformation.resources", Feature::"wafv2.cloudfront"] };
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
			"cloudfront.viewers=aws-emulator", "sts.assumed-roles=aws-emulator", "cloudformation.resources=tenka", "wafv2.cloudfront=tenka"}},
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
		delete(exact, "*")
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
	if !maps.Equal(r.external, wildcard.external) || r.browser || r.viewers {
		t.Fatalf("routes %v, want %v", r.external, wildcard.external)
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
	for message, path := range map[string]string{
		"no such file":        filepath.Join(t.TempDir(), "missing.cedar"),
		"not a regular file":  t.TempDir(),
		"exceeds 65536 bytes": delegationFile(t, delegateAll+strings.Repeat("// padding\n", 8<<10)),
		`Service::"unknown"`:  delegationFile(t, delegateAll+`forbid (principal == Emulator::"aws", action, resource == Service::"unknown");`),
	} {
		if _, err := LoadDelegation(path); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("error %v, want %q", err, message)
		}
	}
}

type replacedFile struct {
	io.Reader
	stat func() (os.FileInfo, error)
}

func (f replacedFile) Stat() (os.FileInfo, error) { return f.stat() }

func TestPolicyThatChangesDuringTheReadIsRefused(t *testing.T) {
	path := delegationFile(t, delegateAll+move("ssm"))
	stat := func(path string) func() (os.FileInfo, error) {
		return func() (os.FileInfo, error) { return os.Stat(path) }
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]replacedFile{
		"cut short": {strings.NewReader(delegateAll), stat(path)},
		"replaced":  {strings.NewReader(delegateAll + move("ssm")), stat(delegationFile(t, delegateAll+move("ssm")))},
		"removed":   {strings.NewReader(delegateAll + move("ssm")), stat(path + ".gone")},
		"broken":    {iotest.ErrReader(io.ErrUnexpectedEOF), stat(path)},
	} {
		if document, err := readUnchanged(info, file); err == nil {
			t.Errorf("%s: accepted %q", name, document)
		}
	}
	if document, err := readUnchanged(info, replacedFile{strings.NewReader(delegateAll + move("ssm")), stat(path)}); err != nil || string(document) != delegateAll+move("ssm") {
		t.Errorf("unchanged: %q %v", document, err)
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
	sample, err := LoadDelegation(filepath.Join("..", "..", "docs", "aws-delegation.cedar"))
	if err != nil {
		t.Fatal(err)
	}
	if routes, err := DelegationRoutes(sample); err != nil || slices.Contains(routes, "cloudformation=tenka") {
		t.Fatalf("the sample policy does not start: %v %v", routes, err)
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
	if types, err := DelegationTypes(sample); err != nil || !slices.Equal(types, provision.Types) {
		t.Errorf("sample policy: %v %v", types, err)
	}
}
