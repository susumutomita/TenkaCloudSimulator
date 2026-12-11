package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// crFakeS3 stands in for the local S3 and IAM bridge of internal/aws: it
// holds objects per bucket and refuses what a test marks as denied.
type crFakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte // "bucket/key"
	deny    map[string]bool   // "op" or "op bucket/key" or "table"
	calls   []CleanRoomsS3Request
	fault   error
}

func newCRFakeS3() *crFakeS3 {
	return &crFakeS3{objects: map[string][]byte{}, deny: map[string]bool{}}
}

func (f *crFakeS3) hook(_ context.Context, _ *sql.Tx, r CleanRoomsS3Request) ([]CleanRoomsS3Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r)
	if f.fault != nil && r.Op == "put" {
		return nil, f.fault
	}
	path := r.Bucket + "/" + r.Key
	if f.deny[r.Op] || f.deny[r.Op+" "+path] {
		return nil, &CleanRoomsS3Error{Code: "RESOURCE_ACCESS_DENIED", Message: "denied " + r.Op + " " + path}
	}
	switch r.Op {
	case "table":
		return nil, nil
	case "list":
		var out []CleanRoomsS3Object
		for k := range f.objects {
			if strings.HasPrefix(k, r.Bucket+"/"+r.Key) {
				out = append(out, CleanRoomsS3Object{Key: strings.TrimPrefix(k, r.Bucket+"/")})
			}
		}
		sort.Slice(out, func(a, b int) bool { return out[a].Key < out[b].Key })
		return out, nil
	case "get":
		data, ok := f.objects[path]
		if !ok || len(data) > r.Max {
			return nil, &CleanRoomsS3Error{Code: "RESOURCE_NOT_FOUND", Message: "missing " + path}
		}
		return []CleanRoomsS3Object{{Key: r.Key, Data: data}}, nil
	case "put":
		if _, ok := f.objects[path]; ok {
			return nil, &CleanRoomsS3Error{Code: "INVALID_RESOURCE", Message: "exists " + path}
		}
		f.objects[path] = append([]byte(nil), r.Data...)
		return nil, nil
	}
	return nil, &CleanRoomsS3Error{Code: "INVALID_RESOURCE", Message: "unknown op"}
}

func (f *crFakeS3) object(path string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.objects[path]
	return string(data), ok
}

type crHarness struct {
	*harness
	s3       *crFakeS3
	implicit map[string]bool
	onAuth   func(action, resource string)
}

func newCRHarness(t *testing.T) *crHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return newCRHarnessOn(t, store.Database())
}

func newCRHarnessOn(t *testing.T, db *sql.DB) *crHarness {
	t.Helper()
	h := &crHarness{harness: &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}, s3: newCRFakeS3(), implicit: map[string]bool{}}
	h.start()
	return h
}

// start composes a fresh engine over the same database, as a restart does.
func (h *crHarness) start() {
	h.t.Helper()
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.authorize, Now: func() time.Time { return h.now }, CleanRoomsS3: h.s3.hook}, []*Service{glue, cleanRooms})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
}

// authorize answers implicitDeny for actions a test lists, calls a test's
// hook, then applies the explicit denials of the shared policy fake.
func (h *crHarness) authorize(ctx context.Context, principal, action, resource string) (string, error) {
	if h.onAuth != nil {
		h.onAuth(action, resource)
	}
	if h.implicit[action] {
		return "implicitDeny", nil
	}
	return h.policy.authorize(ctx, principal, action, resource)
}

func (h *crHarness) in(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "cleanrooms", region)
	return h.do(req)
}

func (h *crHarness) cr(method, path string, input any) reply {
	h.t.Helper()
	return h.in("us-east-1", method, path, input)
}

