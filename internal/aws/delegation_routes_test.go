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
	"testing/iotest"
	"time"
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

// watchedFile runs a change between the first look at a file and the read, or
// between the read and the second look.
type watchedFile struct {
	*os.File
	beforeRead, afterRead func()
	stats                 int
}

func (f *watchedFile) Stat() (os.FileInfo, error) {
	if f.stats++; f.stats == 2 && f.afterRead != nil {
		f.afterRead()
	}
	info, err := f.File.Stat()
	if f.stats == 1 && f.beforeRead != nil {
		f.beforeRead()
	}
	return info, err
}

func TestPolicyThatChangesDuringTheReadIsRefused(t *testing.T) {
	complete := delegateAll + move("ssm")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Error(err)
		}
	}
	past := time.Now().Add(-time.Hour)
	overwrite := func(document string) func(string) {
		return func(path string) { check(os.WriteFile(path, []byte(document), 0o600)) }
	}
	// Some file systems keep coarse times, so a new size alone must be enough.
	overwriteAtTheSameTime := func(document string) func(string) {
		return func(path string) {
			overwrite(document)(path)
			check(os.Chtimes(path, past, past))
		}
	}
	for name, change := range map[string]func(path string){
		"cut short": overwriteAtTheSameTime(delegateAll),
		"grown":     overwriteAtTheSameTime(complete + "// more\n"),
		"emptied":   overwriteAtTheSameTime(""),
		"same size": overwrite(strings.ReplaceAll(complete, "ssm", "sqs")),
	} {
		for _, late := range []bool{false, true} {
			path := delegationFile(t, complete)
			check(os.Chtimes(path, past, past))
			file, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			watched := &watchedFile{File: file, beforeRead: func() { change(path) }}
			if late {
				watched.beforeRead, watched.afterRead = nil, watched.beforeRead
			}
			if document, err := readUnchanged(watched); err == nil || err.Error() != "the file changed while it was read" {
				t.Errorf("%s, after the read %t: %q %v", name, late, document, err)
			}
			check(file.Close())
		}
	}
	file, err := os.Open(delegationFile(t, complete))
	if err != nil {
		t.Fatal(err)
	}
	if document, err := readUnchanged(file); err != nil || string(document) != complete {
		t.Errorf("unchanged: %q %v", document, err)
	}
	check(file.Close())
}

// stubFile fails at a chosen step or reports a size that the content lacks.
type stubFile struct {
	io.Reader
	stats []func() (os.FileInfo, error)
}

func (f *stubFile) Stat() (os.FileInfo, error) {
	next := f.stats[0]
	f.stats = f.stats[1:]
	return next()
}

func TestPolicyThatCannotBeReadIsRefused(t *testing.T) {
	path := delegationFile(t, delegateAll+move("ssm"))
	good := func() (os.FileInfo, error) { return os.Stat(path) }
	gone := func() (os.FileInfo, error) { return nil, io.ErrClosedPipe }
	for name, tc := range map[string]struct {
		file *stubFile
		want error
	}{
		"first look":  {&stubFile{strings.NewReader(""), []func() (os.FileInfo, error){gone}}, io.ErrClosedPipe},
		"read":        {&stubFile{iotest.ErrReader(io.ErrUnexpectedEOF), []func() (os.FileInfo, error){good, good}}, io.ErrUnexpectedEOF},
		"second look": {&stubFile{strings.NewReader(delegateAll + move("ssm")), []func() (os.FileInfo, error){good, gone}}, io.ErrClosedPipe},
		"short read":  {&stubFile{strings.NewReader(delegateAll), []func() (os.FileInfo, error){good, good}}, nil},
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
