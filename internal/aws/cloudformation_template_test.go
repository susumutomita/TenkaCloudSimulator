package aws

import (
	"encoding/xml"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func stackQueryRequest(g *Gateway, principal, access string, fields ...string) *httptest.ResponseRecorder {
	form := url.Values{"Version": {"2010-05-15"}}
	for i := 0; i < len(fields); i += 2 {
		form.Set(fields[i], fields[i+1])
	}
	r := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-Simulator-Region", "us-east-1")
	r.Header.Set("X-Simulator-Principal", principal)
	r.Header.Set("X-Simulator-Access-Role", access)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func templateOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var response struct {
		XMLName xml.Name `xml:"GetTemplateResponse"`
		Result  struct {
			Body   string   `xml:"TemplateBody"`
			Stages []string `xml:"StagesAvailable>member"`
		} `xml:"GetTemplateResult"`
	}
	if w.Code != 200 {
		t.Fatalf("GetTemplate status %d: %s", w.Code, w.Body.String())
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if strings.Join(response.Result.Stages, ",") != "Original,Processed" {
		t.Fatal("stages", response.Result.Stages)
	}
	return response.Result.Body
}

func TestGetTemplateReturnsTheSubmittedText(t *testing.T) {
	path := t.TempDir() + "/template.db"
	g, db := eventFixture(t, path)
	// Comments, quoting, markup, tabs and non-ASCII text must all survive.
	body := "# \u53d7\u4ed8 <&>\r\n" + strings.Replace(eventTemplate, "/events/parameter", "'/events/parameter' # \ttab", 1)
	if w := cleanupACKQuery(g, "CreateStack", "text", body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	g, db = eventFixture(t, path)
	defer db.Close()
	records, err := g.Stacks.Records("us-east-1", "text")
	if err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]string{
		{"StackName", "text"},
		{"StackName", records[0].ID},
		{"StackName", "text", "TemplateStage", "Original"},
		{"StackName", "text", "TemplateStage", "Processed"},
	} {
		if got := templateOf(t, stackQueryRequest(g, "", "", append(fields, "Action", "GetTemplate")...)); got != body {
			t.Fatalf("%v returned another text: %q", fields, got)
		}
	}
	for _, fields := range [][]string{
		{"StackName", "missing"},
		{},
		{"StackName", "text", "TemplateStage", "Draft"},
		{"StackName", "text", "ChangeSetName", "change"},
		{"StackName", "text", "NextToken", "token"},
	} {
		if w := stackQueryRequest(g, "", "", append(fields, "Action", "GetTemplate")...); w.Code != 400 || !strings.Contains(w.Body.String(), "ValidationError") {
			t.Fatalf("%v was accepted: %d %s", fields, w.Code, w.Body.String())
		}
	}
	if w := stackQueryRequest(g, "", "", "Action", "DescribeStacks", "StackName", "text", "TemplateStage", "Original"); w.Code != 400 {
		t.Fatal("DescribeStacks accepted TemplateStage")
	}
	if strings.Contains(stackQueryRequest(g, "", "", "Action", "DescribeStacks", "StackName", "text").Body.String(), "TemplateBody") {
		t.Fatal("DescribeStacks exposed the template")
	}
}

func TestGetTemplateNeedsItsOwnPermission(t *testing.T) {
	g, db := eventFixture(t, "")
	defer db.Close()
	if w := cleanupACKQuery(g, "CreateStack", "text", eventTemplate); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	records, err := g.Stacks.Records("us-east-1", "text")
	if err != nil {
		t.Fatal(err)
	}
	read := func(principal, access string) *httptest.ResponseRecorder {
		return stackQueryRequest(g, principal, access, "Action", "GetTemplate", "StackName", "text")
	}
	for action, allowed := range map[string]bool{"cloudformation:GetTemplate": true, "cloudformation:DescribeStacks": false} {
		if err := g.Identities.Set("reader", core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{action}, Resource: core.StringList{records[0].ID}}}}); err != nil {
			t.Fatal(err)
		}
		if w := read("reader", ""); (w.Code == 200) != allowed || !allowed && w.Code != 403 {
			t.Fatalf("%s: status %d", action, w.Code)
		}
		if w := read("reader", "participant"); w.Code != 403 {
			t.Fatal("a participant read the host's template")
		}
	}
}

func TestGetTemplateOfAnOlderSavedStackFails(t *testing.T) {
	g, db := eventFixture(t, "")
	defer db.Close()
	if w := cleanupACKQuery(g, "CreateStack", "old", eventTemplate); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if _, err := db.Database().Exec("UPDATE aws_cfn_stacks SET document=json_remove(document,'$.Template')"); err != nil {
		t.Fatal(err)
	}
	w := stackQueryRequest(g, "", "", "Action", "GetTemplate", "StackName", "old")
	if w.Code != 400 || !strings.Contains(w.Body.String(), "did not save its template") {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
}

func TestDeleteStackTokenNeverDeletesTheNextStack(t *testing.T) {
	path := t.TempDir() + "/token.db"
	g, db := eventFixture(t, path)
	remove := func(name, token string) *httptest.ResponseRecorder {
		return stackQueryRequest(g, "", "", "Action", "DeleteStack", "StackName", name, "ClientRequestToken", token)
	}
	create := func() string {
		t.Helper()
		if w := cleanupACKQuery(g, "CreateStack", "again", eventTemplate); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		records, err := g.Stacks.Records("us-east-1", "again")
		if err != nil {
			t.Fatal(err)
		}
		return records[0].ID
	}
	exists := func() bool {
		_, err := g.Stacks.Records("us-east-1", "again")
		return err == nil
	}
	first := create()
	for _, invalid := range []string{"", "-start", "under_score", strings.Repeat("a", 129)} {
		if w := remove("again", invalid); w.Code != 400 || !exists() {
			t.Fatalf("token %q: status %d", invalid, w.Code)
		}
	}
	if w := remove("again", "token-1"); w.Code != 200 || exists() {
		t.Fatalf("the stack was not deleted: %d %s", w.Code, w.Body.String())
	}
	if w := remove("again", "token-1"); w.Code != 200 {
		t.Fatal("a repeated request failed", w.Body.String())
	}
	if w := remove("again", "token-2"); w.Code != 400 {
		t.Fatal("a new request deleted a missing stack")
	}
	second := create()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	g, db = eventFixture(t, path)
	defer db.Close()
	for _, name := range []string{"again", first} {
		if w := remove(name, "token-1"); w.Code != 200 || !exists() {
			t.Fatalf("repeating the first request by %s: status %d", name, w.Code)
		}
	}
	if w := remove(second, "token-1"); w.Code != 200 || exists() {
		t.Fatal("the token of another stack blocked an exact ID", w.Body.String())
	}
}
