package catalog

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// GetTermForReport and GetReport hand out the operator's bytes through URLs of
// the local listener. The token is bound to its caller and its report, and
// the token and the URLs end with time and with the process.
func TestArtifactDownloadsTheOperatorDocuments(t *testing.T) {
	const pdf = "%PDF-1.4\nsynthetic\x00report"
	documents := func(content string) string {
		return `,"termDocument":{"text":"Synthetic terms"},"reportDocument":` + content
	}
	file := `{"reports":[` + strings.Join([]string{
		artifactReportJSON(artifactReportA, 3, documents(`{"pdf":"`+base64.StdEncoding.EncodeToString([]byte(pdf))+`"}`)),
		artifactReportJSON(artifactReportB, 1, documents(`{"text":"Synthetic report"}`)),
		artifactReportJSON("report-CCCCCCCCCCCCCCCC", 1, "")}, ",") + `]}`
	h := newHarness(t, artifact)
	artifactRestart(t, h, file)
	h.ctx = context.WithValue(t.Context(), http.LocalAddrContextKey, csLoopback)
	as := func(principal, path string) reply {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("X-Simulator-Principal", principal)
		sign(req, "artifact", "us-east-1")
		return h.do(req)
	}
	term := func(principal, report string) reply {
		return as(principal, "/v1/report/getTermForReport?reportId="+report)
	}
	get := func(principal, report, token string) reply {
		return as(principal, "/v1/report/get?reportId="+report+"&termToken="+token)
	}
	mux := http.NewServeMux()
	fetch := func(target string) *httptest.ResponseRecorder {
		t.Helper()
		path, local := strings.CutPrefix(target, "http://127.0.0.1:4510")
		if !local {
			t.Fatalf("a document URL left the local listener: %q", target)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	mux.HandleFunc(ArtifactDocumentPattern, func(w http.ResponseWriter, r *http.Request) { h.engine.ServeArtifactDocument(w, r) })

	terms := term("alice", artifactReportA)
	expect(t, terms, 200, "")
	token, termURL := str(terms.body["termToken"]), str(terms.body["documentPresignedUrl"])
	if w := fetch(termURL); w.Code != 200 || w.Body.String() != "Synthetic terms" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("terms: %d %v %q", w.Code, w.Header(), w.Body)
	}
	report := get("alice", artifactReportA, token)
	expect(t, report, 200, "")
	reportURL := str(report.body["documentPresignedUrl"])
	if w := fetch(reportURL); w.Code != 200 || w.Body.String() != pdf || w.Header().Get("Content-Type") != "application/pdf" || !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("report: %d %v %q", w.Code, w.Header(), w.Body)
	}
	seal := reportURL[strings.LastIndexByte(reportURL, '/')+1:]
	for name, r := range map[string]reply{
		"another caller": get("bob", artifactReportA, token), "another report": get("alice", artifactReportB, token),
		"a URL seal": get("alice", artifactReportA, seal), "a made-up token": get("alice", artifactReportA, "token"),
	} {
		if r.status != 400 || r.code() != "ValidationException" || strings.Contains(r.raw, "://") {
			t.Errorf("%s opened the report: %d %s", name, r.status, r.raw)
		}
	}
	for name, forged := range map[string]string{"a term token": token, "another document": strings.Replace(seal, artifactReportDocument, artifactTermDocument, 1),
		"another report": strings.Replace(seal, artifactReportA, artifactReportB, 1), "no signature": "x"} {
		if w := fetch("http://127.0.0.1:4510" + ArtifactDocumentPath + forged); w.Code != 403 {
			t.Errorf("%s opened a document: %d %s", name, w.Code, w.Body)
		}
	}
	expect(t, term("alice", "report-CCCCCCCCCCCCCCCC"), 404, "ResourceNotFoundException")
	expect(t, as("alice", "/v1/report/get?reportId="+artifactReportA), 400, "ValidationException")

	arn := " " + artifactReportARN(artifactReportA, "3")
	h.policy.deny["artifact:GetReport"+arn], h.policy.deny["artifact:GetTermForReport"+arn] = true, true
	versioned := artifactReportA + "&reportVersion=3"
	expect(t, get("alice", versioned, token), 403, "AccessDeniedException")
	expect(t, term("alice", versioned), 403, "AccessDeniedException")
	clear(h.policy.deny)

	h.now = h.now.Add(artifactURLLife)
	if w := fetch(reportURL); w.Code != 403 {
		t.Fatalf("an expired URL answered %d", w.Code)
	}
	expect(t, get("alice", artifactReportA, token), 200, "")
	artifactRestart(t, h, file)
	expect(t, get("alice", artifactReportA, token), 400, "ValidationException")
	token = str(term("alice", artifactReportA).body["termToken"])
	h.now = h.now.Add(artifactTermTokenLife - time.Second)
	expect(t, get("alice", artifactReportA, token), 200, "")
	h.now = h.now.Add(time.Second)
	expect(t, get("alice", artifactReportA, token), 400, "ValidationException")
}
