package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

// Every native MemoryDB operation is rerun once per storage operation with
// that operation failing: each failure must be reported, writes must leave
// every table unchanged and a fault-free retry must succeed.
func TestMemoryDBEveryOperationReportsStorageFaults(t *testing.T) {
	type step struct {
		op    string
		input map[string]any
		write bool
	}
	steps := []step{
		{"DescribeClusters", map[string]any{}, false},
		{"DescribeClusters", map[string]any{"ClusterName": "c"}, false},
		{"DescribeACLs", map[string]any{}, false},
		{"DescribeACLs", map[string]any{"ACLName": "team"}, false},
		{"DescribeUsers", map[string]any{}, false},
		{"DescribeUsers", map[string]any{"UserName": "u"}, false},
		{"ListTags", map[string]any{"ResourceArn": "arn:aws:memorydb:us-east-1:000000000000:cluster/c"}, false},
		{"CreateCluster", map[string]any{"ClusterName": "n", "NodeType": "db.t4g.small", "ACLName": "team", "SubnetGroupName": "net", "ParameterGroupName": "pg",
			"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, true},
		{"UpdateCluster", map[string]any{"ClusterName": "c", "ACLName": "spare", "ParameterGroupName": "pg", "ReplicaConfiguration": map[string]any{"ReplicaCount": 2}}, true},
		{"DeleteCluster", map[string]any{"ClusterName": "c"}, true},
		{"CreateACL", map[string]any{"ACLName": "new", "UserNames": []any{"u", "v"}, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, true},
		{"UpdateACL", map[string]any{"ACLName": "spare", "UserNamesToAdd": []any{"v"}, "UserNamesToRemove": []any{"u"}}, true},
		{"DeleteACL", map[string]any{"ACLName": "spare"}, true},
		{"DeleteUser", map[string]any{"UserName": "u"}, true},
		{"DeleteSubnetGroup", map[string]any{"SubnetGroupName": "other"}, true},
		{"DeleteParameterGroup", map[string]any{"ParameterGroupName": "spare-pg"}, true},
	}
	for _, s := range steps {
		t.Run(s.op, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{memoryDB})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, op string, input map[string]any) error {
					data, _ := json.Marshal(input)
					req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
					req.Header.Set("X-Amz-Target", "AmazonMemoryDB."+op)
					req.Header.Set("Content-Type", "application/x-amz-json-1.1")
					sign(req, "memorydb", "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					if w.Code >= 400 {
						return errors.New(w.Body.String())
					}
					return nil
				}
				must := func(op string, input map[string]any) {
					if err := send(context.Background(), op, input); err != nil {
						t.Fatal(op, err)
					}
				}
				for _, u := range []string{"u", "v"} {
					must("CreateUser", map[string]any{"UserName": u, "AccessString": "on", "AuthenticationMode": map[string]any{"Type": "iam"}})
				}
				must("CreateSubnetGroup", map[string]any{"SubnetGroupName": "net", "SubnetIds": []any{"subnet-1"}})
				must("CreateSubnetGroup", map[string]any{"SubnetGroupName": "other", "SubnetIds": []any{"subnet-1"}})
				must("CreateParameterGroup", map[string]any{"ParameterGroupName": "pg", "Family": "memorydb_valkey7"})
				must("CreateParameterGroup", map[string]any{"ParameterGroupName": "spare-pg", "Family": "memorydb_valkey7"})
				must("CreateACL", map[string]any{"ACLName": "team", "UserNames": []any{"u"}})
				must("CreateACL", map[string]any{"ACLName": "spare", "UserNames": []any{"u"}})
				now = now.Add(time.Hour)
				must("CreateCluster", map[string]any{"ClusterName": "c", "NodeType": "db.t4g.small", "ACLName": "team", "SubnetGroupName": "net",
					"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
				now = now.Add(time.Hour)
				return func(ctx context.Context) error { return send(ctx, s.op, s.input) }
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
			if s.write {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}
