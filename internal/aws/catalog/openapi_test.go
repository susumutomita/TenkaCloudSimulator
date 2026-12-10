package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const docsDirectory = "../../server/apidocs/catalog"

// The served API reference must be regenerated from the embedded models.
func TestServedReferenceMatchesEmbeddedOfficialModels(t *testing.T) {
	h := newHarness(t)
	documents := h.engine.OpenAPI()
	index := []map[string]any{}
	for _, d := range h.engine.Describe() {
		index = append(index, map[string]any{"model": d.Model, "title": d.Title, "protocol": d.Protocol, "operations": len(d.Operations), "official": d.Official})
	}
	want := map[string][]byte{}
	for model, document := range documents {
		data, err := json.MarshalIndent(document, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		want[model+".json"] = append(data, '\n')
	}
	data, _ := json.MarshalIndent(index, "", " ")
	want["index.json"] = append(data, '\n')
	if os.Getenv("CATALOG_WRITE_DOCS") == "1" {
		_ = os.RemoveAll(docsDirectory)
		if err := os.MkdirAll(docsDirectory, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, data := range want {
			if err := os.WriteFile(filepath.Join(docsDirectory, name), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	entries, err := os.ReadDir(docsDirectory)
	if err != nil || len(entries) != len(want) {
		t.Fatalf("served reference is stale; run CATALOG_WRITE_DOCS=1 go test ./internal/aws/catalog -run TestServedReference (%v)", err)
	}
	for name, data := range want {
		got, err := os.ReadFile(filepath.Join(docsDirectory, name))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s is stale; regenerate the catalog reference", name)
		}
	}
	for model, document := range documents {
		if document["openapi"] != "3.1.0" || len(document["paths"].(map[string]any)) == 0 {
			t.Fatalf("%s reference incomplete", model)
		}
	}
}

// A model whose API reference documents AccessDeniedException as HTTP 400
// answers every denial with 400, and its served reference documents that
// status instead of the generic 403.
func TestServedReferenceDocumentsTheAccessDeniedStatusTheEngineSends(t *testing.T) {
	h := newHarness(t)
	documents := h.engine.OpenAPI()
	var overridden []string
	for _, b := range h.engine.bindings {
		if !accessDeniedIsBadRequest(b.spec.Model) {
			continue
		}
		overridden = append(overridden, b.spec.Model)
		var post map[string]any
		for path, item := range documents[b.spec.Model]["paths"].(map[string]any) {
			if path == "/" {
				post = item.(map[string]any)["post"].(map[string]any)
			}
		}
		if post == nil {
			t.Fatalf("%s: no POST / entry in the served reference", b.spec.Model)
		}
		responses := post["responses"].(map[string]any)
		for i := range b.spec.Ops {
			op := &b.spec.Ops[i]
			w := httptest.NewRecorder()
			h.engine.fail(w, b, op, &fault{kind: "denied", message: "denied"})
			var body map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if code, _ := body["__type"].(string); !strings.HasSuffix(code, "AccessDeniedException") {
				t.Fatalf("%s %s: a denial must be AccessDeniedException, got %d %s", b.spec.Model, op.Name, w.Code, w.Body)
			}
			documented, _ := responses[strconv.Itoa(w.Code)].(map[string]any)
			if text, _ := documented["description"].(string); !strings.Contains(text, "AccessDeniedException") {
				t.Errorf("%s %s: the engine answers a denial with %d but the served reference documents %v", b.spec.Model, op.Name, w.Code, slices.Sorted(maps.Keys(responses)))
			}
			if forbidden, ok := responses["403"].(map[string]any); ok && w.Code != 403 && strings.Contains(fmt.Sprint(forbidden["description"]), "AccessDeniedException") {
				t.Errorf("%s %s: the served reference documents AccessDeniedException as 403, the engine sends %d", b.spec.Model, op.Name, w.Code)
			}
		}
	}
	slices.Sort(overridden)
	if want := []string{gaModel, "license-manager", "lightsail", "organizations", arcClusterModel, "service-quotas"}; !slices.Equal(overridden, want) {
		t.Fatalf("overridden models %v, want %v", overridden, want)
	}
}

// The embedded official model data must ship with its original notices.
func TestBotocoreNoticesAreMirroredForRedistribution(t *testing.T) {
	original, err := os.ReadFile("../../../third_party/BOTOCORE-NOTICES.txt")
	if err != nil {
		t.Fatal(err)
	}
	served, err := os.ReadFile("../../legal/assets/BOTOCORE-NOTICES.txt")
	if err != nil || !bytes.Equal(original, served) {
		t.Fatal("the served botocore notices must equal third_party/BOTOCORE-NOTICES.txt")
	}
	for _, needle := range []string{"Apache License", "Botocore\nCopyright 2012-2022 Amazon.com", "botocore 1.41.6"} {
		if !bytes.Contains(original, []byte(needle)) {
			t.Fatalf("notice lacks %q", needle)
		}
	}
}

const servicesDocument = "../../../docs/aws-catalog-services.md"

// The service table is generated from the same descriptors as capabilities.
func TestServiceTableMatchesReviewedSpecifications(t *testing.T) {
	h := newHarness(t)
	var b strings.Builder
	b.WriteString("# AWS service catalog: services\n\nGenerated from the reviewed specifications by `CATALOG_WRITE_DOCS=1 go test ./internal/aws/catalog`. Every other official operation of each service returns HTTP 501 `UnknownOperationException`.\n\n")
	b.WriteString("| Service | Issues | Protocol | Implemented / official operations | Implemented operations | Bounds |\n| --- | --- | --- | --- | --- | --- |\n")
	for _, d := range h.engine.Describe() {
		issues := []string{}
		for _, issue := range d.Issues {
			issues = append(issues, fmt.Sprintf("#%d", issue))
		}
		fmt.Fprintf(&b, "| %s (`%s`) | %s | %s | %d / %d | %s | %s |\n", d.Title, d.Model, strings.Join(issues, ", "), d.Protocol,
			len(d.Operations), d.Official, strings.Join(d.Operations, ", "), strings.ReplaceAll(strings.Join(d.Bounds, " "), "|", "\\|"))
	}
	want := []byte(b.String())
	if os.Getenv("CATALOG_WRITE_DOCS") == "1" {
		if err := os.WriteFile(servicesDocument, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(servicesDocument)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("docs/aws-catalog-services.md is stale; run CATALOG_WRITE_DOCS=1 go test ./internal/aws/catalog")
	}
}
