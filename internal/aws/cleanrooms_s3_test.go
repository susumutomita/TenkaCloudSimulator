package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// crStack is AWS Clean Rooms and Glue over the real S3 and IAM tables: the
// protected query reaches them through LocalCleanRoomsS3, the bridge the
// server binds.
type crStack struct {
	t      *testing.T
	engine *catalog.Engine
	s3     *S3Store
	iam    *IAMRoleStore
	put    bool
}

const crReaderTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"cleanrooms.amazonaws.com"}}]}`

func newCRStack(t *testing.T) *crStack {
	t.Helper()
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	st := &crStack{t: t, s3: s3, iam: iam}
	cfg := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }, CleanRoomsS3: LocalCleanRoomsS3,
		Authorize: func(_ context.Context, _, action, resource string) (string, error) {
			if action == "s3:PutObject" && (!st.put || !strings.HasPrefix(resource, "arn:aws:s3:::versions-test/results/")) {
				return "implicitDeny", nil
			}
			return "allowed", nil
		}}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "glue" || svc.Model == "cleanrooms" {
			services = append(services, svc)
		}
	}
	if st.engine, err = catalog.New(state.Database(), cfg, services); err != nil {
		t.Fatal(err)
	}
	if _, err = s3.Put("versions-test", "orders/part-0", "text/csv", []byte("c1,east,10\nc2,east,20\nc3,west,5\n"), "", ""); err != nil {
		t.Fatal(err)
	}
	return st
}

func (st *crStack) role(name, trust, policy string) {
	st.t.Helper()
	if _, err := st.iam.Create(st.t.Context(), name, trust, "", 3600); err != nil {
		st.t.Fatal(err)
	}
	if policy != "" {
		if err := st.iam.PutPolicy(st.t.Context(), name, "access", policy); err != nil {
			st.t.Fatal(err)
		}
	}
}

func (st *crStack) call(service, method, path string, input any, target string) map[string]any {
	st.t.Helper()
	raw, _ := json.Marshal(input)
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	if target != "" {
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", target)
	}
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIM/20261201/us-east-1/"+service+"/aws4_request, SignedHeaders=host, Signature=0")
	w := httptest.NewRecorder()
	st.engine.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != 200 {
		st.t.Fatalf("%s %s %s: %d %s", service, method, path+target, w.Code, w.Body.String())
	}
	return body
}

// setup stores the Glue table, a collaboration, its membership with the
// given result role, a configured table with an aggregation rule and its
// association with the reader role, and returns the membership ID.
func (st *crStack) setup(resultRole string) string {
	st.t.Helper()
	st.call("glue", "POST", "/", map[string]any{"DatabaseInput": map[string]any{"Name": "sales"}}, "AWSGlue.CreateDatabase")
	st.call("glue", "POST", "/", map[string]any{"DatabaseName": "sales", "TableInput": map[string]any{"Name": "orders",
		"StorageDescriptor": map[string]any{"Location": "s3://versions-test/orders/", "Columns": []any{
			map[string]any{"Name": "customer", "Type": "string"}, map[string]any{"Name": "region", "Type": "string"}, map[string]any{"Name": "amount", "Type": "bigint"}},
			"SerdeInfo": map[string]any{"SerializationLibrary": "org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe", "Parameters": map[string]any{"field.delim": ","}}}}}, "AWSGlue.CreateTable")
	c := st.call("cleanrooms", "POST", "/collaborations", map[string]any{"name": "study", "description": "joint", "members": []any{},
		"creatorMemberAbilities": []any{"CAN_QUERY", "CAN_RECEIVE_RESULTS"}, "creatorDisplayName": "Creator", "queryLogStatus": "DISABLED"}, "")
	result := map[string]any{"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "versions-test", "keyPrefix": "results"}}}
	if resultRole != "" {
		result["roleArn"] = resultRole
	}
	m := st.call("cleanrooms", "POST", "/memberships", map[string]any{"collaborationIdentifier": c["collaboration"].(map[string]any)["id"], "queryLogStatus": "DISABLED",
		"defaultResultConfiguration": result}, "")
	membership := m["membership"].(map[string]any)["id"].(string)
	tbl := st.call("cleanrooms", "POST", "/configuredTables", map[string]any{"name": "orders", "analysisMethod": "DIRECT_QUERY",
		"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "orders"}}, "allowedColumns": []any{"customer", "region", "amount"}}, "")
	table := tbl["configuredTable"].(map[string]any)["id"].(string)
	st.call("cleanrooms", "POST", "/configuredTables/"+table+"/analysisRule", map[string]any{"analysisRuleType": "AGGREGATION", "analysisRulePolicy": map[string]any{"v1": map[string]any{"aggregation": map[string]any{
		"aggregateColumns": []any{map[string]any{"columnNames": []any{"amount"}, "function": "SUM"}}, "joinColumns": []any{}, "dimensionColumns": []any{"region"},
		"scalarFunctions": []any{}, "outputConstraints": []any{map[string]any{"columnName": "customer", "minimum": 2, "type": "COUNT_DISTINCT"}}}}}}, "")
	st.call("cleanrooms", "POST", "/memberships/"+membership+"/configuredTableAssociations", map[string]any{"name": "orders", "configuredTableIdentifier": table,
		"roleArn": "arn:aws:iam::000000000000:role/reader"}, "")
	return membership
}

func (st *crStack) query(membership string) map[string]any {
	st.t.Helper()
	body := st.call("cleanrooms", "POST", "/memberships/"+membership+"/protectedQueries", map[string]any{"type": "SQL",
		"sqlParameters": map[string]any{"queryString": "SELECT region, SUM(amount) FROM orders GROUP BY region"}}, "")
	return body["protectedQuery"].(map[string]any)
}

const crReaderPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["glue:GetTable","s3:ListBucket","s3:GetObject"],"Resource":"*"}]}`

