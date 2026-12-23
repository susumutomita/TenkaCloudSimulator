package catalog

import (
	"context"
	"database/sql"
	"net/url"
	"testing"
	"time"
)

// A shift is active until its expiry on the engine clock or its cancellation,
// one per load balancer, and goes with its load balancer.
func TestZonalShiftIsOneExpiringStatePerLoadBalancer(t *testing.T) {
	const web = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/web/50dc6c495c0c9188"
	const api = "arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/app/api/60dc6c495c0c9188"
	h := newHarness(t, zonalShift)
	h.engine.cfg.ZonalShiftResources = func(_ context.Context, _ *sql.Tx, region string) ([]ZonalResource, error) {
		return []ZonalResource{{1, web, "web", []string{region + "a", region + "b"}}, {4, api, "api", []string{region + "a", region + "c"}}}, nil
	}
	inject(t, h.db, "CREATE TABLE aws_elb_load_balancers(arn TEXT PRIMARY KEY)", "INSERT INTO aws_elb_load_balancers VALUES('"+web+"'),('"+api+"')")
	call := func(method, path string, input any, status int, code string) map[string]any {
		t.Helper()
		r := h.rest(arcZonalModel, method, path, input)
		expect(t, r, status, code)
		return r.body
	}
	refused := func(method, path string, input any, status int, code, reason string) map[string]any {
		t.Helper()
		body := call(method, path, input, status, code)
		if body["reason"] != reason {
			t.Fatalf("reason %v, want %s", body["reason"], reason)
		}
		return body
	}
	count := func(query string, want int) []any {
		t.Helper()
		items := call("GET", "/zonalshifts"+query, nil, 200, "")["items"].([]any)
		if len(items) != want {
			t.Fatalf("%q lists %d shifts, want %d: %v", query, len(items), want, items)
		}
		return items
	}
	// weight is what the load balancer reports for the zone a shift leaves.
	weight := func(want string) {
		t.Helper()
		got := call("GET", "/managedresources/"+url.PathEscape(web), nil, 200, "")
		weights, active := got["appliedWeights"].(map[string]any), len(got["zonalShifts"].([]any)) == 1
		if num(weights["use1-az1"]) != want || num(weights["use1-az2"]) != "1" || active != (want == "0") {
			t.Fatalf("want weight %s: %v", want, got)
		}
	}
	start := func(arn, zone, expires string) map[string]any {
		return map[string]any{"resourceIdentifier": arn, "awayFrom": zone, "expiresIn": expires, "comment": "drill"}
	}

	page := call("GET", "/managedresources?maxResults=1", nil, 200, "")
	rest := call("GET", "/managedresources?maxResults=1&nextToken="+str(page["nextToken"]), nil, 200, "")
	if last := rest["items"].([]any)[0].(map[string]any); last["name"] != "api" || rest["nextToken"] != nil || last["availabilityZones"].([]any)[1] != "use1-az3" {
		t.Fatalf("second page %v", rest)
	}
	weight("1")
	refused("POST", "/zonalshifts", start(web, "use1-az3", "2h"), 400, "ValidationException", "InvalidAz")
	refused("POST", "/zonalshifts", start(web, "use1-az1", "73h"), 400, "ValidationException", "InvalidExpiresIn")
	refused("POST", "/zonalshifts", start(web, "use1-az1", "2d"), 400, "ValidationException", "InvalidExpiresIn")
	call("POST", "/zonalshifts", start(web[:len(web)-1]+"9", "use1-az1", "2h"), 404, "ResourceNotFoundException")
	h.policy.deny["arc-zonal-shift:StartZonalShift "+web] = true
	call("POST", "/zonalshifts", start(web, "use1-az1", "2h"), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	count("", 0)

	first := call("POST", "/zonalshifts", start(web, "use1-az1", "2h"), 201, "")
	id := str(first["zonalShiftId"])
	conflict := refused("POST", "/zonalshifts", start(web, "use1-az2", "2h"), 409, "ConflictException", "ZonalShiftAlreadyExists")
	if first["status"] != "ACTIVE" || conflict["zonalShiftId"] != id {
		t.Fatalf("started %v, then %v", first, conflict)
	}
	weight("0")
	refused("PATCH", "/zonalshifts/"+id, map[string]any{}, 400, "ValidationException", "MissingValue")
	h.now = h.now.Add(90 * time.Minute)
	updated := call("PATCH", "/zonalshifts/"+id, map[string]any{"expiresIn": "60m"}, 200, "")
	if num(updated["expiryTime"]) != num(h.now.Add(time.Hour).Unix()) || updated["comment"] != "drill" {
		t.Fatalf("updated %v", updated)
	}
	h.now = h.now.Add(time.Hour - time.Millisecond)
	weight("0")
	h.now = h.now.Add(time.Millisecond)
	weight("1")
	refused("DELETE", "/zonalshifts/"+id, nil, 409, "ConflictException", "ZonalShiftStatusNotActive")

	second := str(call("POST", "/zonalshifts", start(web, "use1-az1", "1m"), 201, "")["zonalShiftId"])
	call("POST", "/zonalshifts", start(api, "use1-az3", "1m"), 201, "")
	if canceled := call("DELETE", "/zonalshifts/"+second, nil, 200, ""); canceled["status"] != "CANCELED" {
		t.Fatalf("canceled %v", canceled)
	}
	weight("1")
	call("DELETE", "/zonalshifts/unknown", nil, 404, "ResourceNotFoundException")
	count("?status=EXPIRED", 1)
	count("?status=ACTIVE&resourceIdentifier="+url.QueryEscape(web), 0)
	count("", 3)
	inject(t, h.db, "DELETE FROM aws_elb_load_balancers WHERE arn='"+web+"'")
	if left := count("", 1); left[0].(map[string]any)["resourceIdentifier"] != api {
		t.Fatalf("left %v", left)
	}
}
