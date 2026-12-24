package aws

import (
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// ec2Calls is a gateway with the catalog's EC2 kinds, called as the administrator.
func ec2Calls(t *testing.T) (ok func(action string, pairs ...string) string, refused func(code, action string, pairs ...string)) {
	t.Helper()
	_, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":"*","Resource":"*"}]}`)
	return func(action string, pairs ...string) string {
			t.Helper()
			return call(core.Administrator, 200, action, pairs...)
		}, func(code, action string, pairs ...string) {
			t.Helper()
			if body := call(core.Administrator, 400, action, pairs...); !strings.Contains(body, "<Code>"+code+"</Code>") {
				t.Fatal(action, pairs, body)
			}
		}
}

// Every version of a prefix list keeps its own entries, and a refused change
// makes none.
func TestEC2PrefixListVersionsKeepTheirEntries(t *testing.T) {
	ok, refused := ec2Calls(t)
	list := ec2Element(t, ok("CreateManagedPrefixList", "PrefixListName", "offices", "AddressFamily", "IPv4", "MaxEntries", "2",
		"Entry.1.Cidr", "10.1.0.0/16", "Entry.1.Description", "first", "Entry.2.Cidr", "10.2.0.0/16"), "prefixListId")
	entries := func(version string) (out []string) {
		t.Helper()
		pairs := []string{"PrefixListId", list}
		if version != "" {
			pairs = append(pairs, "TargetVersion", version)
		}
		for _, part := range strings.Split(ok("GetManagedPrefixListEntries", pairs...), "<cidr>")[1:] {
			out = append(out, strings.TrimSuffix(strings.SplitN(part, "/16<", 2)[0], ".0.0"))
		}
		return out
	}
	expect := func(version, want string) {
		t.Helper()
		if got := strings.Join(entries(version), " "); got != want {
			t.Fatalf("version %q has %q, want %q", version, got, want)
		}
	}
	change := []string{"PrefixListId", list, "CurrentVersion", "1", "AddEntry.1.Cidr", "10.3.0.0/16"}
	refused("InvalidParameterValue", "ModifyManagedPrefixList", change...) // three entries of two
	refused("InvalidParameterCombination", "ModifyManagedPrefixList", append([]string{"MaxEntries", "3"}, change...)...)
	refused("InvalidParameterValue", "ModifyManagedPrefixList", "PrefixListId", list, "RemoveEntry.1.Cidr", "10.9.0.0/16")
	ok("ModifyManagedPrefixList", append(change, "RemoveEntry.1.Cidr", "10.1.0.0/16")...)
	refused("IncorrectState", "ModifyManagedPrefixList", change...)
	ok("ModifyManagedPrefixList", "PrefixListId", list, "PrefixListName", "branches")
	expect("1", "10.1 10.2")
	expect("2", "10.2 10.3")
	refused("InvalidParameterValue", "GetManagedPrefixListEntries", "PrefixListId", list, "TargetVersion", "3")
	refused("InvalidParameterValue", "RestoreManagedPrefixListVersion", "PrefixListId", list, "PreviousVersion", "2", "CurrentVersion", "2")
	ok("RestoreManagedPrefixListVersion", "PrefixListId", list, "PreviousVersion", "1", "CurrentVersion", "2")
	refused("InvalidParameterValue", "ModifyManagedPrefixList", "PrefixListId", list, "MaxEntries", "1")
	ok("RestoreManagedPrefixListVersion", "PrefixListId", list, "PreviousVersion", "1", "CurrentVersion", "3")
	expect("4", "10.1 10.2")
	expect("2", "10.2 10.3")
	ok("DeleteManagedPrefixList", "PrefixListId", list)
	refused("InvalidPrefixListID.NotFound", "DescribeManagedPrefixLists", "PrefixListId.1", list)
}
