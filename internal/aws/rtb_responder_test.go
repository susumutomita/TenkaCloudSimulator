package aws

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// A bid request crosses a link only after the responder gateway accepted it,
// and is answered by the local load balancer the responder gateway names.
func TestRTBFabricDeliversBidRequestsOverAnActiveLink(t *testing.T) {
	h := newELBHarness(t)
	services := slices.DeleteFunc(catalog.Services(), func(s *catalog.Service) bool { return s.Model != "rtbfabric" })
	engine, err := catalog.New(h.store.Database(), catalog.Config{Regions: Regions, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Authorize: h.gateway.Identities.DecisionContext, RTBResponder: RTBResponder(func() *Gateway { return h.gateway })}, services)
	if err != nil {
		t.Fatal(err)
	}
	h.gateway.Catalog, h.gateway.CatalogOwns = engine, engine.Owns
	send := func(principal, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		for name, value := range map[string]string{"X-Simulator-Service": "rtbfabric", "X-Simulator-Region": "us-east-1", "X-Simulator-Principal": principal, "Content-Type": "application/json"} {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		h.gateway.ServeHTTP(w, r)
		return w
	}
	call := func(principal string, status int, method, path, body string) map[string]any {
		t.Helper()
		w, out := send(principal, method, path, body), map[string]any{}
		if w.Code != status {
			t.Fatalf("%s %s: want %d, got %d %s", method, path, status, w.Code, w.Body.String())
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	admin := core.Administrator
	lb := h.loadBalancer("Bidder")
	h.ok("CreateListener", "LoadBalancerArn", lb.LoadBalancerArn, "Protocol", "HTTP", "Port", "8080", "DefaultActions.member.1.Type", "fixed-response",
		"DefaultActions.member.1.FixedResponseConfig.StatusCode", "200", "DefaultActions.member.1.FixedResponseConfig.ContentType", "application/json", "DefaultActions.member.1.FixedResponseConfig.MessageBody", `{"id":"bid"}`)
	network := `"vpcId":"vpc-0123456789abcdef0","subnetIds":["subnet-0123456789abcdef0"],"securityGroupIds":["sg-0123456789abcdef0"]`
	requester := call(admin, 200, "POST", "/requester-gateway", `{`+network+`,"clientToken":"a"}`)["gatewayId"].(string)
	responder := call(admin, 200, "POST", "/responder-gateway", `{`+network+`,"clientToken":"b","port":8080,"protocol":"HTTP","domainName":"`+lb.DNSName+`"}`)["gatewayId"].(string)
	const logs = `"logSettings":{"applicationLogs":{"sampling":{"errorLog":0,"filterLog":0}}}`
	request := `{"peerGatewayId":"` + responder + `","httpResponderAllowed":true,` + logs + `}`

	call(admin, 400, "POST", "/gateway/"+responder+"/create-link", strings.Replace(request, responder, requester, 1)) // Only a requester gateway asks.
	link := call(admin, 200, "POST", "/gateway/"+requester+"/create-link", request)
	id, _ := link["linkId"].(string)
	mine, theirs := "/gateway/"+requester+"/link/"+id, "/gateway/"+responder+"/link/"+id
	bid := "/_rtbfabric/us-east-1/" + requester + "/link/" + id
	if link["status"] != "REQUESTED" || link["direction"] != "REQUEST" {
		t.Fatal("created link", link)
	}
	if w := send(admin, "POST", bid, `{}`); w.Code != 503 || w.Header().Get("x-amz-response-source") != "RTBFabric" || !strings.Contains(w.Body.String(), "Service temporarily unavailable") {
		t.Fatal("bid request over a REQUESTED link", w.Code, w.Header(), w.Body.String())
	}
	call(admin, 400, "POST", mine+"/accept", `{`+logs+`}`)
	call("stranger", 403, "POST", theirs+"/accept", `{`+logs+`}`)
	if accepted := call(admin, 200, "POST", theirs+"/accept", `{`+logs+`,"attributes":{"customerProvidedId":"partner"}}`); accepted["status"] != "ACTIVE" || accepted["direction"] != "RESPONSE" {
		t.Fatal("accepted link", accepted)
	}
	call(admin, 409, "POST", theirs+"/reject", "")
	if seen := call(admin, 200, "GET", mine, ""); seen["status"] != "ACTIVE" || seen["attributes"] != nil {
		t.Fatal("requester's side", seen)
	}
	for _, path := range []string{"/requester-gateway/" + requester, "/responder-gateway/" + responder} {
		if gateway := call(admin, 200, "GET", path, ""); fmt.Sprint(gateway["activeLinksCount"], gateway["totalLinksCount"]) != "1 1" {
			t.Fatal("link counts", gateway)
		}
		call(admin, 400, "DELETE", path, "")
	}
	w := send(admin, "POST", bid+"/openrtb?x=1", `{"id":"1"}`)
	if w.Code != 200 || w.Body.String() != `{"id":"bid"}` || w.Header().Get("x-amz-response-source") != "Responder" || w.Header().Get("x-amz-rtb-link-id") != id || w.Header().Get("X-Simulator-RTB-Latency-Limit-Ms") != "1500" {
		t.Fatal("bid response", w.Code, w.Header(), w.Body.String())
	}
	if w := send(admin, "POST", "/_rtbfabric/us-east-1/"+responder+"/link/"+id, `{}`); w.Code != 404 {
		t.Fatal("bid request to the responder gateway", w.Code, w.Body.String())
	}
	call(admin, 200, "DELETE", theirs, "")
	call(admin, 404, "GET", mine, "")
	if w := send(admin, "POST", bid, `{}`); w.Code != 404 {
		t.Fatal("bid request over a deleted link", w.Code, w.Body.String())
	}
}
