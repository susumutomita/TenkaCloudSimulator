package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	latticeVpcA    = "vpc-0123456789abcdef0"
	latticeVpcB    = "vpc-0fedcba9876543210"
	latticeAllowed = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"vpc-lattice-svcs:Invoke","Resource":"*"}]}`
)

// latticeCall sends one signed VPC Lattice request in a Region.
func (h *harness) latticeCall(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body = []byte(latticeJSON(h.t, input))
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	sign(req, "vpc-lattice", region)
	return h.do(req)
}

func latticeJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (h *harness) lattice(method, path string, input any) reply {
	h.t.Helper()
	return h.latticeCall("us-east-1", method, path, input)
}

func (h *harness) latticeOK(method, path string, input any) map[string]any {
	h.t.Helper()
	r := h.lattice(method, path, input)
	if r.status < 200 || r.status > 299 {
		h.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r.body
}

// latticeTraffic sends one data-plane request as a simulator identity.
func (h *harness) latticeTraffic(region, principal, method, vpc, domain, port, path string) reply {
	h.t.Helper()
	req := httptest.NewRequest(method, "/_vpc-lattice/"+region+"/"+vpc+"/"+domain+"/"+port+path, nil)
	req.Header.Set("X-Simulator-Service", "vpc-lattice")
	req.Header.Set("X-Simulator-Region", region)
	if principal != "" {
		req.Header.Set("X-Simulator-Principal", principal)
	}
	return h.do(req)
}

type latticeFixture struct {
	network, networkARN, service, serviceARN, domain, listener string
}

// latticeBase creates a service network, a service and an HTTP listener on
// port 80 that answers 404.
func (h *harness) latticeBase(name string) latticeFixture {
	h.t.Helper()
	network := h.latticeOK("POST", "/servicenetworks", map[string]any{"name": name + "-net"})
	service := h.latticeOK("POST", "/services", map[string]any{"name": name})
	listener := h.latticeOK("POST", "/services/"+service["id"].(string)+"/listeners", map[string]any{"name": "http", "protocol": "HTTP",
		"defaultAction": map[string]any{"fixedResponse": map[string]any{"statusCode": 404}}})
	return latticeFixture{network: network["id"].(string), networkARN: network["arn"].(string), service: service["id"].(string), serviceARN: service["arn"].(string),
		domain: service["dnsEntry"].(map[string]any)["domainName"].(string), listener: listener["id"].(string)}
}

// latticeConnect associates the service and a VPC with the service network.
func (h *harness) latticeConnect(f latticeFixture, vpc string) (string, string) {
	h.t.Helper()
	service := h.latticeOK("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service})
	client := h.latticeOK("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": vpc})
	return service["id"].(string), client["id"].(string)
}

func latticeCounts(network map[string]any) string {
	return fmt.Sprintf("%v %v", network["numberOfAssociatedServices"], network["numberOfAssociatedVPCs"])
}

func (h *harness) latticeRows(kind string) int {
	h.t.Helper()
	return h.rows("SELECT count(*) FROM aws_catalog_resources WHERE service='vpc-lattice' AND kind=?", kind)
}

func latticeMembers(t *testing.T, r reply, status int, code string, members map[string]string) {
	t.Helper()
	expect(t, r, status, code)
	for name, want := range members {
		if r.body[name] != want {
			t.Fatalf("%s: want %q, got %v in %s", name, want, r.body[name], r.raw)
		}
	}
}

func TestLatticeServiceAssociationLifecycleOverHTTP(t *testing.T) {
	h := newHarness(t, vpcLattice)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	f := h.latticeBase("web")
	created := h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.networkARN, "serviceIdentifier": f.serviceARN, "tags": map[string]any{"team": "a"}})
	expect(t, created, 200, "")
	id, arn := created.body["id"].(string), created.body["arn"].(string)
	if len(id) != 22 || !strings.HasPrefix(id, "snsa-") || arn != "arn:aws:vpc-lattice:us-east-1:000000000000:servicenetworkserviceassociation/"+id ||
		created.body["status"] != "ACTIVE" || created.body["createdBy"] != "000000000000" || created.body["dnsEntry"].(map[string]any)["domainName"] != f.domain {
		t.Fatalf("create output: %s", created.raw)
	}
	if _, extra := created.body["serviceId"]; extra {
		t.Fatalf("create output carries members outside its shape: %s", created.raw)
	}
	for _, identifier := range []string{id, arn} {
		got := h.latticeOK("GET", "/servicenetworkserviceassociations/"+url.PathEscape(identifier), nil)
		want := map[string]any{"id": id, "arn": arn, "status": "ACTIVE", "createdBy": "000000000000", "createdAt": "2026-11-06T12:00:00.123Z",
			"serviceId": f.service, "serviceName": "web", "serviceArn": f.serviceARN, "serviceNetworkId": f.network, "serviceNetworkName": "web-net", "serviceNetworkArn": f.networkARN}
		for name, value := range want {
			if got[name] != value {
				t.Fatalf("get %s: want %v, got %v", name, value, got[name])
			}
		}
		if len(got) != len(want)+1 || got["dnsEntry"].(map[string]any)["domainName"] != f.domain {
			t.Fatalf("get output: %v", got)
		}
	}
	if tags := h.latticeOK("GET", "/tags/"+url.PathEscape(arn), nil); fmt.Sprint(tags["tags"]) != "map[team:a]" {
		t.Fatalf("tags: %v", tags)
	}
	if network := h.latticeOK("GET", "/servicenetworks/"+f.network, nil); latticeCounts(network) != "1 0" {
		t.Fatalf("counts: %v", network)
	}
	latticeMembers(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service}),
		409, "ConflictException", map[string]string{"resourceId": f.service, "resourceType": "servicenetworkserviceassociation"})
	latticeMembers(t, h.lattice("DELETE", "/services/"+f.service, nil), 409, "ConflictException", map[string]string{"resourceId": f.service, "resourceType": "service"})
	latticeMembers(t, h.lattice("DELETE", "/servicenetworks/"+f.network, nil), 409, "ConflictException", map[string]string{"resourceId": f.network, "resourceType": "servicenetwork"})
	if h.latticeRows("service") != 1 || h.latticeRows("serviceNetwork") != 1 || h.latticeRows("listener") != 1 {
		t.Fatal("a refused delete removed a resource")
	}
	deleted := h.latticeOK("DELETE", "/servicenetworkserviceassociations/"+id, nil)
	if len(deleted) != 3 || deleted["id"] != id || deleted["arn"] != arn || deleted["status"] != "DELETE_IN_PROGRESS" {
		t.Fatalf("delete output: %v", deleted)
	}
	for _, method := range []string{"GET", "DELETE"} {
		latticeMembers(t, h.lattice(method, "/servicenetworkserviceassociations/"+id, nil), 404, "ResourceNotFoundException",
			map[string]string{"resourceId": id, "resourceType": "servicenetworkserviceassociation"})
	}
	if network := h.latticeOK("GET", "/servicenetworks/"+f.network, nil); fmt.Sprint(network["numberOfAssociatedServices"]) != "0" {
		t.Fatalf("count after delete: %v", network)
	}
	expect(t, h.lattice("DELETE", "/services/"+f.service, nil), 200, "")
	expect(t, h.lattice("DELETE", "/servicenetworks/"+f.network, nil), 204, "")
}

func TestLatticeVpcAssociationLifecycleOverHTTP(t *testing.T) {
	h := newHarness(t, vpcLattice)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	f := h.latticeBase("web")
	other := h.latticeOK("POST", "/servicenetworks", map[string]any{"name": "other"})["id"].(string)
	created := h.latticeOK("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": latticeVpcA,
		"securityGroupIds": []any{"sg-0123456789abcdef0"}, "privateDnsEnabled": false})
	id, arn := created["id"].(string), created["arn"].(string)
	if len(id) != 22 || !strings.HasPrefix(id, "snva-") || arn != "arn:aws:vpc-lattice:us-east-1:000000000000:servicenetworkvpcassociation/"+id || created["status"] != "ACTIVE" ||
		created["createdBy"] != "000000000000" || fmt.Sprint(created["securityGroupIds"]) != "[sg-0123456789abcdef0]" || created["privateDnsEnabled"] != false || len(created) != 6 {
		t.Fatalf("create output: %v", created)
	}
	// "You can connect a VPC to only one service network through an association."
	for _, network := range []string{f.network, other} {
		latticeMembers(t, h.lattice("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": network, "vpcIdentifier": latticeVpcA}),
			409, "ConflictException", map[string]string{"resourceId": latticeVpcA, "resourceType": "servicenetworkvpcassociation"})
	}
	h.now = h.now.Add(time.Hour)
	updated := h.latticeOK("PATCH", "/servicenetworkvpcassociations/"+url.PathEscape(arn), map[string]any{"securityGroupIds": []any{"sg-01234567", "sg-89abcdef"}})
	if len(updated) != 5 || updated["id"] != id || updated["arn"] != arn || updated["status"] != "ACTIVE" || fmt.Sprint(updated["securityGroupIds"]) != "[sg-01234567 sg-89abcdef]" {
		t.Fatalf("update output: %v", updated)
	}
	got := h.latticeOK("GET", "/servicenetworkvpcassociations/"+id, nil)
	if got["vpcId"] != latticeVpcA || got["serviceNetworkId"] != f.network || got["serviceNetworkName"] != "web-net" || got["serviceNetworkArn"] != f.networkARN ||
		got["createdAt"] != "2026-11-06T12:00:00.123Z" || got["lastUpdatedAt"] != "2026-11-06T13:00:00.123Z" || fmt.Sprint(got["securityGroupIds"]) != "[sg-01234567 sg-89abcdef]" {
		t.Fatalf("get output: %v", got)
	}
	// A list that names one security group twice is refused and the stored list stays.
	h.now = h.now.Add(time.Hour)
	latticeMembers(t, h.lattice("PATCH", "/servicenetworkvpcassociations/"+id, map[string]any{"securityGroupIds": []any{"sg-01234567", "sg-01234567"}}),
		400, "ValidationException", map[string]string{"reason": "fieldValidationFailed"})
	if again := h.latticeOK("GET", "/servicenetworkvpcassociations/"+id, nil); fmt.Sprint(again["securityGroupIds"]) != "[sg-01234567 sg-89abcdef]" || again["lastUpdatedAt"] != "2026-11-06T13:00:00.123Z" {
		t.Fatalf("a refused update changed the association: %v", again)
	}
	if network := h.latticeOK("GET", "/servicenetworks/"+f.network, nil); latticeCounts(network) != "0 1" {
		t.Fatalf("counts: %v", network)
	}
	expect(t, h.lattice("DELETE", "/servicenetworks/"+f.network, nil), 409, "ConflictException")
	for _, query := range []string{"vpcIdentifier=" + latticeVpcA, "serviceNetworkIdentifier=" + f.network, "serviceNetworkIdentifier=" + url.QueryEscape(f.networkARN) + "&vpcIdentifier=" + latticeVpcA} {
		items := h.latticeOK("GET", "/servicenetworkvpcassociations?"+query, nil)["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != id || items[0].(map[string]any)["vpcId"] != latticeVpcA {
			t.Fatalf("list %s: %v", query, items)
		}
	}
	for _, query := range []string{"vpcIdentifier=" + latticeVpcB, "serviceNetworkIdentifier=" + other, "serviceNetworkIdentifier=" + other + "&vpcIdentifier=" + latticeVpcA} {
		if items := h.latticeOK("GET", "/servicenetworkvpcassociations?"+query, nil)["items"].([]any); len(items) != 0 {
			t.Fatalf("list %s matched: %v", query, items)
		}
	}
	deleted := h.latticeOK("DELETE", "/servicenetworkvpcassociations/"+id, nil)
	if len(deleted) != 3 || deleted["status"] != "DELETE_IN_PROGRESS" {
		t.Fatalf("delete output: %v", deleted)
	}
	latticeMembers(t, h.lattice("PATCH", "/servicenetworkvpcassociations/"+id, map[string]any{"securityGroupIds": []any{"sg-01234567"}}), 404, "ResourceNotFoundException",
		map[string]string{"resourceId": id, "resourceType": "servicenetworkvpcassociation"})
	// The VPC is free again once its association is gone.
	expect(t, h.lattice("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": other, "vpcIdentifier": latticeVpcA}), 200, "")
}

func TestLatticeAssociationRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	foreign := strings.Replace(f.networkARN, "us-east-1", "ap-northeast-1", 1)
	account := strings.Replace(f.serviceARN, "000000000000", "111111111111", 1)
	service := func(extra map[string]any) map[string]any {
		input := map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service}
		for key, value := range extra {
			input[key] = value
		}
		return input
	}
	vpc := func(extra map[string]any) map[string]any {
		input := map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": latticeVpcA}
		for key, value := range extra {
			input[key] = value
		}
		return input
	}
	cases := []struct {
		name, path string
		input      map[string]any
		status     int
		code       string
		members    map[string]string
	}{
		{"missing network", "/servicenetworkserviceassociations", service(map[string]any{"serviceNetworkIdentifier": "sn-00000000000000000"}), 404, "ResourceNotFoundException", map[string]string{"resourceId": "sn-00000000000000000", "resourceType": "servicenetwork"}},
		{"missing service", "/servicenetworkserviceassociations", service(map[string]any{"serviceIdentifier": "svc-00000000000000000"}), 404, "ResourceNotFoundException", map[string]string{"resourceId": "svc-00000000000000000", "resourceType": "service"}},
		{"network of another Region", "/servicenetworkserviceassociations", service(map[string]any{"serviceNetworkIdentifier": foreign}), 404, "ResourceNotFoundException", map[string]string{"resourceId": foreign}},
		{"service of another account", "/servicenetworkserviceassociations", service(map[string]any{"serviceIdentifier": account}), 404, "ResourceNotFoundException", map[string]string{"resourceId": account}},
		{"service ARN as network", "/servicenetworkvpcassociations", vpc(map[string]any{"serviceNetworkIdentifier": "sn-00000000000000000"}), 404, "ResourceNotFoundException", nil},
		{"reserved tag key", "/servicenetworkserviceassociations", service(map[string]any{"tags": map[string]any{"aws:x": "v"}}), 400, "ValidationException", map[string]string{"reason": "other"}},
		{"tag key outside the documented characters", "/servicenetworkvpcassociations", vpc(map[string]any{"tags": map[string]any{"k#x": "v"}}), 400, "ValidationException", nil},
		{"tag value outside the documented characters", "/servicenetworkvpcassociations", vpc(map[string]any{"tags": map[string]any{"k": "v\u0000"}}), 400, "ValidationException", nil},
		{"control character in client token", "/servicenetworkserviceassociations", service(map[string]any{"clientToken": "a\u0000b"}), 400, "ValidationException", nil},
		{"dns options", "/servicenetworkvpcassociations", vpc(map[string]any{"dnsOptions": map[string]any{"privateDnsPreference": "ALL_DOMAINS"}}), 400, "ValidationException", map[string]string{"reason": "other"}},
		{"private dns", "/servicenetworkvpcassociations", vpc(map[string]any{"privateDnsEnabled": true}), 400, "ValidationException", nil},
		{"six security groups", "/servicenetworkvpcassociations", vpc(map[string]any{"securityGroupIds": []any{"sg-00000001", "sg-00000002", "sg-00000003", "sg-00000004", "sg-00000005", "sg-00000006"}}), 400, "ValidationException", map[string]string{"reason": "fieldValidationFailed"}},
		{"repeated security group", "/servicenetworkvpcassociations", vpc(map[string]any{"securityGroupIds": []any{"sg-01234567", "sg-89abcdef", "sg-01234567"}}), 400, "ValidationException", map[string]string{"reason": "fieldValidationFailed"}},
		{"vpc pattern", "/servicenetworkvpcassociations", vpc(map[string]any{"vpcIdentifier": "vpc-xyz"}), 400, "ValidationException", nil},
		{"unknown member", "/servicenetworkserviceassociations", service(map[string]any{"vpcIdentifier": latticeVpcA}), 400, "ValidationException", nil},
	}
	for _, c := range cases {
		latticeMembers(t, h.lattice("POST", c.path, c.input), c.status, c.code, c.members)
		if h.latticeRows(latticeServiceAssociation)+h.latticeRows(latticeVpcAssociation)+h.rows("SELECT count(*) FROM aws_catalog_idempotency") != 0 {
			t.Fatalf("%s stored an association", c.name)
		}
	}
	if network := h.latticeOK("GET", "/servicenetworks/"+f.network, nil); latticeCounts(network) != "0 0" {
		t.Fatalf("counts after refusals: %v", network)
	}
	expect(t, h.lattice("PATCH", "/servicenetworkvpcassociations/snva-00000000000000000", map[string]any{"securityGroupIds": []any{}}), 400, "ValidationException")
	latticeMembers(t, h.lattice("GET", "/servicenetworkserviceassociations", nil), 400, "ValidationException", map[string]string{"reason": "other"})
	expect(t, h.lattice("GET", "/servicenetworkvpcassociations", nil), 400, "ValidationException")
	expect(t, h.lattice("GET", "/servicenetworkserviceassociations?serviceNetworkIdentifier="+f.network+"&maxResults=101", nil), 400, "ValidationException")
}

func TestLatticeAssociationClientTokenReplaysOnlyTheSameRequest(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	second := h.latticeOK("POST", "/services", map[string]any{"name": "api"})["id"].(string)
	input := map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service, "clientToken": "token-1"}
	first := h.latticeOK("POST", "/servicenetworkserviceassociations", input)
	again := h.latticeOK("POST", "/servicenetworkserviceassociations", input)
	if again["id"] != first["id"] || h.latticeRows(latticeServiceAssociation) != 1 {
		t.Fatalf("replay created another association: %v %v", first, again)
	}
	latticeMembers(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": second, "clientToken": "token-1"}),
		409, "ConflictException", map[string]string{"resourceId": "token-1", "resourceType": "servicenetworkserviceassociation"})
	// The same token on the other operation is a different request.
	expect(t, h.lattice("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": latticeVpcA, "clientToken": "token-1"}), 200, "")
	expect(t, h.lattice("DELETE", "/servicenetworkserviceassociations/"+first["id"].(string), nil), 200, "")
	expect(t, h.lattice("POST", "/servicenetworkserviceassociations", input), 409, "ConflictException")
	if h.latticeRows(latticeServiceAssociation) != 0 {
		t.Fatal("a replay of a deleted association created one")
	}
}

func TestLatticeAssociationListsPageInCreationOrder(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	want := []string{h.latticeOK("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service})["id"].(string)}
	for _, name := range []string{"api", "jobs"} {
		service := h.latticeOK("POST", "/services", map[string]any{"name": name})["id"].(string)
		want = append(want, h.latticeOK("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": service})["id"].(string))
	}
	elsewhere := h.latticeOK("POST", "/servicenetworks", map[string]any{"name": "elsewhere"})["id"].(string)
	extra := h.latticeOK("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": elsewhere, "serviceIdentifier": f.service})["id"].(string)
	base := "/servicenetworkserviceassociations?serviceNetworkIdentifier=" + f.network
	var got []string
	token, first := "", ""
	for page := 0; page < 3; page++ {
		path := base + "&maxResults=1"
		if token != "" {
			path += "&nextToken=" + token
		}
		out := h.latticeOK("GET", path, nil)
		items := out["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("page %d holds %d items", page, len(items))
		}
		got = append(got, items[0].(map[string]any)["id"].(string))
		token, _ = out["nextToken"].(string)
		if page == 0 {
			first = token
		}
		if (page < 2) != (token != "") {
			t.Fatalf("page %d token %q", page, token)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("pages %v, want %v", got, want)
	}
	if all := h.latticeOK("GET", base, nil); len(all["items"].([]any)) != 3 || all["nextToken"] != nil {
		t.Fatalf("unpaged list: %v", all)
	}
	// A token belongs to the filters it was issued for.
	expect(t, h.lattice("GET", "/servicenetworkserviceassociations?serviceNetworkIdentifier="+elsewhere+"&nextToken="+first, nil), 400, "ValidationException")
	expect(t, h.lattice("GET", base+"&nextToken=0000000000000000ffffffffffffffff", nil), 400, "ValidationException")
	byService := h.latticeOK("GET", "/servicenetworkserviceassociations?serviceIdentifier="+url.QueryEscape(f.serviceARN), nil)["items"].([]any)
	if len(byService) != 2 || byService[0].(map[string]any)["id"] != want[0] || byService[1].(map[string]any)["id"] != extra {
		t.Fatalf("list by service: %v", byService)
	}
	foreign := strings.Replace(f.serviceARN, "us-east-1", "ap-northeast-1", 1)
	if items := h.latticeOK("GET", "/servicenetworkserviceassociations?serviceIdentifier="+url.QueryEscape(foreign), nil)["items"].([]any); len(items) != 0 {
		t.Fatalf("an ARN of another Region matched: %v", items)
	}
}

func TestLatticeAssociationQuotasCountInTheWritingTransaction(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	for i := 0; i < latticeAssociationsPerNetwork; i++ {
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			VALUES('vpc-lattice','us-east-1','serviceAssociation','%s','snsa-q%016d','svc-q%016d','arn:q:%d','{}','{}',%d,1)`, f.network, i, i, i, 1000+i))
	}
	latticeMembers(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service}),
		402, "ServiceQuotaExceededException", map[string]string{"resourceId": f.network, "resourceType": "servicenetworkserviceassociation", "serviceCode": "vpc-lattice"})
	if h.latticeRows(latticeServiceAssociation) != latticeAssociationsPerNetwork {
		t.Fatal("a refused association was stored")
	}
	// The quota is per service network and per association kind.
	expect(t, h.lattice("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": latticeVpcA}), 200, "")
	other := h.latticeOK("POST", "/servicenetworks", map[string]any{"name": "other"})["id"].(string)
	expect(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": other, "serviceIdentifier": f.service}), 200, "")
	inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE id='snsa-q0000000000000000'")
	expect(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service}), 200, "")
	if network := h.latticeOK("GET", "/servicenetworks/"+f.network, nil); fmt.Sprint(network["numberOfAssociatedServices"]) != "500" {
		t.Fatalf("count: %v", network)
	}
}

func TestLatticeAssociationAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	serviceInput := map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service, "tags": map[string]any{"k": "v"}}
	vpcInput := map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": latticeVpcA, "tags": map[string]any{"k": "v"}}
	for _, c := range []struct {
		deny, path string
		input      map[string]any
	}{
		{"vpc-lattice:CreateServiceNetworkServiceAssociation " + f.networkARN, "/servicenetworkserviceassociations", serviceInput},
		{"vpc-lattice:CreateServiceNetworkServiceAssociation " + f.serviceARN, "/servicenetworkserviceassociations", serviceInput},
		{"vpc-lattice:CreateServiceNetworkServiceAssociation", "/servicenetworkserviceassociations", serviceInput},
		{"vpc-lattice:TagResource", "/servicenetworkserviceassociations", serviceInput},
		{"vpc-lattice:CreateServiceNetworkVpcAssociation " + f.networkARN, "/servicenetworkvpcassociations", vpcInput},
		{"vpc-lattice:TagResource", "/servicenetworkvpcassociations", vpcInput},
	} {
		h.policy.deny = map[string]bool{c.deny: true}
		r := h.lattice("POST", c.path, c.input)
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || h.latticeRows(latticeServiceAssociation)+h.latticeRows(latticeVpcAssociation) != 0 {
			t.Fatalf("deny %s: %s", c.deny, r.raw)
		}
	}
	// A denied caller learns nothing about a network or service that is missing.
	h.policy.deny = map[string]bool{"vpc-lattice:CreateServiceNetworkServiceAssociation": true}
	expect(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": "sn-00000000000000000", "serviceIdentifier": f.service}), 403, "AccessDeniedException")
	// Without tags TagResource is not evaluated, and the three ARNs the
	// service authorization reference lists are.
	h.policy.deny = map[string]bool{"vpc-lattice:TagResource": true}
	h.policy.calls = nil
	created := h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service})
	expect(t, created, 200, "")
	arn := created.body["arn"].(string)
	want := []string{"simulator-admin vpc-lattice:CreateServiceNetworkServiceAssociation " + f.networkARN, "simulator-admin vpc-lattice:CreateServiceNetworkServiceAssociation " + f.serviceARN,
		"simulator-admin vpc-lattice:CreateServiceNetworkServiceAssociation " + arn}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
	h.policy.deny, h.policy.calls = map[string]bool{}, nil
	vpc := h.lattice("POST", "/servicenetworkvpcassociations", vpcInput)
	expect(t, vpc, 200, "")
	vpcARN := vpc.body["arn"].(string)
	want = []string{"simulator-admin vpc-lattice:CreateServiceNetworkVpcAssociation " + f.networkARN, "simulator-admin vpc-lattice:CreateServiceNetworkVpcAssociation " + vpcARN, "simulator-admin vpc-lattice:TagResource " + vpcARN}
	if fmt.Sprint(h.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
	missing := "arn:aws:vpc-lattice:us-east-1:000000000000:servicenetworkserviceassociation/snsa-00000000000000000"
	for _, c := range []struct{ action, method, path, target string }{
		{"GetServiceNetworkServiceAssociation", "GET", "/servicenetworkserviceassociations/", arn},
		{"GetServiceNetworkServiceAssociation", "GET", "/servicenetworkserviceassociations/", missing},
		{"DeleteServiceNetworkServiceAssociation", "DELETE", "/servicenetworkserviceassociations/", arn},
		{"GetServiceNetworkVpcAssociation", "GET", "/servicenetworkvpcassociations/", vpcARN},
		{"UpdateServiceNetworkVpcAssociation", "PATCH", "/servicenetworkvpcassociations/", vpcARN},
		{"DeleteServiceNetworkVpcAssociation", "DELETE", "/servicenetworkvpcassociations/", vpcARN},
	} {
		// A deny on this one association answers like a deny on a missing one.
		h.policy.deny = map[string]bool{"vpc-lattice:" + c.action + " " + c.target: true}
		var input any
		if c.method == "PATCH" {
			input = map[string]any{"securityGroupIds": []any{"sg-01234567"}}
		}
		expect(t, h.lattice(c.method, c.path+url.PathEscape(c.target), input), 403, "AccessDeniedException")
	}
	for action, path := range map[string]string{"ListServiceNetworkServiceAssociations": "/servicenetworkserviceassociations", "ListServiceNetworkVpcAssociations": "/servicenetworkvpcassociations"} {
		h.policy.deny = map[string]bool{"vpc-lattice:" + action + " *": true}
		expect(t, h.lattice("GET", path+"?serviceNetworkIdentifier="+f.network, nil), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	if h.latticeRows(latticeServiceAssociation) != 1 || h.latticeRows(latticeVpcAssociation) != 1 {
		t.Fatal("a denied delete removed an association")
	}
	if got := h.latticeOK("GET", "/servicenetworkvpcassociations/"+vpc.body["id"].(string), nil); got["securityGroupIds"] != nil {
		t.Fatalf("a denied update changed the association: %v", got)
	}
}

func TestLatticeRegionsAreIsolated(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	association, vpc := h.latticeConnect(f, latticeVpcA)
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, map[string]any{"policy": latticeAllowed}), 200, "")
	tokyo := func(method, path string, input any) reply {
		return h.latticeCall("ap-northeast-1", method, path, input)
	}
	arn := func(kind, id string) string {
		return url.PathEscape("arn:aws:vpc-lattice:us-east-1:000000000000:" + kind + "/" + id)
	}
	for _, path := range []string{"/servicenetworkserviceassociations/" + association, "/servicenetworkserviceassociations/" + arn("servicenetworkserviceassociation", association),
		"/servicenetworkvpcassociations/" + vpc, "/servicenetworkvpcassociations/" + arn("servicenetworkvpcassociation", vpc), "/authpolicy/" + f.service, "/authpolicy/" + arn("service", f.service),
		"/tags/" + arn("servicenetworkserviceassociation", association)} {
		expect(t, tokyo("GET", path, nil), 404, "ResourceNotFoundException")
	}
	expect(t, tokyo("DELETE", "/servicenetworkserviceassociations/"+arn("servicenetworkserviceassociation", association), nil), 404, "ResourceNotFoundException")
	expect(t, tokyo("PATCH", "/servicenetworkvpcassociations/"+arn("servicenetworkvpcassociation", vpc), map[string]any{"securityGroupIds": []any{"sg-01234567"}}), 404, "ResourceNotFoundException")
	expect(t, tokyo("PUT", "/authpolicy/"+arn("service", f.service), map[string]any{"policy": latticeAllowed}), 404, "ResourceNotFoundException")
	expect(t, tokyo("DELETE", "/authpolicy/"+arn("service", f.service), nil), 404, "ResourceNotFoundException")
	expect(t, tokyo("POST", "/tags/"+arn("servicenetworkvpcassociation", vpc), map[string]any{"tags": map[string]any{"k": "v"}}), 404, "ResourceNotFoundException")
	expect(t, tokyo("DELETE", "/tags/"+arn("servicenetworkvpcassociation", vpc)+"?tagKeys=k", nil), 404, "ResourceNotFoundException")
	for _, path := range []string{"/servicenetworkserviceassociations?serviceIdentifier=" + f.service, "/servicenetworkvpcassociations?vpcIdentifier=" + latticeVpcA} {
		if items := tokyo("GET", path, nil).body["items"].([]any); len(items) != 0 {
			t.Fatalf("%s listed another Region: %v", path, items)
		}
	}
	// The same VPC ID and the same names are independent in another Region.
	network := tokyo("POST", "/servicenetworks", map[string]any{"name": "web-net"})
	expect(t, network, 201, "")
	expect(t, tokyo("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": network.body["id"], "vpcIdentifier": latticeVpcA}), 200, "")
	expect(t, h.latticeTraffic("ap-northeast-1", "", "GET", latticeVpcA, f.domain, "80", "/"), 404, "")
	expect(t, h.latticeTraffic("us-east-1", "", "GET", latticeVpcA, f.domain, "80", "/"), 404, "")
	if h.latticeOK("GET", "/authpolicy/"+f.service, nil)["policy"] != latticeAllowed || h.latticeRows(latticeServiceAssociation) != 1 || h.latticeRows(latticeVpcAssociation) != 2 {
		t.Fatal("a request of another Region changed this Region")
	}
}

