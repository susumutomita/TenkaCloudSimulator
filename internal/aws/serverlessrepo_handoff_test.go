package aws

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A published application version reaches the local CloudFormation through the
// link CreateCloudFormationTemplate returns, for as long as that link lives.
func TestServerlessRepoTemplateLinkDeploysAVersion(t *testing.T) {
	const (
		app   = "/applications/arn%3Aaws%3Aserverlessrepo%3Aus-east-1%3A000000000000%3Aapplications%2Fsettings"
		plain = `{"Parameters":{"Value":{"Type":"String","Default":"on"}},"Resources":{"Setting":{"Type":"AWS::SSM::Parameter","Properties":{"Name":"/app/setting","Type":"String","Value":{"Ref":"Value"}}}}}`
		sam   = `{"Transform":"AWS::Serverless-2016-10-31","Resources":{"Fn":{"Type":"AWS::Serverless::Function"}}}`
	)
	g := ssmValueGateway(t)
	db := g.Store.Database()
	for name, action := range map[string]string{"publisher": "serverlessrepo:*", "deployer": "cloudformation:*"} {
		if err := g.Identities.Set(name, core.Policy{Version: "2012-10-17", Statement: core.Statements{allow(action, "ssm:PutParameter")}}); err != nil {
			t.Fatal(err)
		}
	}
	clock := time.Now()
	engine, err := catalog.New(db, catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Now: func() time.Time { return clock },
		Authorize: g.Identities.DecisionContext, AuthorizeSnapshot: g.Identities.DecisionSnapshot, StackTemplate: LocalStackTemplate(nil)}, catalog.Services())
	if err != nil {
		t.Fatal(err)
	}
	repo := func(principal, method, path string, input map[string]any, status int) map[string]any {
		t.Helper()
		var body []byte
		if input != nil {
			body, _ = json.Marshal(input)
		}
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261201/us-east-1/serverlessrepo/aws4_request, SignedHeaders=host, Signature=0")
		r.Header.Set("X-Simulator-Principal", principal)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != status {
			t.Fatalf("%s %s as %s: %d %s", method, path, principal, w.Code, w.Body.String())
		}
		return out
	}
	repo("publisher", "POST", "/applications", map[string]any{"name": "settings", "author": "a", "description": "d", "semanticVersion": "1.0.0", "templateBody": sam}, 201)
	repo("publisher", "PUT", app+"/versions/2.0.0", map[string]any{"templateBody": plain}, 201)

	// What the local CloudFormation cannot deploy gets no link, and neither does a caller without the permission.
	refused := repo("publisher", "POST", app+"/templates", map[string]any{"semanticVersion": "1.0.0"}, 400)
	if !strings.Contains(fmt.Sprint(refused), "Unsupported template section: Transform") {
		t.Fatalf("SAM template: %v", refused)
	}
	repo("publisher", "POST", app+"/templates", map[string]any{"semanticVersion": "9.9.9"}, 404)
	repo("deployer", "POST", app+"/templates", map[string]any{}, 403)
	var links int
	if err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='template' AND service='serverlessrepo'").Scan(&links); err != nil || links != 0 {
		t.Fatalf("refusals stored %d templates, %v", links, err)
	}

	made := repo("publisher", "POST", app+"/templates", map[string]any{}, 201)
	link := url.Values{"TemplateURL": {made["templateUrl"].(string)}, "ClientRequestToken": {"once"}}
	path := app + "/templates/" + made["templateId"].(string)
	if read := repo("publisher", "GET", path, nil, 200); read["status"] != "ACTIVE" || read["semanticVersion"] != "2.0.0" || read["templateUrl"] != made["templateUrl"] {
		t.Fatalf("template %v", read)
	}
	conditionBoundaryError(t, conditionBoundarySend(g, "CreateStack", "", "publisher", link), 403, "AccessDenied", "cloudformation:CreateStack")
	created := conditionBoundarySend(g, "CreateStack", "", "deployer", link)
	var value string
	if err := db.QueryRow("SELECT value FROM aws_ssm_parameters WHERE region='ap-northeast-1' AND name='/app/setting'").Scan(&value); created.Code != 200 || err != nil || value != "on" {
		t.Fatalf("stack %d %s, parameter %q %v", created.Code, created.Body.String(), value, err)
	}
	if got := templateOf(t, conditionBoundarySend(g, "GetTemplate", "", "deployer", nil)); got != plain {
		t.Fatalf("the stack kept another template: %q", got)
	}
	if w := validationRequest(g, "", "deployer", url.Values{"TemplateURL": link["TemplateURL"]}); w.Code != 200 || !strings.Contains(w.Body.String(), "<ParameterKey>Value</ParameterKey>") {
		t.Fatalf("validate %d %s", w.Code, w.Body.String())
	}

	// One hour after it was issued a link is EXPIRED and deploys nothing.
	clock = clock.Add(-time.Hour)
	old := repo("publisher", "POST", app+"/templates", map[string]any{}, 201)
	clock = clock.Add(time.Hour)
	if read := repo("publisher", "GET", app+"/templates/"+old["templateId"].(string), nil, 200); read["status"] != "EXPIRED" {
		t.Fatalf("after an hour %v", read)
	}
	stale := url.Values{"TemplateURL": {old["templateUrl"].(string)}}
	conditionBoundaryError(t, conditionBoundarySend(g, "CreateStack", "", "", stale), 400, "ValidationError", "unexpired template")

	// The application takes its links along, but the request that already created the stack still replays.
	repo("publisher", "DELETE", app, nil, 204)
	repo("publisher", "GET", path, nil, 404)
	if w := conditionBoundarySend(g, "CreateStack", "", "deployer", link); w.Code != 200 || w.Body.String() != created.Body.String() {
		t.Fatalf("replay %d %s", w.Code, w.Body.String())
	}
	delete(link, "ClientRequestToken")
	conditionBoundaryError(t, validationRequest(g, "", "", link), 400, "ValidationError", "unexpired template")
}
