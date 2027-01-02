package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

func TestGatewayMethodUnconfirmedCreate(t *testing.T) {
	m := provision.Method{RestApiId: "api", ResourceId: "books", HttpMethod: "GET", AuthorizationType: "NONE", Integration: provision.MethodIntegration{Type: "MOCK"}}
	f := newFakeEmulator(t)
	f.more = func(w http.ResponseWriter, r *http.Request, op string, _ url.Values, _ []byte) bool {
		switch op {
		case "PUT " + gatewayPath(m):
			w.WriteHeader(http.StatusServiceUnavailable)
		case "GET " + gatewayPath(m):
			// The first write succeeded or a competing writer created it.
			fmt.Fprint(w, `{"httpMethod":"GET","authorizationType":"NONE"}`)
		default:
			t.Errorf("unexpected operation after unconfirmed write: %s", op)
		}
		return true
	}
	target := gatewayTarget{deployChannel(t, f).emulator, "us-east-1", m, gatewayWrites}
	wanted := desiredGateway(m)
	err := target.apply(t.Context(), nil, wanted, gatewayWrites(nil, wanted), gatewayWrites(wanted, nil))
	if err == nil || !strings.Contains(err.Error(), "previous method could not be confirmed") {
		t.Fatalf("did not report uncertain state: %v", err)
	}
}

// The loopback SDK exercise checks a successful path replacement and response
// updates. Here fail after PutIntegration has discarded the previous mapping.
func TestGatewayMethodRestoresResponsesAndChecksTheOwner(t *testing.T) {
	const base = "/restapis/id-Api/resources/id-Books/methods/GET"
	const arn = "arn:aws:apigateway:us-east-1::" + base
	const source = `{"RestApiId":"id-Api","ResourceId":"id-Books","HttpMethod":"GET","AuthorizationType":"NONE","MethodResponses":[{"StatusCode":"200"}],"Integration":{"Type":"MOCK","RequestTemplates":{"application/json":"first"},"IntegrationResponses":[{"StatusCode":"200"}]}}`
	original, err := provision.ParseMethod([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	state := desiredGateway(original)
	var writes []string
	foreign := false
	f := newFakeEmulator(t)
	f.more = func(w http.ResponseWriter, r *http.Request, op string, _ url.Values, body []byte) bool {
		switch op {
		case "ListStackResources":
			rows := pathRow("Api", "AWS::ApiGateway::RestApi", "CREATE_COMPLETE")
			if !foreign {
				rows += pathRow("Books", provision.PathType, "CREATE_COMPLETE")
			}
			fmt.Fprintf(w, pathList, rows, "")
		case "DescribeStackResources":
			fmt.Fprint(w, "<R><DescribeStackResourcesResult><StackResources/></DescribeStackResourcesResult></R>")
		case "GET " + base:
			_ = json.NewEncoder(w).Encode(state)
		case "PUT " + base + "/integration":
			writes = append(writes, op)
			state.MethodIntegration.IntegrationResponses = nil
			if json.Unmarshal(body, &state.MethodIntegration) != nil {
				w.WriteHeader(http.StatusBadRequest)
			}
		case "PUT " + base + "/integration/responses/200":
			writes = append(writes, op)
			state.MethodIntegration.IntegrationResponses = map[string]provision.IntegrationResponse{"200": {StatusCode: "200"}}
		default:
			return false
		}
		return true
	}
	c := deployChannel(t, f)
	c.patience = 200 * time.Millisecond
	req := customRequest{RequestType: "Update", StackId: testStack, LogicalResourceId: "Read", PhysicalResourceId: arn, ResourceType: provision.MethodType, sent: time.Now(), OldResourceProperties: json.RawMessage(source), ResourceProperties: json.RawMessage(strings.Replace(source, "first", "second", 1))}
	call := func() error {
		t.Helper()
		_, _, err := c.gatewayMethod(t.Context(), "us-east-1", req)
		return err
	}
	f.failing["PUT "+base+"/integration/responses/200"] = 1
	if err := call(); err == nil || !state.matches(desiredGateway(original)) || len(writes) != 3 {
		t.Fatalf("failed update did not restore the old mapping: %v, writes %v, state %+v", err, writes, state)
	}
	writes = nil
	foreign = true
	if err := call(); err == nil || len(writes) > 0 {
		t.Fatalf("foreign path: %v, writes %v", err, writes)
	}
	foreign = false
	req.RequestType = "Create"
	req.PhysicalResourceId = ""
	if err := call(); err == nil || len(writes) > 0 {
		t.Fatalf("adopted an existing method: %v, writes %v", err, writes)
	}
	req.RequestType, req.PhysicalResourceId = "Update", arn
	f.trail = startedBy(deployKey)
	denied := false
	f.roles = map[string]fakeRole{"deploy": {arn: deployRole, id: "AROADEPLOYROLE01", allowed: func(action, resource string, _ map[string]string) bool {
		if action == "apigateway:PUT" && resource == arn+"/integration/responses/200" {
			denied = true
			return false
		}
		return true
	}}}
	if err := call(); err == nil || !denied || len(writes) > 0 {
		t.Fatalf("missing response grant: %v, denied %v, writes %v", err, denied, writes)
	}
}