// latticeEngine opens another engine on a database, as a restart does.
func latticeEngine(t *testing.T, db *sql.DB, authorize Authorizer) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 7, 9, 0, 0, 456_000_000, time.UTC)}
	if authorize == nil {
		authorize = h.policy.authorize
	}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: authorize, Now: func() time.Time { return h.now }}, []*Service{vpcLattice})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func TestLatticeStateSurvivesARestart(t *testing.T) {
	first := newHarness(t, vpcLattice)
	f := first.latticeBase("web")
	association, vpc := first.latticeConnect(f, latticeVpcA)
	expect(t, first.lattice("PATCH", "/services/"+f.service, map[string]any{"authType": "AWS_IAM"}), 200, "")
	expect(t, first.lattice("PUT", "/authpolicy/"+f.service, map[string]any{"policy": latticeAllowed}), 200, "")
	h := latticeEngine(t, first.db, nil)
	if got := h.latticeOK("GET", "/servicenetworkserviceassociations/"+association, nil); got["serviceId"] != f.service || got["createdAt"] != "2026-11-06T12:00:00.000Z" {
		t.Fatalf("association after restart: %v", got)
	}
	if got := h.latticeOK("GET", "/servicenetworkvpcassociations/"+vpc, nil); got["vpcId"] != latticeVpcA {
		t.Fatalf("VPC association after restart: %v", got)
	}
	if got := h.latticeOK("GET", "/authpolicy/"+f.service, nil); got["policy"] != latticeAllowed || got["state"] != "Active" {
		t.Fatalf("policy after restart: %v", got)
	}
	if r := h.latticeTraffic("us-east-1", "", "GET", latticeVpcA, f.domain, "80", "/"); r.status != 404 || r.header.Get("X-Simulator-Lattice-Listener") != f.listener {
		t.Fatalf("traffic after restart: %d %v", r.status, r.header)
	}
	expect(t, h.lattice("DELETE", "/servicenetworks/"+f.network, nil), 409, "ConflictException")
}

