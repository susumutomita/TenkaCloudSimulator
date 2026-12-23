package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const docsDirectory = "../../server/apidocs/catalog"

// Every REST operation of every service has its own entry in the reference, and
// the values that the entry fills in are enough to route an unsigned Send to
// that operation.
func TestReferenceDefaultsRouteEveryRESTOperation(t *testing.T) {
	h := newHarness(t)
	documents := h.engine.OpenAPI()
	services, operations := 0, 0
	for _, b := range h.engine.bindings {
		if b.model.Metadata.Protocol != "rest-json" {
			continue
		}
		services++
		found := map[string]bool{}
		for path, methods := range documents[b.spec.Model]["paths"].(map[string]any) {
			for method, raw := range methods.(map[string]any) {
				operation := raw.(map[string]any)
				name := strings.TrimPrefix(operation["operationId"].(string), b.spec.Model)
				if b.ops[name] == nil {
					continue // The media endpoints of Kinesis Video Streams have their own hosts.
				}
				target, _, _ := strings.Cut(path, "#")
				// Amazon IVS shares one signing name: the type in the ARN picks the tag operation.
				if b.spec.Model == "ivs-realtime" {
					target = strings.Replace(target, "{resourceArn}", "arn:aws:ivs:us-east-1:000000000000:stage%2Fx", 1)
				}
				r := httptest.NewRequest(strings.ToUpper(method), regexp.MustCompile(`{[^}]*}`).ReplaceAllString(target, "x"), nil)
				if h.engine.Owns(r) {
					t.Errorf("%s: an unsigned request without the header is routed", operation["operationId"])
				}
				query := r.URL.Query()
				for _, raw := range operation["parameters"].([]any) {
					parameter := raw.(map[string]any)
					schema := parameter["schema"].(map[string]any)
					value, filled := schema["default"].(string)
					if !filled || parameter["required"] != true || parameter["example"] != value || fmt.Sprint(schema["enum"]) != "["+value+"]" {
						continue
					}
					if parameter["in"] == "header" {
						r.Header.Set(parameter["name"].(string), value)
					} else {
						query.Set(parameter["name"].(string), value)
					}
				}
				r.URL.RawQuery = query.Encode()
				owner, op, _, failure := h.engine.resolve(r)
				if !h.engine.Owns(r) || failure != nil || owner != b || op.Name != name {
					t.Errorf("%s: %s %s does not reach it (%v)", operation["operationId"], r.Method, r.URL, failure)
				}
				found[name] = true
			}
		}
		for name := range b.ops {
			if operations++; !found[name] {
				t.Errorf("%s has no entry for %s", b.spec.Model, name)
			}
		}
	}
	if services < 120 || operations < 1000 {
		t.Fatalf("only %d operations of %d services were checked", operations, services)
	}
}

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

// Every JSON protocol reference documents each denial with the status and
// code the engine sends for that operation. A model whose API reference gives
// a denial HTTP 400, for every operation or only for some, documents that
// status instead of the generic 403.
func TestServedReferenceDocumentsTheAccessDeniedStatusTheEngineSends(t *testing.T) {
	h := newHarness(t)
	documents := h.engine.OpenAPI()
	var overridden []string
	for _, b := range h.engine.bindings {
		if b.model.Metadata.Protocol != "json" {
			continue
		}
		paths := documents[b.spec.Model]["paths"].(map[string]any)
		item, _ := paths["/"].(map[string]any)
		post, _ := item["post"].(map[string]any)
		if post == nil {
			t.Fatalf("%s: no POST / entry in the served reference", b.spec.Model)
		}
		responses := post["responses"].(map[string]any)
		forbidden, badRequest := false, false
		denied := map[string][]string{}
		for i := range b.spec.Ops {
			op := &b.spec.Ops[i]
			w := httptest.NewRecorder()
			h.engine.fail(w, b, op, &fault{kind: "denied", message: "denied"})
			var body map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			code, _ := body["__type"].(string)
			code = code[strings.LastIndex(code, "#")+1:]
			if code == "" || accessDeniedIsBadRequest(b.spec.Model) && code != "AccessDeniedException" {
				t.Fatalf("%s %s: unexpected denial %d %s", b.spec.Model, op.Name, w.Code, w.Body)
			}
			if w.Code == 403 && code == "AccessDeniedException" {
				forbidden = true
			}
			if w.Code != 403 {
				badRequest = true
			}
			denied[strconv.Itoa(w.Code)] = append(denied[strconv.Itoa(w.Code)], op.Name)
			documented := []map[string]any{responses}
			if native, ok := paths["/#"+op.Name].(map[string]any); ok {
				documented = append(documented, native["post"].(map[string]any)["responses"].(map[string]any))
			}
			for _, responses := range documented {
				status, _ := responses[strconv.Itoa(w.Code)].(map[string]any)
				text, _ := status["description"].(string)
				if !strings.Contains(text, code) {
					t.Errorf("%s %s: the engine answers a denial with %d %s but the served reference documents %v", b.spec.Model, op.Name, w.Code, code, slices.Sorted(maps.Keys(responses)))
				}
			}
		}
		for status, entry := range responses {
			text := fmt.Sprint(entry.(map[string]any)["description"])
			if _, listed, ok := strings.Cut(text, "evaluation for "); ok && !slices.Equal(strings.Split(strings.TrimSuffix(listed, "."), ", "), slices.Sorted(slices.Values(denied[status]))) {
				t.Errorf("%s: the served reference lists the %s denial for %s, the engine sends it for %v", b.spec.Model, status, listed, denied[status])
			}
		}
		if entry, ok := responses["403"].(map[string]any); ok && !forbidden && strings.Contains(fmt.Sprint(entry["description"]), "AccessDeniedException") {
			t.Errorf("%s: the served reference documents AccessDeniedException as 403, the engine sends no such denial", b.spec.Model)
		}
		if badRequest {
			overridden = append(overridden, b.spec.Model)
		}
	}
	slices.Sort(overridden)
	if want := []string{"cloud9", "discovery", "ecs", fraudService, gaModel, fwModel, "kendra", "keyspaces", "kinesis", "license-manager", "lightsail", "mgh", odbModel, "organizations", pcModel, smsModel, arcClusterModel, "service-quotas", ssoModel, "swf", "timestream-query", "timestream-write", "transfer", "workspaces"}; !slices.Equal(overridden, want) {
		t.Fatalf("models with a non-403 denial %v, want %v", overridden, want)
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
