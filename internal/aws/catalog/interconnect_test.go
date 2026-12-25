package catalog

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const interconnectFile = `{"environments":[
{"region":"us-east-1","environmentId":"cloud-1","provider":{"cloudServiceProvider":"Example Cloud"},"location":"east","state":"available","type":"Multicloud","bandwidths":{"available":["1Gbps"],"supported":["1Gbps","10Gbps"]},"activationPageUrl":"https://partner.example/activate","remoteIdentifierType":"account"},
{"region":"us-east-1","environmentId":"cloud-2","provider":{"cloudServiceProvider":"Example Cloud"},"location":"west","state":"limited","type":"Multicloud","bandwidths":{"available":["1Gbps"],"supported":["1Gbps"]}},
{"region":"us-east-1","environmentId":"mile-1","provider":{"lastMileProvider":"Example Cloud"},"location":"metro","state":"available","type":"LastMile","bandwidths":{"available":["1Gbps"],"supported":["1Gbps"]}},
{"region":"us-east-1","environmentId":"other-1","provider":{"cloudServiceProvider":"Other Cloud"},"location":"east","state":"available","type":"Multicloud","bandwidths":{"available":["1Gbps"],"supported":["1Gbps"]}},
{"region":"us-east-1","environmentId":"closed-1","provider":{"cloudServiceProvider":"Closed Cloud"},"location":"east","state":"unavailable","type":"Multicloud","bandwidths":{"available":["1Gbps"],"supported":["1Gbps"]}},
{"region":"ap-northeast-1","environmentId":"tokyo-1","provider":{"cloudServiceProvider":"Example Cloud"},"location":"east","state":"available","type":"Multicloud","bandwidths":{"available":["1Gbps"],"supported":["1Gbps"]}}]}`

func loadInterconnect(t *testing.T, content string) (*InterconnectEnvironments, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "environments.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadInterconnectEnvironments(path)
}

func interconnectHarness(t *testing.T) (h *harness, gateway string) {
	t.Helper()
	h = newHarness(t, interconnect, directConnect)
	environments, err := loadInterconnect(t, interconnectFile)
	if err != nil {
		t.Fatal(err)
	}
	h.engine.cfg.Interconnect = environments
	created := h.json1("directconnect", "CreateDirectConnectGateway", map[string]any{"directConnectGatewayName": "hub"})
	expect(t, created, 200, "")
	return h, str(lookupPath(created.body, "directConnectGateway.directConnectGatewayId"))
}

// TestInterconnectFileIsValidated keeps a wrong operator file from starting.
func TestInterconnectFileIsValidated(t *testing.T) {
	for change, replacement := range map[string]string{
		`"environments":[`:                 `"extra":1,"environments":[`,
		`"region":"us-east-1",`:            ``,
		`"cloud-2"`:                        `"cloud-1"`,
		`https://partner`:                  `http://partner`,
		`"supported":["1Gbps","10Gbps"]`:   `"supported":["10Gbps"]`,
		`"location":"west",`:               ``,
		`"state":"limited"`:                `"state":"open"`,
		`"remoteIdentifierType":"account"`: `"note":"x"`,
		`"type":"Multicloud"`:              `"type":"LastMile"`,
		`"type":"LastMile"`:                `"type":"Multicloud"`,
	} {
		if _, err := loadInterconnect(t, strings.Replace(interconnectFile, change, replacement, 1)); err == nil {
			t.Errorf("loaded a file with %q for %q", replacement, change)
		}
	}
	environments, err := loadInterconnect(t, interconnectFile)
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, interconnect)
	cfg := h.engine.cfg
	cfg.Interconnect, cfg.Regions = environments, []string{"us-east-1"}
	if _, err := New(h.db, cfg, []*Service{interconnect}); err == nil || !strings.Contains(err.Error(), "ap-northeast-1") {
		t.Fatalf("an environment of a Region that is not served: %v", err)
	}
}

