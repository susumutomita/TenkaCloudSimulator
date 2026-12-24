package arm

import (
	"bytes"
	"os"
	"testing"
)

// The embedded specification data must ship with its original license.
func TestSpecificationNoticesAreMirroredForRedistribution(t *testing.T) {
	original, err := os.ReadFile("../../../third_party/AZURE-REST-API-SPECS-NOTICES.txt")
	if err != nil {
		t.Fatal(err)
	}
	served, err := os.ReadFile("../../legal/assets/AZURE-REST-API-SPECS-NOTICES.txt")
	if err != nil || !bytes.Equal(original, served) {
		t.Fatal("the served notices must equal third_party/AZURE-REST-API-SPECS-NOTICES.txt")
	}
	for _, needle := range []string{"The MIT License (MIT)", "Copyright (c) 2017 Microsoft", "github.com/Azure/azure-rest-api-specs", "internal/azure/arm/models"} {
		if !bytes.Contains(original, []byte(needle)) {
			t.Fatalf("notice lacks %q", needle)
		}
	}
	for _, name := range embeddedModels() {
		model, err := loadModel(name)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(original, []byte(model.Source.Commit)) {
			t.Fatalf("notice does not name the pinned commit of %s", name)
		}
	}
}
