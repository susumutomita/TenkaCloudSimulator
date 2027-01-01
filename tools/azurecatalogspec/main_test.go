package main

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

func TestRustServesTheReviewedDefinitions(t *testing.T) {
	const path = "../../rust/generated/azure-catalog/bindings.json"
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := json.NewEncoder(&got).Encode(export()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(want, got.Bytes()) {
		t.Fatalf("%s differs from the Go definitions, see tools/azurecatalogspec/README.md", path)
	}
}