func TestInterconnectConnectionStaysRequested(t *testing.T) {
	h, gateway := interconnectHarness(t)
	call := func(op string, input map[string]any) reply { return h.json1(interconnectModel, op, input) }
	create := func(environment string, more map[string]any) reply {
		input := map[string]any{"environmentId": environment, "bandwidth": "1Gbps", "attachPoint": map[string]any{"directConnectGateway": gateway}}
		for member, value := range more {
			input[member] = value
		}
		return call("CreateConnection", input)
	}
	count := func(op, member string, input map[string]any, want int) {
		t.Helper()
		got := call(op, input)
		expect(t, got, 200, "")
		if items, ok := got.body[member].([]any); !ok || len(items) != want {
			t.Fatalf("%s %v: %s, want %d", op, input, got.raw, want)
		}
	}

	count("ListEnvironments", "environments", map[string]any{}, 5)
	count("ListEnvironments", "environments", map[string]any{"location": "east"}, 3)
	count("ListEnvironments", "environments", map[string]any{"provider": map[string]any{"lastMileProvider": "Example Cloud"}}, 1)
	shown := call("GetEnvironment", map[string]any{"id": "cloud-1"})
	expect(t, shown, 200, "")
	if strings.Contains(shown.raw, "region") || lookupPath(shown.body, "environment.location") != "east" {
		t.Fatalf("environment %s", shown.raw)
	}
	expect(t, call("GetEnvironment", map[string]any{"id": "tokyo-1"}), 404, "ResourceNotFoundException")

	points := call("ListAttachPoints", map[string]any{"environmentId": "cloud-1"})
	expect(t, points, 200, "")
	if points.raw != `{"attachPoints":[{"identifier":"`+gateway+`","name":"hub","type":"DirectConnectGateway"}]}` {
		t.Fatalf("attach points %s", points.raw)
	}
	// The form of the console shows the one kind of attach point that a request can name.
	if offered := h.binding(interconnectModel).describe().InputShapes["AttachPoint"].Members; len(offered) != 1 || offered[0].Name != "directConnectGateway" {
		t.Fatalf("offered attach points %v", offered)
	}
	expect(t, call("ListAttachPoints", map[string]any{"environmentId": "missing"}), 404, "ResourceNotFoundException")

	expect(t, create("tokyo-1", nil), 404, "ResourceNotFoundException")
	expect(t, create("closed-1", nil), 400, "InterconnectClientException")
	expect(t, create("cloud-1", map[string]any{"bandwidth": "10Gbps"}), 400, "InterconnectClientException")
	expect(t, create("cloud-1", map[string]any{"bandwidth": "fast"}), 400, "InterconnectValidationException")
	expect(t, create("cloud-1", map[string]any{"attachPoint": map[string]any{"directConnectGateway": "00000000-0000-4000-8000-000000000000"}}), 404, "ResourceNotFoundException")
	expect(t, create("cloud-1", map[string]any{"attachPoint": map[string]any{"arn": "arn:aws:interconnect:us-east-1:000000000000:connection/mcc-abcd1234"}}), 404, "ResourceNotFoundException")

	request := map[string]any{"clientToken": "t-1", "tags": map[string]any{"team": "a"}, "remoteAccount": map[string]any{"identifier": "project-7"}}
	first := create("cloud-1", request)
	expect(t, first, 200, "")
	connection := first.body["connection"].(map[string]any)
	id := str(connection["id"])
	for member, want := range map[string]any{"state": "requested", "description": id, "location": "east", "type": "Multicloud", "ownerAccount": "000000000000",
		"arn": "arn:aws:interconnect:us-east-1:000000000000:connection/" + id, "tags.team": "a", "provider.cloudServiceProvider": "Example Cloud"} {
		if got := lookupPath(connection, member); got != want {
			t.Errorf("%s is %v, want %v", member, got, want)
		}
	}
	if !strings.HasPrefix(id, "mcc-") || len(str(connection["activationKey"])) != 36 || strings.Contains(first.raw, "project-7") {
		t.Fatalf("connection %s", first.raw)
	}
	if again := create("cloud-1", request); again.raw != first.raw {
		t.Fatalf("the repeated token answers %s", again.raw)
	}
	request["description"] = "another"
	expect(t, create("cloud-1", request), 409, "ConflictException")

	// Two connections per provider, whichever environment they use; a last mile
	// provider of the same name is another provider. Four requested in total.
	expect(t, create("cloud-2", map[string]any{"description": "second"}), 200, "")
	expect(t, create("cloud-1", nil), 402, "ServiceQuotaExceededException")
	mile := create("mile-1", nil)
	expect(t, mile, 200, "")
	if !strings.HasPrefix(str(lookupPath(mile.body, "connection.id")), "lmcc-") {
		t.Fatalf("last mile connection %s", mile.raw)
	}
	expect(t, create("mile-1", nil), 200, "")
	expect(t, create("other-1", nil), 402, "ServiceQuotaExceededException")

	count("ListConnections", "connections", map[string]any{}, 4)
	count("ListConnections", "connections", map[string]any{"environmentId": "cloud-1"}, 1)
	count("ListConnections", "connections", map[string]any{"provider": map[string]any{"cloudServiceProvider": "Example Cloud"}}, 2)
	count("ListConnections", "connections", map[string]any{"state": "available"}, 0)
	count("ListConnections", "connections", map[string]any{"attachPoint": map[string]any{"directConnectGateway": gateway}}, 4)
	if other := h.jsonIn("ap-northeast-1", interconnectModel, "GetConnection", map[string]any{"identifier": id}); other.status != 404 {
		t.Fatalf("another Region reads the connection: %s", other.raw)
	}

	expect(t, call("UpdateConnection", map[string]any{"identifier": id, "bandwidth": "1Gbps"}), 400, "InterconnectClientException")
	expect(t, call("UpdateConnection", map[string]any{"identifier": id, "description": "renamed", "clientToken": "u-1"}), 200, "")
	h.now = h.now.AddDate(1, 0, 0)
	kept := call("GetConnection", map[string]any{"identifier": id})
	if lookupPath(kept.body, "connection.state") != "requested" || lookupPath(kept.body, "connection.description") != "renamed" ||
		lookupPath(kept.body, "connection.activationKey") != connection["activationKey"] {
		t.Fatalf("after a year: %s", kept.raw)
	}
	gone := call("DeleteConnection", map[string]any{"identifier": id, "clientToken": "d-1"})
	expect(t, gone, 200, "")
	if lookupPath(gone.body, "connection.state") != "deleting" {
		t.Fatalf("deletion %s", gone.raw)
	}
	expect(t, call("GetConnection", map[string]any{"identifier": id}), 404, "ResourceNotFoundException")
	expect(t, create("other-1", nil), 200, "")
	expect(t, call("AcceptConnectionProposal", map[string]any{}), 501, "UnknownOperationException")
}

