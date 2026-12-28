package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

type claudeHarness struct {
	*testing.T
	gateway  *Gateway
	store    *core.Store
	database string
}

func newClaudeHarness(t *testing.T) claudeHarness {
	database := filepath.Join(t.TempDir(), "claude.db")
	store, err := core.New(database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	platform, err := claudeplatform.New(store.Database())
	if err != nil {
		t.Fatal(err)
	}
	return claudeHarness{t, &Gateway{Identities: core.NewIdentities(store), ClaudePlatform: platform}, store, database}
}

// send expects a status and returns the answer. Headers replace the usual ones;
// an empty value removes one.
func (h claudeHarness) send(status int, principal, method, path, body string, headers ...string) map[string]any {
	h.Helper()
	w := h.call(principal, method, path, body, headers...)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != status {
		h.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, status, w.Body)
	}
	if status != http.StatusOK && (out["type"] != "error" || out["request_id"] != w.Header().Get("Request-Id")) {
		h.Fatalf("%s %s: not a Claude error: %s", method, path, w.Body)
	}
	return out
}

func (h claudeHarness) call(principal, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r = r.WithContext(provider.WithActor(r.Context(), provider.Actor{CredentialRole: provider.CredentialParticipant, CredentialIdentity: principal, ExerciseIdentity: principal}))
	headers = append([]string{"Anthropic-Version", claudeVersions[0], "Content-Type", "application/json", "Anthropic-Workspace-Id", claudeplatform.DefaultID("us-west-2"),
		"Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMLOCAL/20261225/us-west-2/aws-external-anthropic/aws4_request, SignedHeaders=host, Signature=00"}, headers...)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
		if headers[i+1] == "" {
			r.Header.Del(headers[i])
		}
	}
	w := httptest.NewRecorder()
	h.gateway.ServeHTTP(w, r)
	return w
}

func (h claudeHarness) rows(table string) (n int) {
	h.Helper()
	if err := h.store.Database().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.Fatal(err)
	}
	return n
}