// Rows written exactly as the release before associations wrote them: no
// DNS entry, names the old pattern check let through, and zero counts.
func TestLatticeRowsOfThePreviousReleaseStillWork(t *testing.T) {
	h := newHarness(t, vpcLattice)
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('vpc-lattice','us-east-1','serviceNetwork','','sn-old00000000000001','-old--net','arn:aws:vpc-lattice:us-east-1:000000000000:servicenetwork/sn-old00000000000001',
		'{"arn":"arn:aws:vpc-lattice:us-east-1:000000000000:servicenetwork/sn-old00000000000001","authType":"NONE","createdAt":"2026-11-01T00:00:00Z","id":"sn-old00000000000001","lastUpdatedAt":"2026-11-01T00:00:00Z","name":"-old--net","numberOfAssociatedResourceConfigurations":0,"numberOfAssociatedServices":0,"numberOfAssociatedVPCs":0}','{"aws:old":"v"}',900,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('vpc-lattice','us-east-1','service','','svc-old00000000000001','svc-old','arn:aws:vpc-lattice:us-east-1:000000000000:service/svc-old00000000000001',
		'{"arn":"arn:aws:vpc-lattice:us-east-1:000000000000:service/svc-old00000000000001","authType":"NONE","createdAt":"2026-11-01T00:00:00Z","id":"svc-old00000000000001","lastUpdatedAt":"2026-11-01T00:00:00Z","name":"svc-old","status":"ACTIVE"}','{}',901,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('vpc-lattice','us-east-1','listener','svc-old00000000000001','listener-old00000000000001','http','arn:aws:vpc-lattice:us-east-1:000000000000:service/svc-old00000000000001/listener/listener-old00000000000001',
		'{"arn":"arn:aws:vpc-lattice:us-east-1:000000000000:service/svc-old00000000000001/listener/listener-old00000000000001","createdAt":"2026-11-01T00:00:00Z","defaultAction":{"fixedResponse":{"statusCode":500}},"id":"listener-old00000000000001","lastUpdatedAt":"2026-11-01T00:00:00Z","name":"http","port":8080,"protocol":"HTTP","serviceArn":"arn:aws:vpc-lattice:us-east-1:000000000000:service/svc-old00000000000001","serviceId":"svc-old00000000000001"}','{}',902,1)`)
	h = latticeEngine(t, h.db, nil)
	domain := "svc-old-old00000000000001.vpc-lattice-svcs.us-east-1.simulator.invalid"
	service := h.latticeOK("GET", "/services/svc-old00000000000001", nil)
	if service["name"] != "svc-old" || service["dnsEntry"].(map[string]any)["domainName"] != domain {
		t.Fatalf("old service: %v", service)
	}
	if items := h.latticeOK("GET", "/services", nil)["items"].([]any); len(items) != 1 || items[0].(map[string]any)["dnsEntry"].(map[string]any)["domainName"] != domain {
		t.Fatalf("old service in list: %v", items)
	}
	f := latticeFixture{network: "sn-old00000000000001", service: "svc-old00000000000001"}
	h.latticeConnect(f, latticeVpcA)
	if network := h.latticeOK("GET", "/servicenetworks/"+f.network, nil); network["name"] != "-old--net" || latticeCounts(network) != "1 1" {
		t.Fatalf("old network: %v", network)
	}
	if r := h.latticeTraffic("us-east-1", "", "GET", latticeVpcA, domain, "8080", "/x"); r.status != 500 || r.header.Get("X-Simulator-Lattice-Listener") != "listener-old00000000000001" {
		t.Fatalf("traffic to an old service: %d %v", r.status, r.header)
	}
	// A tag key the old check accepted can still be removed.
	arn := url.PathEscape("arn:aws:vpc-lattice:us-east-1:000000000000:servicenetwork/sn-old00000000000001")
	expect(t, h.lattice("DELETE", "/tags/"+arn+"?tagKeys="+url.QueryEscape("aws:old"), nil), 200, "")
	if tags := h.latticeOK("GET", "/tags/"+arn, nil)["tags"].(map[string]any); len(tags) != 0 {
		t.Fatalf("old tag stayed: %v", tags)
	}
	// The old lookup by name is gone: an identifier is an ID or an ARN.
	expect(t, h.lattice("GET", "/services/svc-old", nil), 400, "ValidationException")
}

func TestLatticeAuthPolicyLifecycleOverHTTP(t *testing.T) {
	h := newHarness(t, vpcLattice)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	f := h.latticeBase("web")
	missing := map[string]string{"resourceId": f.service, "resourceType": "authpolicy"}
	latticeMembers(t, h.lattice("GET", "/authpolicy/"+f.service, nil), 404, "ResourceNotFoundException", missing)
	put := h.latticeOK("PUT", "/authpolicy/"+f.service, map[string]any{"policy": latticeAllowed})
	if len(put) != 2 || put["policy"] != latticeAllowed || put["state"] != "Inactive" {
		t.Fatalf("put output: %v", put)
	}
	h.now = h.now.Add(90 * time.Minute)
	expect(t, h.lattice("PATCH", "/services/"+f.service, map[string]any{"authType": "AWS_IAM"}), 200, "")
	denyAll := `{"Statement":{"Effect":"Deny","Principal":{"AWS":"*"},"Action":["vpc-lattice-svcs:*"],"Resource":["*"]}}`
	if again := h.latticeOK("PUT", "/authpolicy/"+url.PathEscape(f.serviceARN), map[string]any{"policy": denyAll}); again["state"] != "Active" {
		t.Fatalf("second put: %v", again)
	}
	got := h.latticeOK("GET", "/authpolicy/"+url.PathEscape(f.serviceARN), nil)
	if len(got) != 4 || got["policy"] != denyAll || got["state"] != "Active" || got["createdAt"] != "2026-11-06T12:00:00.123Z" || got["lastUpdatedAt"] != "2026-11-06T13:30:00.123Z" {
		t.Fatalf("get output: %v", got)
	}
	// The policy is not a member of any resource response.
	for _, path := range []string{"/services/" + f.service, "/services"} {
		if r := h.lattice("GET", path, nil); strings.Contains(r.raw, "Statement") || strings.Contains(r.raw, latticeAuthPolicyKey) {
			t.Fatalf("%s leaks the policy: %s", path, r.raw)
		}
	}
	// A service network has its own policy.
	latticeMembers(t, h.lattice("GET", "/authpolicy/"+f.network, nil), 404, "ResourceNotFoundException", map[string]string{"resourceId": f.network})
	expect(t, h.lattice("PUT", "/authpolicy/"+f.network, map[string]any{"policy": latticeAllowed}), 200, "")
	if h.latticeOK("GET", "/authpolicy/"+f.network, nil)["state"] != "Inactive" || h.latticeOK("GET", "/authpolicy/"+f.service, nil)["policy"] != denyAll {
		t.Fatal("the policies of the network and the service are not separate")
	}
	for i := 0; i < 2; i++ {
		// Deleting is idempotent.
		if r := h.lattice("DELETE", "/authpolicy/"+f.service, nil); r.status != 204 {
			t.Fatalf("delete: %d %q", r.status, r.raw)
		}
	}
	latticeMembers(t, h.lattice("GET", "/authpolicy/"+f.service, nil), 404, "ResourceNotFoundException", missing)
	if h.latticeOK("GET", "/services/"+f.service, nil)["authType"] != "AWS_IAM" {
		t.Fatal("deleting the policy changed the service")
	}
	for _, identifier := range []string{"svc-00000000000000000", "sn-00000000000000000", "rcfg-00000000000000000", "arn:aws:vpc-lattice:us-east-1:000000000000:resourceconfiguration/rcfg-00000000000000000"} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			var input any
			if method == "PUT" {
				input = map[string]any{"policy": latticeAllowed}
			}
			kind := map[byte]string{'v': "service", 'n': "servicenetwork"}[identifier[1]]
			if kind == "" {
				kind = "resourceconfiguration"
			}
			latticeMembers(t, h.lattice(method, "/authpolicy/"+url.PathEscape(identifier), input), 404, "ResourceNotFoundException", map[string]string{"resourceId": identifier, "resourceType": kind})
		}
	}
	// Deleting the service network deletes its policy with it.
	expect(t, h.lattice("DELETE", "/servicenetworks/"+f.network, nil), 204, "")
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE document LIKE '%"+latticeAuthPolicyKey+"%'") != 0 {
		t.Fatal("a policy outlived its resources")
	}
}

func TestLatticeAuthPolicyAuthorizationAndValidation(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, map[string]any{"policy": latticeAllowed}), 200, "")
	for _, c := range []struct{ action, method string }{{"PutAuthPolicy", "PUT"}, {"GetAuthPolicy", "GET"}, {"DeleteAuthPolicy", "DELETE"}} {
		for _, target := range []string{f.serviceARN, "arn:aws:vpc-lattice:us-east-1:000000000000:service/svc-00000000000000000"} {
			h.policy.deny = map[string]bool{"vpc-lattice:" + c.action + " " + target: true}
			var input any
			if c.method == "PUT" {
				input = map[string]any{"policy": `{"Statement":{"Effect":"Deny","Principal":"*","Action":"*","Resource":"*"}}`}
			}
			expect(t, h.lattice(c.method, "/authpolicy/"+url.PathEscape(target), input), 403, "AccessDeniedException")
		}
	}
	h.policy.deny = map[string]bool{}
	statement := func(body string) string { return `{"Version":"2012-10-17","Statement":[` + body + `]}` }
	invalid := map[string]string{
		"newline":             "{\n" + latticeAllowed[1:],
		"carriage return":     latticeAllowed[:1] + "\r" + latticeAllowed[1:],
		"control character":   strings.Replace(latticeAllowed, "*", "\u0001", 1),
		"not JSON":            `Allow everything`,
		"array":               `[]`,
		"trailing value":      latticeAllowed + `]`,
		"second value":        latticeAllowed + latticeAllowed,
		"duplicate key":       `{"Statement":[],"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`,
		"unknown element":     `{"Statements":[]}`,
		"version":             `{"Version":"2020-01-01","Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`,
		"id type":             `{"Id":1,"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`,
		"no statement":        `{"Version":"2012-10-17"}`,
		"empty statement":     `{"Statement":[]}`,
		"statement type":      `{"Statement":["Allow"]}`,
		"sid type":            statement(`{"Sid":1,"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}`),
		"effect":              statement(`{"Effect":"Permit","Principal":"*","Action":"*","Resource":"*"}`),
		"no principal":        statement(`{"Effect":"Allow","Action":"*","Resource":"*"}`),
		"service principal":   statement(`{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"*","Resource":"*"}`),
		"mixed principal":     statement(`{"Effect":"Allow","Principal":{"AWS":"*","Service":"lambda.amazonaws.com"},"Action":"*","Resource":"*"}`),
		"principal type":      statement(`{"Effect":"Allow","Principal":{"AWS":[1]},"Action":"*","Resource":"*"}`),
		"empty principal":     statement(`{"Effect":"Allow","Principal":{"AWS":[]},"Action":"*","Resource":"*"}`),
		"no action":           statement(`{"Effect":"Allow","Principal":"*","Resource":"*"}`),
		"no resource":         statement(`{"Effect":"Allow","Principal":"*","Action":"*"}`),
		"empty resource":      statement(`{"Effect":"Allow","Principal":"*","Action":"*","Resource":""}`),
		"condition":           statement(`{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*","Condition":{"StringEquals":{"vpc-lattice-svcs:RequestMethod":"GET"}}}`),
		"not principal":       statement(`{"Effect":"Deny","NotPrincipal":{"AWS":"*"},"Action":"*","Resource":"*"}`),
		"not action":          statement(`{"Effect":"Allow","Principal":"*","NotAction":"*","Resource":"*"}`),
		"not resource":        statement(`{"Effect":"Allow","Principal":"*","Action":"*","NotResource":"*"}`),
		"unknown statement":   statement(`{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*","Extra":1}`),
		"over ten kilobytes":  statement(`{"Sid":"` + strings.Repeat("a", latticePolicyBytes) + `","Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}`),
		"over the model size": strings.Repeat("a", 36865),
	}
	for name, policy := range invalid {
		latticeMembers(t, h.lattice("PUT", "/authpolicy/"+f.service, map[string]any{"policy": policy}), 400, "ValidationException", nil)
		if h.latticeOK("GET", "/authpolicy/"+f.service, nil)["policy"] != latticeAllowed {
			t.Fatalf("%s replaced the stored policy", name)
		}
	}
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, map[string]any{}), 400, "ValidationException")
	// Exactly ten kilobytes is inside the quota.
	pad := latticePolicyBytes - len(statement(`{"Sid":"","Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}`))
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, map[string]any{"policy": statement(`{"Sid":"` + strings.Repeat("a", pad) + `","Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}`)}), 200, "")
}

