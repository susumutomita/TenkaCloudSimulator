package catalog

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Entities found in one text, as Type "Text", with offsets that must cut the
// same text out of the input when they count code points.
func medicalFound(t *testing.T, text string, entities []any) []string {
	t.Helper()
	found, runes := []string{}, []rune(text)
	for i, item := range entities {
		e := item.(map[string]any)
		begin, _ := e["BeginOffset"].(json.Number).Int64()
		end, _ := e["EndOffset"].(json.Number).Int64()
		if string(runes[begin:end]) != e["Text"] || fmt.Sprintf("%v %v %v %v", e["Id"], e["Score"], e["Category"], e["Traits"]) != fmt.Sprintf("%d 1 PROTECTED_HEALTH_INFORMATION []", i) {
			t.Fatalf("entity %v", e)
		}
		found = append(found, fmt.Sprintf("%s %q", e["Type"], e["Text"]))
	}
	return found
}

func TestComprehendMedicalDetectsWrittenPHI(t *testing.T) {
	m := newMedicalTest(t)
	const note = "Synthétique. Name: Jane Doe DOB: 01/02/1990 Age: 36 MRN: A-123 Tel 555-0100\nA 48-year-old teacher of Seattle saw Dr. O'Brien on Dec 23, 2026; www.example.org/2026-12-23, a@example.org. BP 120/80, call 911."
	want := `[NAME "Jane Doe" DATE "01/02/1990" AGE "36" ID "A-123" PHONE_OR_FAX "555-0100" AGE "48" NAME "O'Brien" DATE "Dec 23, 2026" URL "www.example.org/2026-12-23" EMAIL "a@example.org"]`
	r := m.call("DetectPHI", map[string]any{"Text": note})
	expect(t, r, 200, "")
	if found := medicalFound(t, note, r.body["Entities"].([]any)); fmt.Sprint(found) != want || r.body["ModelVersion"] != medicalPHIVersion {
		t.Fatalf("found %v by %v", found, r.body["ModelVersion"])
	}
	expect(t, m.call("DetectPHI", map[string]any{"Text": strings.Repeat("é", 10001)}), 400, "TextSizeLimitExceededException")
	expect(t, m.call("DetectPHI", map[string]any{"Text": strings.Repeat("a", 20001)}), 400, "TextSizeLimitExceededException")
	expect(t, m.call("DetectPHI", map[string]any{"Text": "a \ufffd b"}), 400, "InvalidEncodingException")
	m.policy.deny["comprehendmedical:DetectPHI"] = true
	expect(t, m.call("DetectPHI", map[string]any{"Text": note}), 403, "AccessDeniedException")

	s3 := newComprehendS3()
	m.engine.cfg.ComprehendMedicalS3 = s3.hook
	s3.put("clinical-notes/in/a/note.txt", note)
	s3.put("clinical-notes/in/b/note.txt", "Nothing here.")
	s3.put("clinical-notes/in/long.txt", strings.Repeat("a", medicalFileBytes+1))
	s3.put("clinical-notes/in/raw.bin", "\xff")
	describe := func(id string) map[string]any {
		return m.call("DescribePHIDetectionJob", map[string]any{"JobId": id}).body["ComprehendMedicalAsyncJobProperties"].(map[string]any)
	}
	read := func(key string) (out map[string]any) {
		data, ok := s3.get("clinical-results/" + key)
		d := json.NewDecoder(strings.NewReader(string(data)))
		d.UseNumber()
		if err := d.Decode(&out); !ok || err != nil {
			t.Fatalf("%s: %v %v", key, ok, err)
		}
		return out
	}
	id := m.start("PHIDetection", map[string]any{"ClientRequestToken": "once", "OutputDataConfig": map[string]any{"S3Bucket": "clinical-results", "S3Key": "out"}})
	job := describe(id)
	directory := "out/000000000000-PHIDetection-" + id + "/"
	if job["JobStatus"] != "PARTIAL_SUCCESS" || job["ModelVersion"] != medicalPHIVersion || job["OutputDataConfig"].(map[string]any)["S3Key"] != directory || job["ManifestFilePath"] != "s3://clinical-results/"+directory+"manifest.json" {
		t.Fatalf("job %v", job)
	}
	if found := medicalFound(t, note, read(directory + "a/note.txt.out")["Entities"].([]any)); fmt.Sprint(found) != want {
		t.Fatalf("job found %v", found)
	}
	summary := read(directory + "manifest.json")["Summary"].(map[string]any)
	if fmt.Sprintf("%v %v %v %v", summary["Status"], summary["InputFileCount"], summary["SuccessFilesCount"], summary["UnprocessedFilesCount"]) != "PARTIAL_SUCCESS 4 2 2" {
		t.Fatalf("summary %v", summary)
	}
	left := read(str(summary["UnprocessedFilesListLocation"]))["Files"].([]any)
	if left[0].(map[string]any)["ErrorCode"] != "TextSizeLimitExceededException" || left[1].(map[string]any)["Input"] != "in/raw.bin" {
		t.Fatalf("unprocessed %v", left)
	}
	if strings.Contains(m.dump(), "Jane") {
		t.Fatal("the job row holds text of the input")
	}

	// A replay runs nothing again, and a refused write leaves a FAILED job that names no output.
	calls := s3.count()
	if again := m.start("PHIDetection", map[string]any{"ClientRequestToken": "once", "OutputDataConfig": map[string]any{"S3Bucket": "clinical-results", "S3Key": "out"}}); again != id || s3.count() != calls {
		t.Fatalf("replay %s made %d S3 calls", again, s3.count()-calls)
	}
	s3.deny["denied-results"] = true
	failed := describe(m.start("PHIDetection", map[string]any{"OutputDataConfig": map[string]any{"S3Bucket": "denied-results"}}))
	if failed["JobStatus"] != "FAILED" || failed["Message"] != "Access denied to denied-results" || failed["ManifestFilePath"] != nil || failed["ModelVersion"] != nil {
		t.Fatalf("refused write %v", failed)
	}
}
