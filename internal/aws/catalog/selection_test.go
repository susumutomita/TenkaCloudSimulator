package catalog

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The extractor input must list exactly the reviewed operations so the
// embedded official subset can never contain an unbound operation.
func TestSelectionMatchesReviewedSpecifications(t *testing.T) {
	want := map[string][]string{}
	for _, service := range Services() {
		for _, op := range service.Ops {
			want[service.Model] = append(want[service.Model], op.Name)
		}
		sort.Strings(want[service.Model])
	}
	if os.Getenv("CATALOG_WRITE_SELECTION") == "1" {
		data, _ := json.MarshalIndent(want, "", "  ")
		if err := os.WriteFile("selection.json", append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile("selection.json")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string][]string
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selection.json is stale; run CATALOG_WRITE_SELECTION=1 go test ./internal/aws/catalog -run TestSelection and tools/awsmodels/extract.py")
	}
}

// Only the models in the table of the extractor come from the newer botocore.
func TestModelVersionsFollowTheExtractor(t *testing.T) {
	source, err := os.ReadFile("../../../tools/awsmodels/extract.py")
	table := regexp.MustCompile(`(?s)\nPINNED = '([^']+)'.*\nNEWER = dict\.fromkeys\(\((.+?)\), '([^']+)'\)`).FindStringSubmatch(string(source))
	if err != nil || table == nil {
		t.Fatal("no table of versions", err)
	}
	for _, name := range embeddedModels() {
		want := table[1]
		if strings.Contains(table[2], "'"+name+"'") {
			want = table[3]
		}
		if model, err := loadModel(name); err != nil || model.Source.Version != want {
			t.Fatalf("%s is not from botocore %s: %v", name, want, err)
		}
	}
}