func TestLatticeAuthPolicySurvivesAConcurrentServiceUpdate(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	var wait sync.WaitGroup
	failures := make(chan string, 64)
	for i := 0; i < 16; i++ {
		wait.Add(2)
		go func() {
			defer wait.Done()
			if r := h.lattice("PUT", "/authpolicy/"+f.service, map[string]any{"policy": latticeAllowed}); r.status != 200 {
				failures <- r.raw
			}
		}()
		go func(i int) {
			defer wait.Done()
			auth := []string{"NONE", "AWS_IAM"}[i%2]
			// A generic update that lost a race answers 409, never 500.
			if r := h.lattice("PATCH", "/services/"+f.service, map[string]any{"authType": auth}); r.status != 200 && r.status != 409 {
				failures <- r.raw
			}
		}(i)
	}
	wait.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal(failure)
	}
	if h.latticeOK("GET", "/authpolicy/"+f.service, nil)["policy"] != latticeAllowed {
		t.Fatal("an update of the service dropped its auth policy")
	}
}

func TestLatticeConcurrentAssociationsNeverFailInternally(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	services := []string{f.service}
	for i := 0; i < 11; i++ {
		services = append(services, h.latticeOK("POST", "/services", map[string]any{"name": fmt.Sprintf("svc%d", i)})["id"].(string))
	}
	var wait sync.WaitGroup
	statuses := make(chan int, 64)
	post := func(path string, input map[string]any) {
		defer wait.Done()
		statuses <- h.lattice("POST", path, input).status
	}
	for _, service := range services {
		wait.Add(3)
		go post("/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": service})
		go post("/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": service})
		go post("/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": latticeVpcA})
	}
	wait.Wait()
	close(statuses)
	count := map[int]int{}
	for status := range statuses {
		count[status]++
	}
	if count[200] != 13 || count[409] != 23 || len(count) != 2 {
		t.Fatalf("statuses %v", count)
	}
	network := h.latticeOK("GET", "/servicenetworks/"+f.network, nil)
	if latticeCounts(network) != "12 1" || h.latticeRows(latticeServiceAssociation) != 12 || h.latticeRows(latticeVpcAssociation) != 1 {
		t.Fatalf("counts after concurrent creates: %v", network)
	}
}

// The service network is deleted after the request was authorized and before
// its transaction starts: the request must not store an orphan.
func TestLatticeAssociationRechecksTheNetworkInsideItsTransaction(t *testing.T) {
	base := newHarness(t, vpcLattice)
	f := base.latticeBase("web")
	h := latticeEngine(t, base.db, func(_ context.Context, _, action, resource string) (string, error) {
		if strings.Contains(resource, "association/") && strings.HasPrefix(action, "vpc-lattice:Create") {
			if _, err := base.db.Exec("DELETE FROM aws_catalog_resources WHERE id=?", f.network); err != nil {
				return "", err
			}
		}
		return "allowed", nil
	})
	latticeMembers(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service, "clientToken": "t"}),
		404, "ResourceNotFoundException", map[string]string{"resourceId": f.network})
	if h.latticeRows(latticeServiceAssociation)+h.rows("SELECT count(*) FROM aws_catalog_idempotency") != 0 {
		t.Fatal("an association of a deleted service network was stored")
	}
}