func (h *crHarness) ok(method, path string, input any) map[string]any {
	h.t.Helper()
	r := h.cr(method, path, input)
	if r.status != 200 {
		h.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r.body
}

func crObj(v any) map[string]any { m, _ := v.(map[string]any); return m }

// crGlueOrders stores the Glue table sales.orders that configured tables in
// these tests reference, with data under s3://data-bucket/orders/.
func crGlueOrders(h *harness, columns ...string) {
	h.t.Helper()
	expect(h.t, h.json1("glue", "CreateDatabase", map[string]any{"DatabaseInput": map[string]any{"Name": "sales"}}), 200, "")
	var cols []any
	for _, c := range columns {
		name, kind, _ := strings.Cut(c, ":")
		cols = append(cols, map[string]any{"Name": name, "Type": kind})
	}
	expect(h.t, h.json1("glue", "CreateTable", map[string]any{"DatabaseName": "sales", "TableInput": map[string]any{"Name": "orders",
		"Parameters": map[string]any{"skip.header.line.count": "1"},
		"StorageDescriptor": map[string]any{"Location": "s3://data-bucket/orders/", "Columns": cols,
			"InputFormat": crTextInput, "SerdeInfo": map[string]any{"SerializationLibrary": crLazySimpleSerDe, "Parameters": map[string]any{"field.delim": ","}}}}}), 200, "")
}

func (h *crHarness) glueTable(columns ...string) { crGlueOrders(h.harness, columns...) }

const crOrders = "customer,region,amount\nc1,east,10\nc2,east,20\nc3,east,30\nc1,west,5\nc4,west,7\nc5,north,1\n"

type crWorld struct {
	collaboration, membership, table, association string
}

// world builds a collaboration whose creator can query and receive results,
// its membership, a configured table with an aggregation rule and the
// association named orders.
func (h *crHarness) world(minimum int) crWorld {
	h.t.Helper()
	h.glueTable("customer:string", "region:string", "amount:bigint")
	h.s3.objects["data-bucket/orders/part-0.csv"] = []byte(crOrders)
	var w crWorld
	c := h.ok("POST", "/collaborations", map[string]any{"name": "study", "description": "joint study", "members": []any{},
		"creatorMemberAbilities": []any{"CAN_QUERY", "CAN_RECEIVE_RESULTS"}, "creatorDisplayName": "Creator", "queryLogStatus": "DISABLED"})
	w.collaboration = str(crObj(c["collaboration"])["id"])
	m := h.ok("POST", "/memberships", map[string]any{"collaborationIdentifier": w.collaboration, "queryLogStatus": "DISABLED",
		"defaultResultConfiguration": map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "results", "keyPrefix": "out"}}}})
	w.membership = str(crObj(m["membership"])["id"])
	t := h.ok("POST", "/configuredTables", map[string]any{"name": "orders", "analysisMethod": "DIRECT_QUERY",
		"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "orders"}},
		"allowedColumns": []any{"customer", "region", "amount"}})
	w.table = str(crObj(t["configuredTable"])["id"])
	h.ok("POST", "/configuredTables/"+w.table+"/analysisRule", crAggregationRule(minimum))
	a := h.ok("POST", "/memberships/"+w.membership+"/configuredTableAssociations", map[string]any{"name": "Orders", "configuredTableIdentifier": w.table,
		"roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader"})
	w.association = str(crObj(a["configuredTableAssociation"])["id"])
	return w
}

func crAggregationRule(minimum int) map[string]any {
	return map[string]any{"analysisRuleType": "AGGREGATION", "analysisRulePolicy": map[string]any{"v1": map[string]any{"aggregation": map[string]any{
		"aggregateColumns": []any{map[string]any{"columnNames": []any{"customer"}, "function": "COUNT_DISTINCT"}, map[string]any{"columnNames": []any{"amount"}, "function": "SUM"}, map[string]any{"columnNames": []any{"amount"}, "function": "AVG"}},
		"joinColumns":      []any{}, "dimensionColumns": []any{"region"}, "scalarFunctions": []any{},
		"outputConstraints": []any{map[string]any{"columnName": "customer", "minimum": minimum, "type": "COUNT_DISTINCT"}}}}}}
}

func (h *crHarness) query(w crWorld, sql string) map[string]any {
	h.t.Helper()
	r := h.ok("POST", "/memberships/"+w.membership+"/protectedQueries", map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": sql}})
	return crObj(r["protectedQuery"])
}

func TestCleanRoomsAggregationQueryRemovesRowsBelowTheMinimum(t *testing.T) {
	h := newCRHarness(t)
	w := h.world(2)
	pq := h.query(w, "SELECT region, COUNT(DISTINCT customer) AS customers, SUM(amount) FROM orders GROUP BY region")
	if pq["status"] != "SUCCESS" {
		t.Fatalf("query did not succeed: %v", pq)
	}
	location := str(crObj(crObj(pq["result"])["output"])["s3"].(map[string]any)["location"])
	want := "s3://results/out/" + str(pq["id"]) + "/result.csv"
	if location != want {
		t.Fatalf("location %s, want %s", location, want)
	}
	got, ok := h.s3.object(strings.TrimPrefix(location, "s3://"))
	if !ok || got != "region,customers,sum(amount)\neast,3,60\nwest,2,12\n" {
		t.Fatalf("result %q", got)
	}
}
