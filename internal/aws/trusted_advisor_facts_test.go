package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const taAuthoredFile = `{"checks":[{"id":"own","name":"n","description":"d","awsServices":["s3"],"pillars":["security"],"source":"ta_check","metadata":{"0":"Region"}}],
 "recommendations":[{"id":"own","checkId":"own","name":"n","description":"d","type":"standard","pillars":["security"],"awsServices":["s3"],"source":"ta_check","lastUpdatedAt":"2026-01-01T00:00:00Z",
 "resources":[{"id":"r","awsResourceId":"versions-test","regionCode":"us-east-1","status":"ok","metadata":{},"lastUpdatedAt":"2026-01-01T00:00:00Z"}]}]}`

// The two published checks read the EC2 and S3 stores of this simulator, and
// their results carry another provenance than the operator's data.
func TestTrustedAdvisorEvaluatesNativeResourcesBesideAuthoredData(t *testing.T) {
	state, _ := s3TestState(t) // one bucket, versions-test, whose versioning was never set
	db, denied := state.Database(), ""
	stacks, err := NewStackStore(db)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := stacks.createEC2NativeSecurityGroup(t.Context(), "us-west-2", ec2NativeSecurityGroupQuery{name: "inner", description: "d", vpc: newNativeSGVPC(t, stacks, "us-west-2", "10.1.0.0/16")})
	if err != nil {
		t.Fatal(err)
	}
	pcsSeedNetwork(t, db, EC2NetworkResource{ID: "vpc-aaaa1111", Kind: "AWS::EC2::VPC", CIDR: "10.2.0.0/16"},
		EC2NetworkResource{ID: "sg-aaaa1111", Kind: ec2SecurityGroupKind, VPCID: "vpc-aaaa1111", Ingress: []EC2IngressRule{{Protocol: "tcp", FromPort: 443, ToPort: 443, CIDR: "0.0.0.0/0"}, {Protocol: "tcp", FromPort: 443, ToPort: 443, CIDR: "0.0.0.0/0"},
			{Protocol: "tcp", FromPort: 3000, ToPort: 4000, CIDR: "0.0.0.0/0"}, {Protocol: "tcp", FromPort: 8080, ToPort: 8080, CIDR: "0.0.0.0/0"}, {Protocol: "tcp", FromPort: 22, ToPort: 22, CIDR: "10.0.0.0/8"}}})
	f := ec2VPCFixture{t, &Gateway{Stacks: stacks, Identities: core.NewIdentities(state)}, stacks, state}
	f.withRules()
	for protocol, source := range map[string]string{"tcp": "10.1.0.0/24", "icmp": "0.0.0.0/0"} { // ICMP has no port
		rule := sgRuleRequest("AuthorizeSecurityGroupIngress", inner.ID, source, 22)
		rule.Set("IpPermissions.1.IpProtocol", protocol)
		f.expect(f.call("", "us-west-2", nil, rule), 200, "")
	}
	serve := func(file string) func(method, path string, input any, status int) map[string]any {
		cfg := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "admin", TrustedAdvisorFacts: LocalTrustedAdvisorFacts,
			Now: func() time.Time { return time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC) },
			Authorize: func(_ context.Context, _, action, _ string) (string, error) {
				if action == denied {
					return "explicit-deny", nil
				}
				return "allowed", nil
			}}
		if file != "" {
			if cfg.TrustedAdvisor, err = catalog.ParseTrustedAdvisorData([]byte(file)); err != nil {
				t.Fatal(err)
			}
		}
		services := slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "trustedadvisor" })
		engine, err := catalog.New(db, cfg, services)
		if err != nil {
			t.Fatal(err)
		}
		return func(method, path string, input any, status int) map[string]any {
			t.Helper()
			var body bytes.Buffer
			if input != nil {
				_ = json.NewEncoder(&body).Encode(input)
			}
			req := httptest.NewRequest(method, "/v1/"+path, &body)
			req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20260315/us-east-1/trustedadvisor/aws4_request, SignedHeaders=host, Signature=0")
			w, out := httptest.NewRecorder(), map[string]any{}
			engine.ServeHTTP(w, req)
			if _ = json.Unmarshal(w.Body.Bytes(), &out); w.Code != status {
				t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
			}
			return out
		}
	}
	call := serve(taAuthoredFile)
	const arn, ports, versioning = "arn:aws:trustedadvisor::000000000000:recommendation", "simulator-evaluated-HCP4007jGY", "simulator-evaluated-R365s2Qddf"
	resources := func(rec string) string { return "recommendations/" + url.PathEscape(arn+"/"+rec) + "/resources" }
	check := func(path, want string) {
		t.Helper()
		var got []string
		for _, member := range call("GET", path, nil, 200) {
			for _, item := range member.([]any) {
				view := item.(map[string]any)
				line := fmt.Sprint(view["id"], " ", view["status"])
				if metadata, ok := view["metadata"].(map[string]any); ok {
					origin, _, _ := strings.Cut(metadata["simulatorProvenance"].(string), " ")
					line += " " + origin
				}
				got = append(got, line)
			}
		}
		if strings.Join(got, "\n") != want {
			t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), want)
		}
	}
	check("recommendations", "own ok\n"+ports+" error\n"+versioning+" warning")
	check(resources("own"), "r ok operator-supplied")
	check(resources(versioning), "versions-test warning evaluated")
	check(resources(ports), "us-east-1-sg-aaaa1111-tcp-443-443 ok evaluated\nus-east-1-sg-aaaa1111-tcp-3000-4000 error evaluated\n"+
		"us-east-1-sg-aaaa1111-tcp-8080-8080 warning evaluated\nus-west-2-"+inner.ID+" ok evaluated")
	exclude := func(resource string) {
		t.Helper()
		out := call("PUT", "batch-update-recommendation-resource-exclusion", map[string]any{"recommendationResourceExclusions": []any{map[string]any{"arn": arn + "-resource/" + resource, "isExcluded": true}}}, 200)
		if failed := out["batchUpdateRecommendationResourceExclusionErrors"].([]any); len(failed) != 0 {
			t.Fatal(failed)
		}
	}
	exclude("own/r")
	exclude(ports + "/us-east-1-sg-aaaa1111-tcp-3000-4000")
	check("recommendations?awsService=ec2", ports+" warning")
	// Results follow the stores. A token of a list that changed is refused, and
	// the next write drops the exclusion of the row that is gone but, without
	// the file, keeps the one of the operator's data.
	token := call("GET", resources(ports)+"?maxResults=1", nil, 200)["nextToken"].(string)
	if _, err := db.Exec(`DELETE FROM aws_ec2_network_resources WHERE id='sg-aaaa1111'; UPDATE aws_s3_config SET status='Enabled' WHERE bucket='versions-test'`); err != nil {
		t.Fatal(err)
	}
	call("GET", resources(ports)+"?maxResults=1&nextToken="+token, nil, 400)
	call = serve("")
	check("recommendations", ports+" ok\n"+versioning+" ok")
	exclude(versioning + "/versions-test")
	var kept string
	if err := db.QueryRow(`SELECT group_concat(resource, ' ') FROM (SELECT resource FROM aws_ta_exclusions ORDER BY resource)`).Scan(&kept); err != nil || kept != "r versions-test" {
		t.Fatalf("stored exclusions %q %v", kept, err)
	}
	denied = "trustedadvisor:ListRecommendationResources"
	call("GET", resources(ports), nil, 403)
	for _, edit := range [][2]string{{`"own"`, `"HCP4007jGY"`}, {`"recommendations":[{"id":"own"`, `"recommendations":[{"id":"simulator-evaluated-x"`}, {`"metadata":{}`, `"metadata":{"simulatorProvenance":"x"}`}} {
		if _, err := catalog.ParseTrustedAdvisorData([]byte(strings.Replace(taAuthoredFile, edit[0], edit[1], 1))); err == nil || !strings.Contains(err.Error(), "simulator") {
			t.Fatalf("%s: %v", edit[1], err)
		}
	}
}
