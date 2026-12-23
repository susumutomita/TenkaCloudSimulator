package catalog

import (
	"bytes"
	"os"
	"testing"
)

// The embedded discovery data must ship with its original license.
func TestDiscoveryNoticesAreMirroredForRedistribution(t *testing.T) {
	original, err := os.ReadFile("../../../third_party/GOOGLE-DISCOVERY-NOTICES.txt")
	if err != nil {
		t.Fatal(err)
	}
	served, err := os.ReadFile("../../legal/assets/GOOGLE-DISCOVERY-NOTICES.txt")
	if err != nil || !bytes.Equal(original, served) {
		t.Fatal("the served discovery notices must equal third_party/GOOGLE-DISCOVERY-NOTICES.txt")
	}
	for _, needle := range []string{"Apache License", "google-api-python-client 2.199.0", "internal/gcp/catalog/models"} {
		if !bytes.Contains(original, []byte(needle)) {
			t.Fatalf("notice lacks %q", needle)
		}
	}
}
