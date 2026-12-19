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

const dmsTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"dms.amazonaws.com"}}]}`

func dmsAccessPolicy(statements ...string) string {
	return `{"Version":"2012-10-17","Statement":[` + strings.Join(statements, ",") + `]}`
}

func dmsAllow(action, resource string) string {
	return `{"Effect":"Allow","Action":"` + action + `","Resource":"` + resource + `"}`
}

// dmsStack is the DMS catalog service over the real native S3 and IAM stores.
type dmsStack struct {
	t      *testing.T
	engine *catalog.Engine
	s3     *S3Store
	iam    *IAMRoleStore
	role   IAMRole
}

func newDMSStack(t *testing.T) *dmsStack {
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("dms-target", "us-east-1"); err != nil {
		t.Fatal(err)
	}
	if err := s3.Create("dms-tokyo", "ap-northeast-1"); err != nil {
		t.Fatal(err)
	}
	st := &dmsStack{t: t, s3: s3, iam: iam}
	cfg := catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: core.Administrator,
		Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }, DMS: LocalDMS(),
		Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "dms" {
			services = append(services, svc)
		}
	}
	if st.engine, err = catalog.New(state.Database(), cfg, services); err != nil {
		t.Fatal(err)
	}
	if st.role, err = iam.Create(t.Context(), "dms-access", dmsTrust, "", 3600); err != nil {
		t.Fatal(err)
	}
	st.policy(dmsAllow("s3:ListBucket", "arn:aws:s3:::versions-test"), dmsAllow("s3:GetObject", "arn:aws:s3:::versions-test/in/*"),
		dmsAllow("s3:PutObject", "arn:aws:s3:::dms-target/*"))
	return st
}

func (st *dmsStack) policy(statements ...string) {
	st.t.Helper()
	if err := st.iam.PutPolicy(st.t.Context(), st.role.RoleName, "dms", dmsAccessPolicy(statements...)); err != nil {
		st.t.Fatal(err)
	}
}

func (st *dmsStack) call(op string, input any) (int, map[string]any) {
	st.t.Helper()
	raw, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "AmazonDMSv20160101."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIM/20261201/us-east-1/dms/aws4_request, SignedHeaders=host, Signature=0")
	w := httptest.NewRecorder()
	st.engine.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (st *dmsStack) put(bucket, key, body string) {
	st.t.Helper()
	if _, err := st.s3.Put(bucket, key, "text/csv", []byte(body), "", ""); err != nil {
		st.t.Fatal(err)
	}
}

// task creates the endpoints and a full-load task and returns the task ARN.
func (st *dmsStack) task(targetBucket string) string {
	st.t.Helper()
	def := `{"TableCount":1,"Tables":[{"TableName":"items","TablePath":"shop/items/","TableOwner":"shop","TableColumnsTotal":2,
 "TableColumns":[{"ColumnName":"id","ColumnType":"INT4"},{"ColumnName":"name","ColumnType":"STRING","ColumnLength":10}]}]}`
	steps := []struct {
		op    string
		input map[string]any
	}{
		{"CreateReplicationInstance", map[string]any{"ReplicationInstanceIdentifier": "rep", "ReplicationInstanceClass": "dms.t3.micro"}},
		{"CreateEndpoint", map[string]any{"EndpointIdentifier": "src", "EndpointType": "source", "EngineName": "s3",
			"S3Settings": map[string]any{"ServiceAccessRoleArn": st.role.Arn, "BucketName": "versions-test", "BucketFolder": "in", "ExternalTableDefinition": def}}},
		{"CreateEndpoint", map[string]any{"EndpointIdentifier": "dst", "EndpointType": "target", "EngineName": "s3",
			"S3Settings": map[string]any{"ServiceAccessRoleArn": st.role.Arn, "BucketName": targetBucket, "AddColumnName": true}}},
	}
	var arns []string
	for _, s := range steps {
		code, out := st.call(s.op, s.input)
		if code != 200 {
			st.t.Fatalf("%s %d %v", s.op, code, out)
		}
		for _, v := range out {
			m := v.(map[string]any)
			for _, k := range []string{"ReplicationInstanceArn", "EndpointArn"} {
				if a, ok := m[k].(string); ok {
					arns = append(arns, a)
				}
			}
		}
	}
	code, out := st.call("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "t", "ReplicationInstanceArn": arns[0], "SourceEndpointArn": arns[1],
		"TargetEndpointArn": arns[2], "MigrationType": "full-load",
		"TableMappings": `{"rules":[{"rule-type":"selection","rule-id":"1","rule-name":"1","object-locator":{"schema-name":"shop","table-name":"%"},"rule-action":"include"}]}`})
	if code != 200 {
		st.t.Fatalf("CreateReplicationTask %d %v", code, out)
	}
	return out["ReplicationTask"].(map[string]any)["ReplicationTaskArn"].(string)
}

func (st *dmsStack) start(task, kind string) map[string]any {
	st.t.Helper()
	code, out := st.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": kind})
	if code != 200 {
		st.t.Fatalf("start %d %v", code, out)
	}
	return out["ReplicationTask"].(map[string]any)
}

func TestDMSMigratesBetweenNativeS3BucketsWithTheServiceRole(t *testing.T) {
	st := newDMSStack(t)
	task := st.task("dms-target")
	st.put("versions-test", "in/shop/items/LOAD001.csv", "1,apple\n2,pear\n")
	st.put("versions-test", "in/shop/items/archive/old.csv", "x\n")
	run := st.start(task, "start-replication")
	if run["Status"] != "stopped" {
		t.Fatalf("run %v", run)
	}
	got, err := st.s3.Get("dms-target", "shop/items/LOAD00000001.csv", "")
	if err != nil || string(got.Data) != "id,name\n1,apple\n2,pear\n" || got.ContentType != "text/csv" {
		t.Fatalf("target %v %q", err, got.Data)
	}
}

func TestDMSBridgeRefusalsFailTheTableAndWriteNothing(t *testing.T) {
	cases := map[string]struct {
		setup func(st *dmsStack)
		want  string
	}{
		"untrusted role": {func(st *dmsStack) {
			if err := st.iam.UpdateTrust(st.t.Context(), st.role.RoleName, dpTrust); err != nil {
				st.t.Fatal(err)
			}
		}, "does not trust dms.amazonaws.com"},
		"no policy": {func(st *dmsStack) {
			if err := st.iam.DeletePolicy(st.t.Context(), st.role.RoleName, "dms"); err != nil {
				st.t.Fatal(err)
			}
		}, "no policy"},
		"list denied": {func(st *dmsStack) {
			st.policy(dmsAllow("s3:GetObject", "arn:aws:s3:::versions-test/in/*"), dmsAllow("s3:PutObject", "arn:aws:s3:::dms-target/*"))
		}, "may not list"},
		"get denied": {func(st *dmsStack) {
			st.policy(dmsAllow("s3:ListBucket", "arn:aws:s3:::versions-test"), dmsAllow("s3:PutObject", "arn:aws:s3:::dms-target/*"))
		}, "may not read"},
		"put denied": {func(st *dmsStack) {
			st.policy(dmsAllow("s3:ListBucket", "arn:aws:s3:::versions-test"), dmsAllow("s3:GetObject", "arn:aws:s3:::versions-test/in/*"))
		}, "may not write"},
		"too many objects": {func(st *dmsStack) {
			for i := 0; i < 17; i++ {
				st.put("versions-test", "in/shop/items/part"+string(rune('a'+i))+".csv", "3,x\n")
			}
		}, "local limits"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			st := newDMSStack(t)
			task := st.task("dms-target")
			st.put("versions-test", "in/shop/items/LOAD001.csv", "1,apple\n")
			c.setup(st)
			run := st.start(task, "start-replication")
			if run["Status"] != "failed" || !strings.Contains(run["LastFailureMessage"].(string), c.want) {
				t.Fatalf("run %v, want failure containing %q", run, c.want)
			}
			if _, err := st.s3.Get("dms-target", "shop/items/LOAD00000001.csv", ""); err == nil {
				t.Fatal("a refused run wrote the target")
			}
		})
	}
	t.Run("bucket in another Region", func(t *testing.T) {
		st := newDMSStack(t)
		task := st.task("dms-tokyo")
		st.put("versions-test", "in/shop/items/LOAD001.csv", "1,apple\n")
		if run := st.start(task, "start-replication"); run["Status"] != "failed" || !strings.Contains(run["LastFailureMessage"].(string), "does not exist in us-east-1") {
			t.Fatalf("run %v", run)
		}
	})
	t.Run("missing role", func(t *testing.T) {
		st := newDMSStack(t)
		task := st.task("dms-target")
		st.put("versions-test", "in/shop/items/LOAD001.csv", "1,apple\n")
		if err := st.iam.DeletePolicy(t.Context(), st.role.RoleName, "dms"); err != nil {
			t.Fatal(err)
		}
		if err := st.iam.Delete(t.Context(), st.role.RoleName); err != nil {
			t.Fatal(err)
		}
		if run := st.start(task, "start-replication"); run["Status"] != "failed" || !strings.Contains(run["LastFailureMessage"].(string), "does not exist") {
			t.Fatalf("run %v", run)
		}
	})
}

func TestDMSBridgeRefusesRolesOutsideTheLocalAccount(t *testing.T) {
	st := newDMSStack(t)
	tx, err := st.s3.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, role := range []string{"arn:aws:iam::000000000000:user/x", "arn:aws:iam::111111111111:role/dms-access", "arn:aws:iam::000000000000:role/a.b"} {
		_, err := dmsRead(t.Context(), tx, catalog.DMSRead{Region: "us-east-1", Role: role, Bucket: "versions-test", Prefix: "in/", MaxObjects: 1, MaxBytes: 1})
		var problem *catalog.DMSProblem
		if !errors.As(err, &problem) {
			t.Errorf("%s: %v", role, err)
		}
	}
	err = dmsWrite(t.Context(), tx, catalog.DMSWrite{Region: "us-east-1", Role: st.role.Arn, Bucket: "dms-target", Key: "k", Data: make([]byte, core.MaxObjectBytes+1)})
	var problem *catalog.DMSProblem
	if !errors.As(err, &problem) || !strings.Contains(problem.Message, "size limit") {
		t.Fatalf("oversize write: %v", err)
	}
}

func TestDMSBridgeRefusesMissingBucketsPoliciesAndWrites(t *testing.T) {
	st := newDMSStack(t)
	tx, err := st.s3.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	problem := func(err error, want string) {
		t.Helper()
		var p *catalog.DMSProblem
		if !errors.As(err, &p) || !strings.Contains(p.Message, want) {
			t.Fatalf("error %v, want a problem containing %q", err, want)
		}
	}
	read := catalog.DMSRead{Region: "us-east-1", Role: st.role.Arn, Bucket: "nobucket", Prefix: "in/", MaxObjects: 1, MaxBytes: 1}
	_, err = dmsRead(t.Context(), tx, read)
	problem(err, "Bucket nobucket does not exist in us-east-1")
	read.Bucket = "dms-tokyo"
	_, err = dmsRead(t.Context(), tx, read)
	problem(err, "Bucket dms-tokyo does not exist in us-east-1")
	write := catalog.DMSWrite{Region: "us-east-1", Role: "arn:aws:iam::000000000000:role/missing", Bucket: "dms-target", Key: "k", Data: []byte("x")}
	problem(dmsWrite(t.Context(), tx, write), "does not exist")
	write.Role, write.Bucket = st.role.Arn, "nobucket"
	problem(dmsWrite(t.Context(), tx, write), "Bucket nobucket does not exist")
	if _, err := tx.Exec("UPDATE identity_policies SET document='{not json' WHERE name=?", st.role.RoleName); err != nil {
		t.Fatal(err)
	}
	write.Bucket = "dms-target"
	problem(dmsWrite(t.Context(), tx, write), "cannot be evaluated")
}

func TestDMSFullStoreFailsTheTableAndKeepsItsEarlierTarget(t *testing.T) {
	st := newDMSStack(t)
	task := st.task("dms-target")
	st.put("versions-test", "in/shop/items/LOAD001.csv", "1,apple\n")
	if run := st.start(task, "start-replication"); run["Status"] != "stopped" {
		t.Fatalf("first run %v", run)
	}
	before, err := st.s3.Get("dms-target", "shop/items/LOAD00000001.csv", "")
	if err != nil {
		t.Fatal(err)
	}
	st.put("versions-test", "in/shop/items/LOAD001.csv", "1,apple\n2,pear\n3,plum\n")
	// Leave less room than the reload needs: the store refuses the new version
	// after the previous object was already replaced, and the table's savepoint
	// must restore it.
	var used int
	if err := st.s3.db.QueryRow(`SELECT
 (SELECT coalesce(sum(length(data)),0) FROM aws_s3_parts)+(SELECT coalesce(sum(length(data)),0) FROM aws_s3_versions)+(SELECT coalesce(sum(length(data)),0) FROM objects o WHERE NOT EXISTS(SELECT 1 FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if _, err := st.s3.db.Exec(`INSERT INTO objects(bucket,key,content_type,etag,modified,data) VALUES('versions-test','filler','x','"e"','2026-12-01T00:00:00Z',zeroblob(?))`, core.MaxStoredBytes-used-5); err != nil {
		t.Fatal(err)
	}
	run := st.start(task, "reload-target")
	if run["Status"] != "failed" || !strings.Contains(run["LastFailureMessage"].(string), "storage limit") {
		t.Fatalf("reload %v", run)
	}
	after, err := st.s3.Get("dms-target", "shop/items/LOAD00000001.csv", "")
	if err != nil || string(after.Data) != string(before.Data) || after.ETag != before.ETag {
		t.Fatalf("the failed reload changed the target: %v %q -> %q", err, before.Data, after.Data)
	}
}

func TestDMSBridgeReportsStoreFaultsAsErrorsNotRefusals(t *testing.T) {
	// A store fault is not a table error: the bridge returns it as an error, so
	// the engine answers 500 and the run changes nothing.
	for name, fault := range map[string]string{
		"role table":   "ALTER TABLE aws_iam_roles RENAME TO broken_roles",
		"policy table": "ALTER TABLE identity_policies RENAME TO broken_policies",
		"bucket table": "ALTER TABLE buckets RENAME TO broken_buckets",
		"object table": "ALTER TABLE objects RENAME TO broken_objects",
	} {
		t.Run(name, func(t *testing.T) {
			st := newDMSStack(t)
			st.put("versions-test", "in/shop/items/LOAD001.csv", "1,apple\n")
			tx, err := st.s3.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(fault); err != nil {
				t.Fatal(err)
			}
			var problem *catalog.DMSProblem
			_, err = dmsRead(t.Context(), tx, catalog.DMSRead{Region: "us-east-1", Role: st.role.Arn, Bucket: "versions-test", Prefix: "in/shop/items/", MaxObjects: 16, MaxBytes: 1 << 20})
			if err == nil || errors.As(err, &problem) {
				t.Fatalf("read: want a store error, got %v", err)
			}
		})
	}
}
