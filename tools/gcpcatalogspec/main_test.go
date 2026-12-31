package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestPinnedInventoryAndLifecycle(t *testing.T) {
	specs, err := export()
	if err != nil {
		t.Fatal(err)
	}
	var counts [4]int
	candidates := map[string]bool{}
	for _, a := range specs {
		for method, b := range a["Bindings"].(map[string]fields) {
			id := a["Key"].(string) + ":" + method
			index := 0
			if b["Hooks"] != nil {
				index++
			}
			if b["CollectionHooks"] != nil {
				index += 2
			}
			counts[index]++
			if (b["DefinitionOnly"] == true) != (index == 0) {
				t.Fatalf("inconsistent selection for %s", id)
			}
			if index == 0 {
				candidates[id] = true
			}
		}
	}
	if len(specs) != 43 || counts != [4]int{616, 146, 17, 11} {
		t.Fatalf("APIs %d, bindings %v", len(specs), counts)
	}
	steps, err := fixture()
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]any{"bindings": specs, "steps": steps} {
		path := "../../rust/generated/gcp-catalog/" + name + ".json"
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := json.NewEncoder(&got).Encode(value); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(want, got.Bytes()) {
			t.Fatalf("%s differs from the Go catalog, see tools/gcpcatalogspec/README.md", path)
		}
	}
	if len(steps) != 7 {
		t.Fatalf("got %d steps", len(steps))
	}
	for i, s := range steps {
		if !candidates[s.Request.Operation] || s.Status != 200 {
			t.Fatalf("step %d: %+v", i, s.Request)
		}
		if i >= 5 {
			if len(s.Resources) != 0 {
				t.Fatal("resource survived deletion")
			}
			continue
		}
		if len(s.Resources) != 1 {
			t.Fatalf("step %d: %d resources", i, len(s.Resources))
		}
		expected, generation := "first", int64(1)
		if i >= 3 {
			expected, generation = "second", 2
		}
		r := s.Resources[0]
		var doc map[string]any
		if err := json.Unmarshal(r.Document, &doc); err != nil || doc["description"] != expected || r.Generation != generation {
			t.Fatalf("step %d: %+v", i, r)
		}
		if strings.HasSuffix(s.Request.Operation, ".get") && string(s.Response) != string(r.Document) {
			t.Fatalf("readback differs at step %d", i)
		}
	}
	if string(steps[6].Response) != `{"exclusions":[]}` {
		t.Fatalf("final list: %s", steps[6].Response)
	}
}