func (h claudeHarness) allow(name, statements string) {
	h.Helper()
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[` + statements + `]}`))
	if err == nil {
		err = h.gateway.Identities.Set(name, policy)
	}
	if err != nil {
		h.Fatal(err)
	}
}

const claudeWorkspaces = "/v1/organizations/workspaces"

func claudeForm(parts string) string {
	return strings.ReplaceAll(parts, "\n", "\r\n")
}

func TestClaudePlatformRefusesWhatItCannotServe(t *testing.T) {
	h := newClaudeHarness(t)
	admin := core.Administrator
	tags := make([]string, 12)
	for n := range tags {
		tags[n] = fmt.Sprintf(`"k%d":"%s"`, n, strings.Repeat("\u3042", 256))
	}
	largeTags := strings.Join(tags, ",")
	for _, tc := range []struct {
		status                int
		method, path, body    string
		header, value, reason string
	}{
		{401, "GET", "/v1/files", "", "Authorization", "Bearer synthetic", "a bearer token"},
		{401, "GET", "/v1/files", "", "X-Api-Key", "synthetic", "an API key"},
		{401, "GET", "/v1/files", "", "Authorization", "AWS4-HMAC-SHA256 Credential=OTHER/20261225/us-west-2/aws-external-anthropic/aws4_request", "a real access key"},
		{401, "GET", "/v1/files", "", "X-Amz-Security-Token", "synthetic", "a session"},
		{400, "GET", "/v1/files", "", "X-Simulator-Region", "us-east-1", "two Regions"},
		{400, "GET", "/v1/files", "", "Anthropic-Version", "", "no version"},
		{400, "GET", "/v1/files", "", "Anthropic-Beta", "files-api-2025-04-14", "a beta"},
		{400, "GET", "/v1/files", "", "Anthropic-Workspace-Id", "", "no workspace"},
		{400, "GET", "/v1/files?before_id=file_a", "", "", "", "an old cursor"},
		{400, "GET", "/v1/files?limit=0", "", "", "", "a limit"},
		{400, "GET", "/v1/files?page=page_!", "", "", "", "a page"},
		{400, "GET", "/v1/files?ids[]=a&limit=1", "", "", "", "IDs with a limit"},
		{501, "GET", "/v1/skills/skill_1", "", "", "", "skills"},
		{501, "GET", "/v1/deployments", "", "", "", "deployments"},
		{501, "GET", "/v1/organizations/usage_report/messages", "", "", "", "usage reports"},
		{501, "GET", "/v1/organizations/cost_report", "", "", "", "cost reports"},
		{404, "GET", "/v1/organizations/invites", "", "", "", "a route that the service does not have"},
		{404, "PUT", "/v1/files", "", "", "", "a method"},
		{404, "GET", "/v1/files/a%2Fb", "", "", "", "an escaped path"},
		{400, "GET", claudeWorkspaces + "/other", "", "", "", "a workspace ID"},
		{400, "GET", claudeWorkspaces + "?after_id=wrkspc_1&before_id=wrkspc_2", "", "", "", "two cursors"},
		{400, "GET", claudeWorkspaces + "?include_default=1", "", "", "", "a flag"},
		{400, "POST", claudeWorkspaces, `{"name":"a","name":"b"}`, "", "", "a repeated member"},
		{400, "POST", claudeWorkspaces, `{"name":"a","tags":{"k":null}}`, "", "", "a tag without a value"},
		{400, "POST", claudeWorkspaces, `{"name":"a","tags":{"Stage":"1","\u017ftage":"2"}}`, "", "", "tags that differ in case"},
		{400, "POST", claudeWorkspaces, `{"name":"a","members":[]}`, "", "", "an unknown member"},
		{400, "POST", claudeWorkspaces, `{"name":"a","tags":{` + largeTags + `}}`, "", "", "more than 8 KiB of tags"},
		{400, "POST", claudeWorkspaces, `{"tags":{}}`, "", "", "no name"},
		{413, "POST", claudeWorkspaces, `{"name":"` + strings.Repeat("a", claudeBodyBytes) + `"}`, "", "", "a long body"},
	} {
		headers := []string{}
		if tc.header != "" {
			headers = append(headers, tc.header, tc.value)
		}
		t.Run(tc.reason, func(t *testing.T) {
			claudeHarness{t, h.gateway, h.store, h.database}.send(tc.status, admin, tc.method, tc.path, tc.body, headers...)
		})
	}
	h.send(200, admin, "GET", claudeWorkspaces+"?include_default=true", "")
	h.send(200, admin, "GET", "/v1/files", "")
	if n := h.rows("aws_claude_workspaces"); n != 0 {
		t.Fatalf("refusals and reads stored %d workspaces", n)
	}
}

func TestClaudePlatformStoresOnlyCompleteUploads(t *testing.T) {
	h := newClaudeHarness(t)
	kind := "multipart/form-data; boundary=b"
	file := "--b\nContent-Disposition: form-data; name=\"file\"; filename=\"a/b.txt\"\n\nhello\n"
	for reason, body := range map[string]string{
		"a file without an end": file, "no last boundary": file + "--b\n",
		"a field without an end": file + "--b\nContent-Disposition: form-data; name=\"expires_in_seconds\"", "no file": "--b--\n", "two files": file + file + "--b--\n",
		"an unknown field": file + "--b\nContent-Disposition: form-data; name=\"purpose\"\n\nx\n--b--\n",
	} {
		t.Run(reason, func(t *testing.T) {
			claudeHarness{t, h.gateway, h.store, h.database}.send(400, core.Administrator, "POST", "/v1/files", claudeForm(body), "Content-Type", kind)
		})
	}
	if n := h.rows("aws_claude_files"); n != 0 {
		t.Fatalf("refused uploads stored %d files", n)
	}
	out := h.send(200, core.Administrator, "POST", "/v1/files", claudeForm(file+"--b\nContent-Disposition: form-data; name=\"expires_in_seconds\"\n\n3600\n--b--"), "Content-Type", kind)
	if out["filename"] != "b.txt" || out["mime_type"] != "text/plain" || out["size_bytes"] != 5.0 {
		t.Fatalf("file: %v", out)
	}
	other := h.send(200, core.Administrator, "POST", claudeWorkspaces, `{"name":"other"}`)["id"].(string)
	for _, method := range []string{"GET", "DELETE"} {
		h.send(404, core.Administrator, method, "/v1/files/"+out["id"].(string), "", "Anthropic-Workspace-Id", other)
	}
	age := func(by time.Duration) {
		if _, err := h.store.Database().Exec("UPDATE aws_claude_files SET expires_ms=?", time.Now().Add(-by).UnixMilli()); err != nil {
			t.Fatal(err)
		}
		h.send(200, core.Administrator, "GET", "/v1/files", "")
	}
	age(time.Minute)
	if n := h.rows("aws_claude_files WHERE content IS NULL"); n != 1 {
		t.Fatal("the bytes of an expired file stayed, or its metadata went")
	}
	age(30*24*time.Hour + time.Minute)
	if n := h.rows("aws_claude_files"); n != 0 {
		t.Fatal("the metadata of an expired file stayed for more than 30 days")
	}
}

func TestClaudePlatformAuthorizesBeforeLookup(t *testing.T) {
	h := newClaudeHarness(t)
	id := h.send(200, core.Administrator, "POST", claudeWorkspaces, `{"name":"a","display_color":null,"tags":{"Environment":"production"}}`)["id"].(string)
	arn := `"Resource":"arn:aws:aws-external-anthropic:us-west-2:000000000000:workspace/*"`
	tagged := `{"Effect":"Allow","Action":"aws-external-anthropic:*",` + arn + `,"Condition":{"StringEquals":{"aws:ResourceTag/Environment":"production"}}}`
	h.allow("tagged", tagged)
	h.allow("unknown-user", tagged+`,{"Effect":"Deny","Action":"aws-external-anthropic:GetWorkspace","Resource":"*","Condition":{"StringLike":{"aws:userid":"*:guest"}}}`)
	h.allow("unknown-owner", tagged+`,{"Effect":"Deny","Action":"aws-external-anthropic:GetWorkspace","Resource":"*","Condition":{"StringEquals":{"aws:ResourceTag/Environment":"${aws:userid}"}}}`)
	bounded := func(name, boundary string) {
		policy, err := core.ParseRolePolicy([]byte(`{"Version":"2012-10-17","Statement":[` + tagged + `],"Boundary":[` + boundary + `]}`))
		if err == nil {
			err = h.gateway.Identities.Set(name, policy)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	bounded("bounded", tagged)
	bounded("bounded-unknown-user", tagged+`,{"Effect":"Deny","Action":"aws-external-anthropic:GetWorkspace","Resource":"*","Condition":{"StringLike":{"aws:userid":"*"}}}`)
	h.send(200, "bounded", "GET", claudeWorkspaces+"/"+id, "")
	h.send(403, "bounded-unknown-user", "GET", claudeWorkspaces+"/"+id, "")
	h.send(200, "tagged", "GET", claudeWorkspaces+"/"+id, "")
	h.send(200, "tagged", "GET", "/v1/files", "", "Anthropic-Workspace-Id", id)
	h.send(403, "tagged", "GET", claudeWorkspaces+"/wrkspc_absent", "")
	h.send(403, "tagged", "GET", "/v1/files", "")
	h.send(403, "tagged", "GET", claudeWorkspaces, "")
	h.send(403, "tagged", "POST", claudeWorkspaces, `{"name":"b"}`)
	// The service cannot tell this user ID, so the Deny must hold.
	h.send(403, "unknown-user", "GET", claudeWorkspaces+"/"+id, "")
	h.send(403, "unknown-owner", "GET", claudeWorkspaces+"/"+id, "")
	h.send(403, "nobody", "GET", claudeWorkspaces+"/"+id, "")
	// A larger upload than the limit is not read for a caller without the permission.
	h.send(403, "nobody", "POST", "/v1/files", strings.Repeat("a", claudeplatform.MaxFileBytes*2), "Content-Type", "multipart/form-data; boundary=b")
}

func TestClaudePlatformLimits(t *testing.T) {
	h := newClaudeHarness(t)
	fill := func(table, columns, values string, n int) {
		t.Helper()
		if _, err := h.store.Database().Exec(fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d) INSERT INTO %s(%s) SELECT %s FROM n", n, table, columns, values)); err != nil {
			t.Fatal(err)
		}
	}
	fill("aws_claude_workspaces", "id,region,name,color,compartment,tags,created_ms", "'wrkspc_'||i,'us-west-2','n','#000000','c','{}',1", claudeplatform.MaxWorkspaces)
	h.send(200, core.Administrator, "POST", claudeWorkspaces+"/"+claudeplatform.DefaultID("us-west-2"), `{"tags":{"a":"b"}}`)
	out := h.send(400, core.Administrator, "POST", claudeWorkspaces, `{"name":"one more"}`)
	if message := out["error"].(map[string]any)["message"]; message != "Workspace limit reached" {
		t.Fatal(message)
	}
	h.send(400, core.Administrator, "POST", claudeWorkspaces+"/"+claudeplatform.DefaultID("us-west-2")+"/archive", "")
	h.send(200, core.Administrator, "POST", claudeWorkspaces+"/wrkspc_1/archive", "")
	h.send(400, core.Administrator, "GET", "/v1/files", "", "Anthropic-Workspace-Id", "wrkspc_1")
	h.send(200, core.Administrator, "POST", claudeWorkspaces, `{"name":"one more"}`)
	fill("aws_claude_files", "id,workspace,filename,mime,size,content,created_ms", "'file_'||i,'wrkspc_2','f','text/plain',0,x'',1", claudeplatform.MaxFiles)
	out = h.send(400, core.Administrator, "POST", "/v1/files", claudeForm("--b\nContent-Disposition: form-data; name=\"file\"\n\nx\n--b--\n"), "Content-Type", "multipart/form-data; boundary=b")
	if code := out["error"].(map[string]any)["details"].(map[string]any)["error_code"]; code != "storage_quota_exceeded" {
		t.Fatal(code)
	}
}
