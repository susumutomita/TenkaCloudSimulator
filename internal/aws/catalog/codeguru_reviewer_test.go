package catalog

import (
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

const cgrApp = `# password = "comment"
import subprocess
password = "synthetic"
text = "eval(x) shell=True"
def run(command, seen=[]):
    try:
        subprocess.run(command, shell=True)
        eval(command)
    except:
        pass
`

// The operator supplies an existing association, a review reports the lines
// that the simulator's own rules match on the branch, and a disassociated
// repository keeps its reviews but takes no new one.
func TestCodeGuruReviewerReviewsABranchOfAnAssociatedRepository(t *testing.T) {
	h := newHarness(t, codeCommit, codeGuruReviewer)
	put := func(branch, path, text, parent string) string {
		t.Helper()
		input := map[string]any{"repositoryName": "shop", "branchName": branch, "filePath": path, "fileContent": base64.StdEncoding.EncodeToString([]byte(text))}
		if parent != "" {
			input["parentCommitId"] = parent
		}
		r := h.json1("codecommit", "PutFile", input)
		expect(t, r, 200, "")
		return str(r.body["commitId"])
	}
	call := func(method, path string, input any) reply { return h.rest("codeguru-reviewer", method, path, input) }
	associate := func() (CodeGuruAssociation, error) {
		return h.engine.SupplyCodeGuruAssociation(t.Context(), CodeGuruAssociation{Region: "us-east-1", RepositoryName: "shop"})
	}
	refused := func(err error, status int) {
		t.Helper()
		var control *ControlError
		if !errors.As(err, &control) || control.Status != status {
			t.Fatalf("control answered %v, not %d", err, status)
		}
	}
	_, err := associate()
	refused(err, 404)
	repository := h.json1("codecommit", "CreateRepository", map[string]any{"repositoryName": "shop"})
	expect(t, repository, 200, "")
	put("main", "docs/Other.java", "class Other { boolean is(String s) { return s == \"x\"; } }\n", put("main", "src/app.py", cgrApp, put("main", "src/util.py", "x = 1\n", "")))
	supplied, err := associate()
	if err != nil {
		t.Fatal(err)
	}
	_, err = associate()
	refused(err, 409)
	expect(t, call("POST", "/associations", map[string]any{"Repository": map[string]any{"CodeCommit": map[string]any{"Name": "shop"}}}), 501, "UnknownOperationException")
	association := supplied.AssociationARN
	described := call("GET", "/associations/"+url.PathEscape(association), nil)
	if expect(t, described, 200, ""); lookupPath(described.body, "RepositoryAssociation.State") != "Associated" {
		t.Fatalf("association %s", described.raw)
	}

	review := func(name, branch string, types ...any) reply {
		kind := map[string]any{"RepositoryAnalysis": map[string]any{"RepositoryHead": map[string]any{"BranchName": branch}}}
		if types != nil {
			kind["AnalysisTypes"] = types
		}
		return call("POST", "/codereviews", map[string]any{"Name": name, "RepositoryAssociationArn": association, "Type": kind})
	}
	h.policy.deny["codeguru-reviewer:CreateCodeReview "+association] = true
	expect(t, review("first", "main"), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	created := review("first", "main")
	expect(t, created, 200, "")
	arn := association + ":codereview:first"
	if got := created.body["CodeReview"].(map[string]any); got["State"] != "Completed" || got["CodeReviewArn"] != arn || num(lookupPath(got, "Metrics.FindingsCount")) != "5" || num(lookupPath(got, "Metrics.MeteredLinesOfCodeCount")) != "10" {
		t.Fatalf("review %s", created.raw)
	}
	path := "/codereviews/" + url.PathEscape(arn)
	found := func() string {
		t.Helper()
		listed, out := call("GET", path+"/Recommendations", nil), ""
		expect(t, listed, 200, "")
		for _, item := range listed.body["RecommendationSummaries"].([]any) {
			rule := str(lookupPath(item.(map[string]any), "RuleMetadata.RuleId"))
			if !strings.HasPrefix(str(item.(map[string]any)["Description"]), "Simulator rule, not an Amazon CodeGuru detector.") || strings.Contains(listed.raw, "synthetic") {
				t.Fatalf("recommendation %v", item)
			}
			out += strings.TrimSuffix(strings.TrimPrefix(rule, "tenkacloud-simulator/"), "@v1.0") + ":" + num(item.(map[string]any)["StartLine"]) + " "
		}
		return out
	}
	want := "hardcoded-credential:3 python-mutable-default:5 python-shell-true:7 python-eval:8 python-bare-except:9 "
	if got := found(); got != want {
		t.Fatalf("recommendations %q, not %q", got, want)
	}
	expect(t, review("first", "main"), 409, "ConflictException")
	if quality := review("quality", "main", "CodeQuality"); num(lookupPath(quality.body, "CodeReview.Metrics.FindingsCount")) != "2" {
		t.Fatalf("quality review %s", quality.raw)
	}
	if failed := review("absent", "gone"); lookupPath(failed.body, "CodeReview.State") != "Failed" || lookupPath(failed.body, "CodeReview.StateReason") == nil {
		t.Fatalf("review of a missing branch %s", failed.raw)
	}
	listed := call("GET", "/codereviews?Type=RepositoryAnalysis&States=Completed", nil)
	if items := listed.body["CodeReviewSummaries"].([]any); len(items) != 2 || num(lookupPath(items[0].(map[string]any), "MetricsSummary.FindingsCount")) != "5" {
		t.Fatalf("listed %s", listed.raw)
	}

	if gone := call("DELETE", "/associations/"+url.PathEscape(association), nil); lookupPath(gone.body, "RepositoryAssociation.State") != "Disassociating" {
		t.Fatalf("disassociated %s", gone.raw)
	}
	tags := h.json1("codecommit", "ListTagsForResource", map[string]any{"resourceArn": lookupPath(repository.body, "repositoryMetadata.Arn")})
	if expect(t, tags, 200, ""); strings.Contains(tags.raw, "codeguru-reviewer") {
		t.Fatalf("repository tags %s", tags.raw)
	}
	expect(t, review("late", "main"), 404, "ResourceNotFoundException")
	h.now = h.now.Add(cgrListed + time.Second)
	if old := call("GET", "/codereviews?Type=RepositoryAnalysis", nil); len(old.body["CodeReviewSummaries"].([]any)) != 0 || found() != want {
		t.Fatalf("after 90 days %s", old.raw)
	}
	// The next review makes room: the old ones go with their recommendations.
	if supplied, err = associate(); err != nil {
		t.Fatal(err)
	}
	association = supplied.AssociationARN
	expect(t, review("first", "main"), 200, "")
	expect(t, call("GET", path, nil), 404, "ResourceNotFoundException")
	var reviews, recommendations int
	if err := h.db.QueryRow("SELECT count(*) FILTER (WHERE kind='codeReview'), count(*) FILTER (WHERE kind='recommendation') FROM aws_catalog_resources").Scan(&reviews, &recommendations); err != nil || reviews != 1 || recommendations != 5 {
		t.Fatalf("%d reviews and %d recommendations are left, %v", reviews, recommendations, err)
	}

	for _, line := range []struct{ language, text, want string }{
		{".py", "def reset(self): self.items = []", ""},
		{".py", "def f(a=Depends(get(x)), b={}):", "python-mutable-default"},
		{".py", "def same(a): return a == []", ""},
		{".py", "def same(a, b=c == []): pass", ""},
		{".py", "def add(x: Dict[str, int], at=(1, 2), seen = { }): pass", "python-mutable-default"},
		{".py", "def add(item, seen=[],", "python-mutable-default"},
		{".py", "def eval(self, x):", ""},
		{".py", "class exec(Base): pass", ""},
		{".py", "def eval(self, x): return eval(x)", "python-eval"},
		{".py", "value = -exec (code)", "python-eval"},
		{".py", "text = 'a \\\r\n shell=True'\r\n", ""},
		{".java", `if (n == "abc".length())`, ""},
		{".java", `if (false == "yes" .equals(v))`, ""},
		{".java", `if (s == "abc" && t.isEmpty())`, "java-string-identity"},
		{".java", `if ("abc" != s)`, "java-string-identity"},
	} {
		got := ""
		for _, code := range cgrCode(line.text, line.language) {
			for _, rule := range cgrRules {
				if (rule.language == "" || rule.language == line.language) && rule.match.MatchString(code) {
					got += rule.id
				}
			}
		}
		if got != line.want {
			t.Errorf("%q reports %q, not %q", line.text, got, line.want)
		}
	}
}
