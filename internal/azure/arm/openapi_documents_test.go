package arm

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestReferenceDocumentsAreComplete renders every document of the API
// reference: it lists the operations of the index, and what it refers to is
// in it.
func TestReferenceDocumentsAreComplete(t *testing.T) {
	files := newHarness(t).engine.Reference()
	var index []struct {
		Model      string
		Operations int
	}
	read := func(name string, out any) {
		t.Helper()
		data, err := json.Marshal(files[name]())
		if err == nil {
			err = json.Unmarshal(data, out)
		}
		if err != nil {
			t.Fatal(name, err)
		}
	}
	read("index.json", &index)
	if len(index) == 0 || len(index) != len(files)-1 {
		t.Fatalf("the index has %d of %d documents", len(index), len(files)-1)
	}
	for _, entry := range index {
		var document struct {
			Paths      map[string]map[string]any
			Components struct{ Schemas map[string]any }
		}
		read(entry.Model+".json", &document)
		operations := 0
		for _, item := range document.Paths {
			operations += len(item)
		}
		if operations != entry.Operations {
			t.Errorf("%s: %d operations, the index has %d", entry.Model, operations, entry.Operations)
		}
		var follow func(any)
		follow = func(node any) {
			switch node := node.(type) {
			case map[string]any:
				if ref, ok := node["$ref"].(string); ok {
					if _, ok := document.Components.Schemas[strings.TrimPrefix(ref, "#/components/schemas/")]; !ok {
						t.Errorf("%s: %s is missing", entry.Model, ref)
					}
				}
				for _, child := range node {
					follow(child)
				}
			case []any:
				for _, child := range node {
					follow(child)
				}
			}
		}
		for _, item := range document.Paths {
			for _, operation := range item {
				follow(operation)
			}
		}
		follow(document.Components.Schemas)
	}
}
