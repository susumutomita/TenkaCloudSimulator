package aws

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// ec2CatalogGateway serves the EC2 Query API over an empty store.
func ec2CatalogGateway(t *testing.T, policy string) (*Gateway, func(principal string, status int, action string, pairs ...string) string) {
	t.Helper()
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	identities := core.NewIdentities(db)
	document, err := core.ParsePolicy([]byte(policy))
	if err != nil || identities.Set("builder", document) != nil {
		t.Fatal("builder identity", err)
	}
	stacks, err := NewStackStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	gateway := &Gateway{Store: db, Identities: identities, Stacks: stacks}
	return gateway, ec2CatalogCaller(t, gateway)
}

// ec2CatalogCaller composes the catalog's EC2 kinds with a gateway and returns
// call, which posts one form as the named principal and expects the status.
func ec2CatalogCaller(t *testing.T, gateway *Gateway) func(principal string, status int, action string, pairs ...string) string {
	t.Helper()
	engine, err := catalog.New(gateway.Store.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator, Authorize: gateway.Identities.DecisionContext,
		EC2RouteTables: LocalEC2RouteTables, EC2: EC2Network(func() *Gateway { return gateway })}, slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "ec2" }))
	if err != nil {
		t.Fatal(err)
	}
	gateway.Catalog, gateway.CatalogOwns = engine, engine.Owns
	return func(principal string, status int, action string, pairs ...string) string {
		t.Helper()
		form := url.Values{"Action": {action}, "Version": {"2016-11-15"}}
		for i := 0; i < len(pairs); i += 2 {
			form.Set(pairs[i], pairs[i+1])
		}
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("X-Simulator-Service", "ec2")
		r.Header.Set("X-Simulator-Region", "us-east-1")
		r.Header.Set("X-Simulator-Principal", principal)
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: want %d, got %d %.600s", action, status, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
}

func ec2Element(t *testing.T, answer, element string) string {
	t.Helper()
	found := regexp.MustCompile(`<` + element + `>([^<]+)<`).FindStringSubmatch(answer)
	if found == nil {
		t.Fatalf("no %s in %s", element, answer)
	}
	return found[1]
}

// An operation declared in the catalog answers through the EC2 endpoint in the
// EC2 protocol, with EC2's DryRun, tags, filters and error codes, and the native
// tag operations change its resources.
func TestEC2CatalogOperationsSpeakTheEC2Protocol(t *testing.T) {
	_, call := ec2CatalogGateway(t, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"ec2:CreateVerifiedAccessInstance","Resource":"arn:aws:ec2:us-east-1:000000000000:verified-access-instance/*"}]}`)
	const admin = core.Administrator
	has := func(answer string, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(answer, part) {
				t.Fatalf("no %s in %s", part, answer)
			}
		}
	}
	tagged := []string{"Description", "front door", "ClientToken", "once", "TagSpecification.1.ResourceType", "verified-access-instance", "TagSpecification.1.Tag.1.Key", "team", "TagSpecification.1.Tag.1.Value", "blue"}
	has(call("builder", 403, "CreateVerifiedAccessInstance", tagged...), "<Response><Errors><Error><Code>UnauthorizedOperation</Code>")
	has(call("builder", 412, "CreateVerifiedAccessInstance", "DryRun", "true"), "<Code>DryRunOperation</Code>")
	has(call("builder", 403, "DescribeVerifiedAccessInstances"), "<Code>UnauthorizedOperation</Code>")
	has(call(admin, 200, "DescribeVerifiedAccessInstances"), "<verifiedAccessInstanceSet></verifiedAccessInstanceSet>")

	made := call(admin, 200, "CreateVerifiedAccessInstance", tagged...)
	has(made, `<CreateVerifiedAccessInstanceResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>`, "<tagSet><item><key>team</key><value>blue</value></item></tagSet>")
	id := ec2Element(t, made, "verifiedAccessInstanceId")
	if again := ec2Element(t, call(admin, 200, "CreateVerifiedAccessInstance", tagged...), "verifiedAccessInstanceId"); again != id {
		t.Fatal("client token", again)
	}
	call(admin, 200, "CreateTags", "ResourceId.1", id, "Tag.1.Key", "stage", "Tag.1.Value", "test")
	call(admin, 200, "DeleteTags", "ResourceId.1", id, "Tag.1.Key", "team")
	found := call(admin, 200, "DescribeVerifiedAccessInstances", "Filter.1.Name", "tag:stage", "Filter.1.Value.1", "te*", "VerifiedAccessInstanceId.1", id)
	has(found, id, "<key>stage</key>")
	if strings.Contains(found, "blue") {
		t.Fatal("the deleted tag is still there", found)
	}
	has(call(admin, 200, "DescribeVerifiedAccessInstances", "Filter.1.Name", "tag-key", "Filter.1.Value.1", "team", "VerifiedAccessInstanceId.1", id), "<verifiedAccessInstanceSet></verifiedAccessInstanceSet>")
	has(call(admin, 400, "DescribeVerifiedAccessInstances", "Filter.1.Name", "color", "Filter.1.Value.1", "x"), "<Code>InvalidParameterValue</Code>")
	has(call(admin, 400, "DeleteVerifiedAccessInstance", "VerifiedAccessInstanceId", id, "Force", "true"), "<Code>UnsupportedOperation</Code>", "Force")
	has(call(admin, 400, "DeleteVerifiedAccessInstance"), "<Code>MissingParameter</Code>")
	call(admin, 200, "DeleteVerifiedAccessInstance", "VerifiedAccessInstanceId", id)
	has(call(admin, 400, "DeleteVerifiedAccessInstance", "VerifiedAccessInstanceId", id), "<Code>InvalidVerifiedAccessInstanceId.NotFound</Code>")
	has(call(admin, 400, "CreateTags", "ResourceId.1", id, "Tag.1.Key", "stage", "Tag.1.Value", "test"), "<Code>InvalidVerifiedAccessInstanceId.NotFound</Code>")
}