func TestCleanRoomsBridgeReadsWithTheAssociationRoleAndWritesWithTheResultRole(t *testing.T) {
	st := newCRStack(t)
	st.role("reader", crReaderTrust, crReaderPolicy)
	st.role("writer", crReaderTrust, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/results/*"}]}`)
	membership := st.setup("arn:aws:iam::000000000000:role/writer")
	pq := st.query(membership)
	if pq["status"] != "SUCCESS" {
		t.Fatalf("query %v", pq)
	}
	object, err := st.s3.Get("versions-test", "results/"+pq["id"].(string)+"/result.csv", "")
	if err != nil || string(object.Data) != "region,sum(amount)\neast,30\n" {
		t.Fatalf("result %q %v", object.Data, err)
	}
}

func TestCleanRoomsBridgeFailsTheQueryForAnUntrustedOrUnderprivilegedRole(t *testing.T) {
	for name, tc := range map[string]struct{ trust, policy, code string }{
		"untrusted":  {strings.Replace(crReaderTrust, "cleanrooms", "glue", 1), crReaderPolicy, "does not trust"},
		"no glue":    {crReaderTrust, strings.Replace(crReaderPolicy, `"glue:GetTable",`, "", 1), "glue:GetTable"},
		"no list":    {crReaderTrust, strings.Replace(crReaderPolicy, `"s3:ListBucket",`, "", 1), "may not list"},
		"no get":     {crReaderTrust, strings.Replace(crReaderPolicy, `,"s3:GetObject"`, "", 1), "may not read"},
		"no policy":  {crReaderTrust, "", "has no policy"},
		"caller put": {crReaderTrust, crReaderPolicy, "may not write"},
	} {
		t.Run(name, func(t *testing.T) {
			st := newCRStack(t)
			st.role("reader", tc.trust, tc.policy)
			st.put = name != "caller put"
			membership := st.setup("")
			pq := st.query(membership)
			failure, _ := pq["error"].(map[string]any)
			if pq["status"] != "FAILED" || failure["code"] != "RESOURCE_ACCESS_DENIED" || !strings.Contains(failure["message"].(string), tc.code) {
				t.Fatalf("query %v", pq)
			}
			if _, err := st.s3.Get("versions-test", "results/"+pq["id"].(string)+"/result.csv", ""); err == nil {
				t.Fatal("a failed query wrote a result")
			}
		})
	}
}

// Without a result role the caller's own s3:PutObject decides the write.
func TestCleanRoomsBridgeWritesForTheCallerWithoutAResultRole(t *testing.T) {
	st := newCRStack(t)
	st.role("reader", crReaderTrust, crReaderPolicy)
	membership := st.setup("")
	if pq := st.query(membership); pq["status"] != "FAILED" {
		t.Fatalf("a caller without s3:PutObject: %v", pq)
	}
	st.put = true
	pq := st.query(membership)
	if pq["status"] != "SUCCESS" {
		t.Fatalf("a caller with s3:PutObject: %v", pq)
	}
	if object, err := st.s3.Get("versions-test", "results/"+pq["id"].(string)+"/result.csv", ""); err != nil || len(object.Data) == 0 {
		t.Fatalf("result %v", err)
	}
}

// Direct calls of the bridge: every refusal is a *CleanRoomsS3Error with a
// documented ProtectedQueryError code and writes nothing.
func TestCleanRoomsBridgeRefusalsCarryDocumentedCodes(t *testing.T) {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("tokyo-bucket", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := iam.Create(t.Context(), "reader", crReaderTrust, "", 3600); err != nil {
		t.Fatal(err)
	}
	if err := iam.PutPolicy(t.Context(), "reader", "access", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:GetObject","s3:PutObject"],"Resource":"*"}]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := iam.Create(t.Context(), "garbled", crReaderTrust, "", 3600); err != nil {
		t.Fatal(err)
	}
	if _, err := state.Database().Exec("INSERT INTO identity_policies(name,document) VALUES('garbled','not json')"); err != nil {
		t.Skip("identity_policies has another shape:", err)
	}
	if _, err := s3.Put("versions-test", "orders/a", "text/csv", []byte("x"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s3.Put("versions-test", "orders/b", "text/csv", []byte("y"), "", ""); err != nil {
		t.Fatal(err)
	}
	role := "arn:aws:iam::000000000000:role/reader"
	for name, tc := range map[string]struct {
		req  catalog.CleanRoomsS3Request
		code string
	}{
		"other account":   {catalog.CleanRoomsS3Request{Op: "get", Region: "us-east-1", Role: "arn:aws:iam::111122223333:role/reader", Bucket: "versions-test", Key: "orders/a", Max: 10}, "RESOURCE_ACCESS_DENIED"},
		"missing role":    {catalog.CleanRoomsS3Request{Op: "get", Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/absent", Bucket: "versions-test", Key: "orders/a", Max: 10}, "RESOURCE_ACCESS_DENIED"},
		"garbled policy":  {catalog.CleanRoomsS3Request{Op: "get", Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/garbled", Bucket: "versions-test", Key: "orders/a", Max: 10}, "RESOURCE_ACCESS_DENIED"},
		"missing bucket":  {catalog.CleanRoomsS3Request{Op: "get", Region: "us-east-1", Role: role, Bucket: "absent-bucket", Key: "orders/a", Max: 10}, "RESOURCE_NOT_FOUND"},
		"other Region":    {catalog.CleanRoomsS3Request{Op: "get", Region: "us-east-1", Role: role, Bucket: "tokyo-bucket", Key: "orders/a", Max: 10}, "RESOURCE_NOT_FOUND"},
		"too large":       {catalog.CleanRoomsS3Request{Op: "get", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "orders/a", Max: 0}, "INSUFFICIENT_COMPUTE"},
		"too many":        {catalog.CleanRoomsS3Request{Op: "list", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "orders/", Max: 1}, "INSUFFICIENT_COMPUTE"},
		"bad key":         {catalog.CleanRoomsS3Request{Op: "put", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "out/a\tb", Data: []byte("r")}, "INVALID_RESOURCE"},
		"existing object": {catalog.CleanRoomsS3Request{Op: "put", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "orders/a", Data: []byte("r")}, "INVALID_RESOURCE"},
		"caller too big":  {catalog.CleanRoomsS3Request{Op: "put", Region: "us-east-1", Bucket: "versions-test", Key: "out/big", Data: make([]byte, core.MaxObjectBytes+1)}, "INSUFFICIENT_COMPUTE"},
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := state.Database().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			_, err = LocalCleanRoomsS3(t.Context(), tx, tc.req)
			var failure *catalog.CleanRoomsS3Error
			if !errors.As(err, &failure) || failure.Code != tc.code {
				t.Fatalf("%v, want %s", err, tc.code)
			}
		})
	}
	tx, err := state.Database().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	keys, err := LocalCleanRoomsS3(t.Context(), tx, catalog.CleanRoomsS3Request{Op: "list", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "orders/", Max: 2})
	if err != nil || len(keys) != 2 || keys[0].Key != "orders/a" {
		t.Fatalf("list %v %v", keys, err)
	}
	if _, err := LocalCleanRoomsS3(t.Context(), tx, catalog.CleanRoomsS3Request{Op: "copy", Region: "us-east-1", Role: role, Bucket: "versions-test"}); err == nil || errors.As(err, new(*catalog.CleanRoomsS3Error)) {
		t.Fatalf("an unknown operation is a fault, not a query failure: %v", err)
	}
}

// The result is written with the membership's result role: a role without
// s3:PutObject on the result key fails the query and writes nothing, even
// though the caller itself may write there.
func TestCleanRoomsBridgeResultRoleNeedsPutObject(t *testing.T) {
	st := newCRStack(t)
	st.put = true
	st.role("reader", crReaderTrust, crReaderPolicy)
	st.role("writer", crReaderTrust, `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/elsewhere/*"}]}`)
	membership := st.setup("arn:aws:iam::000000000000:role/writer")
	pq := st.query(membership)
	failure, _ := pq["error"].(map[string]any)
	if pq["status"] != "FAILED" || failure["code"] != "RESOURCE_ACCESS_DENIED" || !strings.Contains(failure["message"].(string), "role writer may not write") {
		t.Fatalf("query %v", pq)
	}
	if _, err := st.s3.Get("versions-test", "results/"+pq["id"].(string)+"/result.csv", ""); err == nil {
		t.Fatal("a result role without s3:PutObject wrote the result")
	}
}

// A fault of the store is returned as it is, never as a query failure, so the
// protected query request fails and records nothing.
func TestCleanRoomsBridgeReportsStorageFaultsAsFaults(t *testing.T) {
	role := "arn:aws:iam::000000000000:role/reader"
	for name, tc := range map[string]struct {
		table string
		req   catalog.CleanRoomsS3Request
	}{
		"role read":    {"aws_iam_roles", catalog.CleanRoomsS3Request{Op: "table", Region: "us-east-1", Role: role, GlueTable: "arn:aws:glue:us-east-1:000000000000:table/sales/orders"}},
		"policy read":  {"identity_policies", catalog.CleanRoomsS3Request{Op: "table", Region: "us-east-1", Role: role, GlueTable: "arn:aws:glue:us-east-1:000000000000:table/sales/orders"}},
		"bucket read":  {"buckets", catalog.CleanRoomsS3Request{Op: "list", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "orders/", Max: 10}},
		"object list":  {"objects", catalog.CleanRoomsS3Request{Op: "list", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "orders/", Max: 10}},
		"object read":  {"objects", catalog.CleanRoomsS3Request{Op: "get", Region: "us-east-1", Role: role, Bucket: "versions-test", Key: "orders/a", Max: 10}},
		"object write": {"objects", catalog.CleanRoomsS3Request{Op: "put", Region: "us-east-1", Bucket: "versions-test", Key: "out/result.csv", Data: []byte("r")}},
	} {
		t.Run(name, func(t *testing.T) {
			state, _ := s3TestState(t)
			iam, err := NewIAMRoleStore(state.Database())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := iam.Create(t.Context(), "reader", crReaderTrust, "", 3600); err != nil {
				t.Fatal(err)
			}
			if err := iam.PutPolicy(t.Context(), "reader", "access", crReaderPolicy); err != nil {
				t.Fatal(err)
			}
			tx, err := state.Database().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec("ALTER TABLE " + tc.table + " RENAME TO " + tc.table + "_gone"); err != nil {
				t.Fatal(err)
			}
			_, err = LocalCleanRoomsS3(t.Context(), tx, tc.req)
			if err == nil || errors.As(err, new(*catalog.CleanRoomsS3Error)) {
				t.Fatalf("a storage fault was reported as %v", err)
			}
		})
	}
}