func TestLatticeWritesStayAtomicUnderStorageFaults(t *testing.T) {
	for _, name := range []string{"CreateServiceNetworkServiceAssociation", "CreateServiceNetworkVpcAssociation", "DeleteServiceNetworkServiceAssociation", "UpdateServiceNetworkVpcAssociation", "PutAuthPolicy", "DeleteAuthPolicy"} {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, []*Service{vpcLattice})
			if err != nil {
				t.Fatal(err)
			}
			call := func(op string, input map[string]any) (map[string]any, error) {
				b := e.bindings[0]
				return (&request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "us-east-1", input: input}).execute()
			}
			must := func(op string, input map[string]any) string {
				out, err := call(op, input)
				if err != nil {
					t.Fatal(op, err)
				}
				id, _ := out["id"].(string)
				return id
			}
			network := must("CreateServiceNetwork", map[string]any{"name": "net"})
			service, other := must("CreateService", map[string]any{"name": "web"}), must("CreateService", map[string]any{"name": "api"})
			association := must("CreateServiceNetworkServiceAssociation", map[string]any{"serviceNetworkIdentifier": network, "serviceIdentifier": other})
			vpc := must("CreateServiceNetworkVpcAssociation", map[string]any{"serviceNetworkIdentifier": network, "vpcIdentifier": latticeVpcB})
			must("PutAuthPolicy", map[string]any{"resourceIdentifier": other, "policy": latticeAllowed})
			inputs := map[string]map[string]any{
				"CreateServiceNetworkServiceAssociation": {"serviceNetworkIdentifier": network, "serviceIdentifier": service, "clientToken": "t", "tags": map[string]any{"a": "b"}},
				"CreateServiceNetworkVpcAssociation":     {"serviceNetworkIdentifier": network, "vpcIdentifier": latticeVpcA, "clientToken": "t"},
				"DeleteServiceNetworkServiceAssociation": {"serviceNetworkServiceAssociationIdentifier": association},
				"UpdateServiceNetworkVpcAssociation":     {"serviceNetworkVpcAssociationIdentifier": vpc, "securityGroupIds": []any{"sg-01234567"}},
				"PutAuthPolicy":                          {"resourceIdentifier": service, "policy": latticeAllowed},
				"DeleteAuthPolicy":                       {"resourceIdentifier": other},
			}
			return func(context.Context) error {
				_, err := call(name, inputs[name])
				return err
			}
		}
		t.Run(name, func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	}
}

func TestLatticeListenerPortIsUniqueWithinAService(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	path := "/services/" + f.service + "/listeners"
	fixed := map[string]any{"fixedResponse": map[string]any{"statusCode": 404}}
	duplicate := map[string]any{"name": "duplicate", "protocol": "HTTP", "defaultAction": fixed}
	latticeMembers(t, h.lattice("POST", path, duplicate), 409, "ConflictException", map[string]string{"resourceId": f.listener, "resourceType": "listener"})
	duplicate["protocol"], duplicate["port"] = "HTTPS", 80
	expect(t, h.lattice("POST", path, duplicate), 409, "ConflictException")
	if h.latticeRows("listener") != 1 {
		t.Fatal("a port conflict left a second listener")
	}
	h.latticeBase("other")
	expect(t, h.lattice("DELETE", path+"/"+f.listener, nil), 204, "")
	h.latticeOK("POST", path, duplicate)
}

func TestLatticeGenericFailuresCarryTheRequiredMembers(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	listener := "arn:aws:vpc-lattice:us-east-1:000000000000:service/" + f.service + "/listener/listener-00000000000000000"
	latticeMembers(t, h.lattice("GET", "/servicenetworks/sn-00000000000000000", nil), 404, "ResourceNotFoundException", map[string]string{"resourceId": "sn-00000000000000000", "resourceType": "servicenetwork"})
	latticeMembers(t, h.lattice("DELETE", "/services/"+f.service+"/listeners/listener-00000000000000000", nil), 404, "ResourceNotFoundException", map[string]string{"resourceId": "listener-00000000000000000", "resourceType": "listener"})
	latticeMembers(t, h.lattice("GET", "/targetgroups/tg-00000000000000000", nil), 404, "ResourceNotFoundException", map[string]string{"resourceId": "tg-00000000000000000", "resourceType": "targetgroup"})
	latticeMembers(t, h.lattice("GET", "/tags/"+url.PathEscape(listener), nil), 404, "ResourceNotFoundException", map[string]string{"resourceId": listener, "resourceType": "listener"})
	// The ARN of a service that does not exist: the last character of the
	// real ID replaced by a different one, whatever the random ID ends with.
	missing := f.serviceARN[:len(f.serviceARN)-1] + "0"
	if missing == f.serviceARN {
		missing = f.serviceARN[:len(f.serviceARN)-1] + "1"
	}
	latticeMembers(t, h.lattice("POST", "/tags/"+url.PathEscape(missing), map[string]any{"tags": map[string]any{"k": "v"}}), 404, "ResourceNotFoundException", map[string]string{"resourceType": "service"})
	latticeMembers(t, h.lattice("POST", "/services", map[string]any{"name": "web"}), 409, "ConflictException", map[string]string{"resourceId": "web", "resourceType": "service"})
	latticeMembers(t, h.lattice("POST", "/services", map[string]any{"name": "ab"}), 400, "ValidationException", map[string]string{"reason": "fieldValidationFailed"})
	latticeMembers(t, h.lattice("POST", "/services/"+f.service+"/listeners", map[string]any{"name": "tls", "protocol": "TLS_PASSTHROUGH", "defaultAction": map[string]any{"fixedResponse": map[string]any{"statusCode": 404}}}),
		400, "ValidationException", map[string]string{"reason": "other"})
	h.latticeOK("POST", "/services/"+f.service+"/listeners", map[string]any{"name": "second", "protocol": "HTTP", "port": 81, "defaultAction": map[string]any{"fixedResponse": map[string]any{"statusCode": 404}}})
	latticeMembers(t, h.lattice("POST", "/services/"+f.service+"/listeners", map[string]any{"name": "third", "protocol": "HTTP", "port": 82, "defaultAction": map[string]any{"fixedResponse": map[string]any{"statusCode": 404}}}),
		402, "ServiceQuotaExceededException", map[string]string{"resourceId": "third", "resourceType": "listener", "serviceCode": "vpc-lattice"})
	// Unbound operations of the pinned model stay 501.
	for method, path := range map[string]string{"GET": "/services/" + f.service + "/listeners/" + f.listener + "/rules", "POST": "/servicenetworkresourceassociations", "PUT": "/resourcepolicy/" + url.PathEscape(f.serviceARN)} {
		expect(t, h.lattice(method, path, map[string]any{}), 501, "UnknownOperationException")
	}
	expect(t, h.lattice("POST", "/targetgroups/tg-00000000000000000/registertargets", map[string]any{"targets": []any{}}), 501, "UnknownOperationException")
}