// TestInterconnectAuthorization checks the resources of the service
// authorization reference.
func TestInterconnectAuthorization(t *testing.T) {
	h, gateway := interconnectHarness(t)
	input := func(environment string) map[string]any {
		return map[string]any{"environmentId": environment, "bandwidth": "1Gbps", "attachPoint": map[string]any{"directConnectGateway": gateway}, "tags": map[string]any{"a": "b"}}
	}
	calls := func(op string, in map[string]any) []string {
		t.Helper()
		h.policy.calls = nil
		expect(t, h.json1(interconnectModel, op, in), 200, "")
		var asked []string
		for _, call := range h.policy.calls {
			asked = append(asked, strings.TrimPrefix(call, "simulator-admin "))
		}
		return asked
	}
	created := calls("CreateConnection", input("mile-1"))
	arn := "arn:aws:interconnect:us-east-1:000000000000:connection/"
	if len(created) != 2 || !strings.HasPrefix(created[0], "interconnect:CreateConnection "+arn+"lmcc-") || created[1] != strings.Replace(created[0], "CreateConnection", "TagResource", 1) {
		t.Fatalf("creation asks for %v", created)
	}
	arn = strings.TrimPrefix(created[0], "interconnect:CreateConnection ")
	for op, want := range map[string]struct {
		in       map[string]any
		resource string
	}{
		"ListEnvironments":    {map[string]any{}, "*"},
		"ListConnections":     {map[string]any{}, "*"},
		"ListAttachPoints":    {map[string]any{"environmentId": "mile-1"}, "*"},
		"ListTagsForResource": {map[string]any{"arn": arn}, "*"},
		"TagResource":         {map[string]any{"arn": arn, "tags": map[string]any{"c": "d"}}, arn},
		"UntagResource":       {map[string]any{"arn": arn, "tagKeys": []any{"c"}}, arn},
		"GetConnection":       {map[string]any{"identifier": arn[strings.LastIndex(arn, "/")+1:]}, arn},
		"UpdateConnection":    {map[string]any{"identifier": arn[strings.LastIndex(arn, "/")+1:], "description": "d"}, arn},
		"GetEnvironment":      {map[string]any{"id": "mile-1"}, "arn:aws:interconnect:us-east-1:000000000000:environment/mile-1"},
	} {
		if got := calls(op, want.in); !slices.Equal(got, []string{"interconnect:" + op + " " + want.resource}) {
			t.Errorf("%s asks for %v, want %s", op, got, want.resource)
		}
	}
}

// TestCBORRequestIsRefusedInCBOR checks the answer to the protocol that the
// simulator does not read.
func TestCBORRequestIsRefusedInCBOR(t *testing.T) {
	h := newHarness(t, interconnect)
	request := httptest.NewRequest("POST", "/service/Interconnect/operation/ListEnvironments", strings.NewReader("\xa0"))
	request.Header.Set("Smithy-Protocol", "rpc-v2-cbor")
	request.Header.Set("Content-Type", "application/cbor")
	sign(request, "interconnect", "us-east-1")
	if !h.engine.Owns(request) {
		t.Fatal("the request goes to another service")
	}
	answer := httptest.NewRecorder()
	h.engine.ServeHTTP(answer, request)
	if body := answer.Body.String(); answer.Code != 501 || answer.Header().Get("Smithy-Protocol") != "rpc-v2-cbor" ||
		!strings.HasPrefix(body, "\xa2\x78\x06__type\x78\x19UnknownOperationException\x78\x07message\x78") {
		t.Fatalf("%d %q", answer.Code, body)
	}
	for header, value := range map[string]string{"Smithy-Protocol": "", "Authorization": ""} {
		other := request.Clone(request.Context())
		other.Header.Set(header, value)
		if h.engine.Owns(other) {
			t.Errorf("a request without %s is taken as CBOR for AWS Interconnect", header)
		}
	}
}