func TestLatticeNameAndTagRulesOfTheModelAreApplied(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	fixed := map[string]any{"fixedResponse": map[string]any{"statusCode": 404}}
	for _, name := range []string{"-web", "web-", "we--b", "Web", "we_b", "we b", "wéb"} {
		expect(t, h.lattice("POST", "/servicenetworks", map[string]any{"name": name}), 400, "ValidationException")
		expect(t, h.lattice("POST", "/services", map[string]any{"name": name}), 400, "ValidationException")
		expect(t, h.lattice("POST", "/targetgroups", map[string]any{"name": name, "type": "LAMBDA"}), 400, "ValidationException")
		expect(t, h.lattice("POST", "/services/"+f.service+"/listeners", map[string]any{"name": name, "protocol": "HTTP", "port": 81, "defaultAction": fixed}), 400, "ValidationException")
	}
	expect(t, h.lattice("POST", "/services", map[string]any{"name": "svc-web"}), 400, "ValidationException")
	expect(t, h.lattice("POST", "/targetgroups", map[string]any{"name": "tg-web", "type": "LAMBDA"}), 400, "ValidationException")
	expect(t, h.lattice("POST", "/services/"+f.service+"/listeners", map[string]any{"name": "listener-web", "protocol": "HTTP", "port": 81, "defaultAction": fixed}), 400, "ValidationException")
	// Only the prefix of the resource's own identifiers is reserved.
	expect(t, h.lattice("POST", "/servicenetworks", map[string]any{"name": "svc-web"}), 201, "")
	expect(t, h.lattice("POST", "/services", map[string]any{"name": "tg-web-1"}), 201, "")
	expect(t, h.lattice("POST", "/services", map[string]any{"name": "web2", "customDomainName": "a\u0007b.example"}), 400, "ValidationException")
	for _, tags := range []map[string]any{{"aws:team": "a"}, {"te#am": "a"}, {"team": "a|b"}, {"te\u0000am": "a"}} {
		expect(t, h.lattice("POST", "/services", map[string]any{"name": "tagged", "tags": tags}), 400, "ValidationException")
		expect(t, h.lattice("POST", "/tags/"+url.PathEscape(f.serviceARN), map[string]any{"tags": tags}), 400, "ValidationException")
	}
	if h.latticeRows("service") != 2 || h.latticeRows("serviceNetwork") != 2 || h.latticeRows("targetGroup") != 0 || h.latticeRows("listener") != 1 {
		t.Fatal("a refused name or tag was stored")
	}
	good := map[string]any{"Team Name_1.2:3/4=5+6-7@8": "値 a", "AWS:upper": ""}
	expect(t, h.lattice("POST", "/tags/"+url.PathEscape(f.serviceARN), map[string]any{"tags": good}), 200, "")
	// TagResource on a create is checked only when the request carries tags.
	h.policy.deny = map[string]bool{"vpc-lattice:TagResource": true}
	expect(t, h.lattice("POST", "/services", map[string]any{"name": "untagged"}), 201, "")
	expect(t, h.lattice("POST", "/services", map[string]any{"name": "denied", "tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
	expect(t, h.lattice("POST", "/servicenetworks", map[string]any{"name": "denied", "tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
	if h.latticeRows("service") != 3 || h.latticeRows("serviceNetwork") != 2 {
		t.Fatal("a create whose tags were denied stored a resource")
	}
}

func TestLatticeTrafficResolvesAuthorizesAndRoutes(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	get := func(vpc, domain, port, path string) reply {
		return h.latticeTraffic("us-east-1", "", "GET", vpc, domain, port, path)
	}
	refused := func(r reply, status int, reason string) {
		t.Helper()
		if r.status != status || !strings.Contains(r.header.Get("X-Simulator-Lattice-Reason"), reason) || r.header.Get("X-Simulator-Lattice-Listener") != "" {
			t.Fatalf("want %d %q, got %d %v", status, reason, r.status, r.header)
		}
	}
	// Resolution: each link of the chain is required.
	refused(get(latticeVpcA, f.domain, "80", "/"), 404, "VPC has no service network association")
	expect(t, h.lattice("POST", "/servicenetworkvpcassociations", map[string]any{"serviceNetworkIdentifier": f.network, "vpcIdentifier": latticeVpcA}), 200, "")
	refused(get(latticeVpcA, f.domain, "80", "/"), 404, "not associated with the service network")
	association := h.latticeOK("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": f.network, "serviceIdentifier": f.service})["id"].(string)
	routed := get(latticeVpcA, f.domain, "80", "/any/path?x=1")
	if routed.status != 404 || routed.raw != "" || routed.header.Get("X-Simulator-Lattice-Listener") != f.listener || routed.header.Get("X-Simulator-Lattice-Service") != f.service ||
		routed.header.Get("X-Simulator-Lattice-Service-Network") != f.network || routed.header.Get("X-Simulator-Lattice-Reason") != "" || routed.header.Get("X-Simulator-IAM-Decision") != "" {
		t.Fatalf("routed response: %d %q %v", routed.status, routed.raw, routed.header)
	}
	if r := get(latticeVpcA, strings.ToUpper(f.domain), "80", ""); r.status != 404 || r.header.Get("X-Simulator-Lattice-Listener") != f.listener {
		t.Fatalf("a DNS name is not case-sensitive: %v", r.header)
	}
	refused(get(latticeVpcB, f.domain, "80", "/"), 404, "VPC has no service network association")
	refused(get(latticeVpcA, f.domain, "8080", "/"), 404, "no listener on this port")
	wrongName := "api" + strings.TrimPrefix(f.domain, "web")
	for _, domain := range []string{wrongName, "web-00000000000000000.vpc-lattice-svcs.us-east-1.simulator.invalid", strings.Replace(f.domain, "us-east-1", "ap-northeast-1", 1), f.domain + ".", "x", strings.TrimPrefix(f.domain, "web"),
		"web" + strings.TrimPrefix(f.domain, "web-")} {
		refused(get(latticeVpcA, domain, "80", "/"), 404, "No service of this Region has this domain name")
	}
	for _, port := range []string{"0", "65536", "080", "http", "-1"} {
		refused(get(latticeVpcA, f.domain, port, "/"), 404, "not a port number")
	}
	short := httptest.NewRequest("GET", "/_vpc-lattice/us-east-1/"+latticeVpcA+"/"+f.domain, nil)
	short.Header.Set("X-Simulator-Service", "vpc-lattice")
	refused(h.do(short), 404, "Use /_vpc-lattice/")
	refused(h.latticeTraffic("us-east-1", "", "TRACE", latticeVpcA, f.domain, "80", "/"), 405, "method")
	mismatch := httptest.NewRequest("GET", "/_vpc-lattice/ap-northeast-1/"+latticeVpcA+"/"+f.domain+"/80/", nil)
	mismatch.Header.Set("X-Simulator-Service", "vpc-lattice")
	mismatch.Header.Set("X-Simulator-Region", "us-east-1")
	refused(h.do(mismatch), 404, "Region")
	refused(h.latticeTraffic("eu-west-9", "", "GET", latticeVpcA, f.domain, "80", "/"), 404, "Region")
	// A request signed for the control plane's service name is served too.
	signed := httptest.NewRequest("HEAD", "/_vpc-lattice/us-east-1/"+latticeVpcA+"/"+f.domain+"/80/", nil)
	sign(signed, "vpc-lattice", "us-east-1")
	if r := h.do(signed); r.status != 404 || r.header.Get("X-Simulator-Lattice-Listener") != f.listener {
		t.Fatalf("signed request: %d %v", r.status, r.header)
	}
	// Routing: the listener of the port decides, with its current default action.
	second := h.latticeOK("POST", "/services/"+f.service+"/listeners", map[string]any{"name": "errors", "protocol": "HTTP", "port": 8080, "defaultAction": map[string]any{"fixedResponse": map[string]any{"statusCode": 500}}})["id"].(string)
	if r := h.latticeTraffic("us-east-1", "", "POST", latticeVpcA, f.domain, "8080", "/"); r.status != 500 || r.header.Get("X-Simulator-Lattice-Listener") != second {
		t.Fatalf("second listener: %d %v", r.status, r.header)
	}
	expect(t, h.lattice("PATCH", "/services/"+f.service+"/listeners/"+f.listener, map[string]any{"defaultAction": map[string]any{"fixedResponse": map[string]any{"statusCode": 500}}}), 200, "")
	if r := get(latticeVpcA, f.domain, "80", "/"); r.status != 500 || r.header.Get("X-Simulator-Lattice-Listener") != f.listener {
		t.Fatalf("updated listener: %d %v", r.status, r.header)
	}
	expect(t, h.lattice("DELETE", "/services/"+f.service+"/listeners/"+second, nil), 204, "")
	refused(get(latticeVpcA, f.domain, "8080", "/"), 404, "no listener on this port")
	h.latticeOK("POST", "/services/"+f.service+"/listeners", map[string]any{"name": "tls", "protocol": "HTTPS", "defaultAction": map[string]any{"fixedResponse": map[string]any{"statusCode": 404}}})
	refused(get(latticeVpcA, f.domain, "443", "/"), 501, "only HTTP listeners")
	// Deleting the association ends resolution.
	expect(t, h.lattice("DELETE", "/servicenetworkserviceassociations/"+association, nil), 200, "")
	refused(get(latticeVpcA, f.domain, "80", "/"), 404, "not associated with the service network")
}

func TestLatticeTrafficAppliesIdentityNetworkAndServicePolicies(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	h.latticeConnect(f, latticeVpcA)
	policy := func(body string) map[string]any {
		return map[string]any{"policy": `{"Version":"2012-10-17","Statement":[` + body + `]}`}
	}
	check := func(principal, path string, status int, reason string) {
		t.Helper()
		r := h.latticeTraffic("us-east-1", principal, "GET", latticeVpcA, f.domain, "80", path)
		if r.status != status || r.header.Get("X-Simulator-Lattice-Auth-Denied-Reason") != reason || (status == 404) != (r.header.Get("X-Simulator-Lattice-Listener") == f.listener) {
			t.Fatalf("%s %s: want %d %q, got %d %v", principal, path, status, reason, r.status, r.header)
		}
	}
	setAuth := func(resource, auth string) {
		t.Helper()
		expect(t, h.lattice("PATCH", resource, map[string]any{"authType": auth}), 200, "")
	}
	service, network := "/services/"+f.service, "/servicenetworks/"+f.network
	// A stored policy is inactive while the auth type is NONE.
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, policy(`{"Effect":"Deny","Principal":"*","Action":"*","Resource":"*"}`)), 200, "")
	h.policy.deny = map[string]bool{"vpc-lattice-svcs:Invoke": true}
	check("", "/", 404, "")
	h.policy.deny = map[string]bool{}
	expect(t, h.lattice("DELETE", "/authpolicy/"+f.service, nil), 204, "")
	// AWS_IAM without a policy denies every request.
	setAuth(service, "AWS_IAM")
	check("", "/", 403, "Service")
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, policy(`{"Effect":"Allow","Principal":"*","Action":"vpc-lattice-svcs:Invoke","Resource":"*"}`)), 200, "")
	h.policy.calls = nil
	check("", "/rates", 404, "")
	if fmt.Sprint(h.policy.calls) != "[simulator-admin vpc-lattice-svcs:Invoke "+f.serviceARN+"/rates]" {
		t.Fatalf("identity check: %v", h.policy.calls)
	}
	// The caller's identity policy must allow the request as well.
	h.policy.deny = map[string]bool{"vpc-lattice-svcs:Invoke " + f.serviceARN + "/rates": true}
	check("", "/rates", 403, "Identity")
	check("", "/other", 404, "")
	h.policy.deny = map[string]bool{}
	// Resource patterns select request paths.
	for _, resource := range []string{f.serviceARN + "/rates", "*/rates", f.serviceARN + "/rat?s", "arn:aws:vpc-lattice:*:*:service/*/rates"} {
		expect(t, h.lattice("PUT", "/authpolicy/"+f.service, policy(`{"Effect":"Allow","Principal":"*","Action":"vpc-lattice-svcs:Invoke","Resource":"`+resource+`"}`)), 200, "")
		check("", "/rates", 404, "")
		check("", "/rates/1", 403, "Service")
		check("", "/Rates", 403, "Service")
		check("", "/", 403, "Service")
	}
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, policy(`{"Effect":"Allow","Principal":"*","Action":"vpc-lattice-svcs:Invoke","Resource":"arn:aws:vpc-lattice:us-east-1:000000000000:service/svc-00000000000000000/*"}`)), 200, "")
	check("", "/rates", 403, "Service")
	// Actions: only a pattern that covers vpc-lattice-svcs:Invoke applies.
	for action, status := range map[string]int{"vpc-lattice-svcs:Invoke": 404, "VPC-LATTICE-SVCS:invoke": 404, "vpc-lattice-svcs:*": 404, "*": 404, "vpc-lattice-svcs:Connect": 403, "vpc-lattice:Invoke": 403, "vpc-lattice-svcs:Invok": 403} {
		expect(t, h.lattice("PUT", "/authpolicy/"+f.service, policy(`{"Effect":"Allow","Principal":"*","Action":["s3:GetObject","`+action+`"],"Resource":"*"}`)), 200, "")
		reason := ""
		if status == 403 {
			reason = "Service"
		}
		check("", "/", status, reason)
	}
	// Principals: the simulator identity as account, role, user or role session.
	for principal, status := range map[string]int{`"*"`: 404, `{"AWS":"*"}`: 404, `{"AWS":"000000000000"}`: 404, `{"AWS":"arn:aws:iam::000000000000:root"}`: 404, `{"AWS":["arn:aws:iam::000000000000:role/other","arn:aws:iam::000000000000:role/client"]}`: 404,
		`{"AWS":"arn:aws:iam::000000000000:user/client"}`: 404, `{"AWS":"arn:aws:sts::000000000000:assumed-role/client/session"}`: 404, `{"AWS":"arn:aws:iam::000000000000:role/other"}`: 403, `{"AWS":"111111111111"}`: 403,
		`{"AWS":"arn:aws:iam::111111111111:role/client"}`: 403, `{"AWS":"arn:aws:sts::000000000000:assumed-role/client2/session"}`: 403, `{"AWS":"client"}`: 403} {
		expect(t, h.lattice("PUT", "/authpolicy/"+f.service, policy(`{"Effect":"Allow","Principal":`+principal+`,"Action":"vpc-lattice-svcs:Invoke","Resource":"*"}`)), 200, "")
		reason := ""
		if status == 403 {
			reason = "Service"
		}
		check("client", "/", status, reason)
	}
	// An explicit deny overrides an allow, for the statements that match.
	expect(t, h.lattice("PUT", "/authpolicy/"+f.service, policy(`{"Effect":"Allow","Principal":"*","Action":"vpc-lattice-svcs:Invoke","Resource":"*"},{"Effect":"Deny","Principal":{"AWS":"arn:aws:iam::000000000000:role/blocked"},"Action":"vpc-lattice-svcs:Invoke","Resource":"*/admin/*"}`)), 200, "")
	check("blocked", "/admin/users", 403, "Service")
	check("blocked", "/public", 404, "")
	check("client", "/admin/users", 404, "")
	// The service network's policy is evaluated first and independently.
	setAuth(network, "AWS_IAM")
	check("client", "/public", 403, "Network")
	expect(t, h.lattice("PUT", "/authpolicy/"+f.network, policy(`{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:role/client"},"Action":"vpc-lattice-svcs:Invoke","Resource":"*"}`)), 200, "")
	check("client", "/public", 404, "")
	check("other", "/public", 403, "Network")
	check("blocked", "/admin/users", 403, "Network")
	setAuth(service, "NONE")
	check("client", "/admin/users", 404, "")
	check("other", "/public", 403, "Network")
	h.policy.deny = map[string]bool{"vpc-lattice-svcs:Invoke": true}
	check("client", "/public", 403, "Identity")
	h.policy.deny = map[string]bool{}
	setAuth(network, "NONE")
	check("other", "/public", 404, "")
	// A stored policy the evaluator cannot read is a failure, not an allow.
	setAuth(service, "AWS_IAM")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.simulatorAuthPolicy.policy','{"Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*","Condition":{}}]}') WHERE id='`+f.service+`'`)
	if r := h.latticeTraffic("us-east-1", "", "GET", latticeVpcA, f.domain, "80", "/"); r.status != 500 || r.header.Get("X-Simulator-Lattice-Listener") != "" {
		t.Fatalf("damaged policy: %d %v", r.status, r.header)
	}
}

func TestLatticeTrafficIsNotServedForOtherServices(t *testing.T) {
	h := newHarness(t, vpcLattice)
	// The path alone does not select the data plane: the request must be
	// addressed to VPC Lattice and must not be a JSON protocol call.
	req := httptest.NewRequest("GET", "/_vpc-lattice/us-east-1/"+latticeVpcA+"/x/80/", nil)
	sign(req, "vpc-lattice", "us-east-1")
	req.Header.Set("X-Amz-Target", "Other.Operation")
	recorder := httptest.NewRecorder()
	if h.engine.serveLatticeTraffic(recorder, req) {
		t.Fatal("a JSON protocol request was served as traffic")
	}
	other := httptest.NewRequest("GET", "/_vpc-lattice/us-east-1/"+latticeVpcA+"/x/80/", nil)
	other.Header.Set("X-Simulator-Service", "s3")
	if h.engine.serveLatticeTraffic(recorder, other) || newHarness(t, appMesh).engine.serveLatticeTraffic(recorder, req) {
		t.Fatal("traffic was served for another service")
	}
	control := httptest.NewRequest("GET", "/services", nil)
	sign(control, "vpc-lattice", "us-east-1")
	if h.engine.serveLatticeTraffic(recorder, control) || recorder.Code != http.StatusOK || recorder.Body.Len() != 0 {
		t.Fatal("a control-plane request was served as traffic")
	}
}

func TestLatticeGlobMatchesStarAndQuestionMark(t *testing.T) {
	for _, c := range []struct {
		pattern, value string
		want           bool
	}{
		{"*", "", true}, {"*", "a/b", true}, {"", "", true}, {"", "a", false}, {"a", "", false}, {"a*", "a", true}, {"a*b", "ab", true}, {"a*b", "aXXb", true}, {"a*b", "aXXbc", false},
		{"a*b*c", "abXbc", true}, {"a*b*c", "abXb", false}, {"?", "a", true}, {"?", "", false}, {"a?c", "abc", true}, {"a?c", "ac", false}, {"*a", "ba", true}, {"*a", "ab", false},
		{"**", "x", true}, {"a**", "a", true}, {"*?", "", false}, {"*?", "é", true}, {"x*y", "x*y", true},
	} {
		if got := latticeGlob(c.pattern, c.value); got != c.want {
			t.Fatalf("latticeGlob(%q, %q) = %v", c.pattern, c.value, got)
		}
	}
}

func TestLatticeTrafficReportsUnreadableStateAsAFailure(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	h.latticeConnect(f, latticeVpcA)
	failed := func(reason string) {
		t.Helper()
		r := h.latticeTraffic("us-east-1", "", "GET", latticeVpcA, f.domain, "80", "/")
		if r.status != 500 || !strings.Contains(r.header.Get("X-Simulator-Lattice-Reason"), reason) || r.header.Get("X-Simulator-Lattice-Listener") != "" {
			t.Fatalf("want 500 %q, got %d %v", reason, r.status, r.header)
		}
	}
	expect(t, h.lattice("PATCH", "/services/"+f.service, map[string]any{"authType": "AWS_IAM"}), 200, "")
	h.policy.err = fmt.Errorf("identity store unavailable")
	failed("authorization could not be evaluated")
	h.policy.err = nil
	// An association whose service network row is gone is damaged state.
	inject(t, h.db, "DELETE FROM aws_catalog_resources WHERE id='"+f.network+"'")
	failed("state could not be read")
	if err := h.db.Close(); err != nil {
		t.Fatal(err)
	}
	failed("state could not be read")
}

// The catalog metadata budget refuses a native write with the exception the
// operation models and its required members, and stores nothing.
func TestLatticeBudgetRefusalCarriesTheRequiredMembers(t *testing.T) {
	h := newHarness(t, vpcLattice)
	f := h.latticeBase("web")
	other := h.latticeOK("POST", "/servicenetworks", map[string]any{"name": "other"})["id"].(string)
	inject(t, h.db, fmt.Sprintf("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('other','us-east-1','filler','','f','f','arn:filler',json_object('pad', printf('%%.*c', %d, 'x')),'{}',5000,1)", maxStoredBytes))
	latticeMembers(t, h.lattice("POST", "/servicenetworkserviceassociations", map[string]any{"serviceNetworkIdentifier": other, "serviceIdentifier": f.service, "clientToken": "t"}), 402, "ServiceQuotaExceededException",
		map[string]string{"resourceId": other, "resourceType": "servicenetworkserviceassociation", "serviceCode": "vpc-lattice"})
	// PutAuthPolicy models no quota exception: the refusal is its ValidationException.
	latticeMembers(t, h.lattice("PUT", "/authpolicy/"+f.service, map[string]any{"policy": latticeAllowed}), 400, "ValidationException", map[string]string{"reason": "other"})
	latticeMembers(t, h.lattice("GET", "/authpolicy/"+f.service, nil), 404, "ResourceNotFoundException", map[string]string{"resourceType": "authpolicy"})
	if h.latticeRows(latticeServiceAssociation)+h.rows("SELECT count(*) FROM aws_catalog_idempotency") != 0 {
		t.Fatal("a write refused by the budget was stored")
	}
}
