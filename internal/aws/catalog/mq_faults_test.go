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

// Every Amazon MQ operation is rerun once per storage operation with that
// operation failing: each failure must be reported, writes must leave every
// table unchanged and a fault-free retry must succeed.
func TestMQEveryOperationReportsStorageFaults(t *testing.T) {
	type step struct {
		name, method string
		path         func(c, b, arn string) string
		body         func(c string) any
		write        bool
	}
	user := map[string]any{"password": "fault-password-1", "groups": []string{"ops"}}
	steps := []step{
		{"DescribeBroker", "GET", func(_, b, _ string) string { return "/v1/brokers/" + b }, nil, false},
		{"ListBrokers", "GET", func(_, _, _ string) string { return "/v1/brokers" }, nil, false},
		{"DescribeConfiguration", "GET", func(c, _, _ string) string { return "/v1/configurations/" + c }, nil, false},
		{"ListConfigurations", "GET", func(_, _, _ string) string { return "/v1/configurations" }, nil, false},
		{"ListConfigurationRevisions", "GET", func(c, _, _ string) string { return "/v1/configurations/" + c + "/revisions" }, nil, false},
		{"DescribeConfigurationRevision", "GET", func(c, _, _ string) string { return "/v1/configurations/" + c + "/revisions/2" }, nil, false},
		{"DescribeUser", "GET", func(_, b, _ string) string { return "/v1/brokers/" + b + "/users/alice1" }, nil, false},
		{"ListUsers", "GET", func(_, b, _ string) string { return "/v1/brokers/" + b + "/users" }, nil, false},
		{"ListTags", "GET", func(_, _, arn string) string { return "/v1/tags/" + arn }, nil, false},
		{"CreateConfiguration", "POST", func(_, _, _ string) string { return "/v1/configurations" }, func(string) any { return map[string]any{"name": "n2", "engineType": "ACTIVEMQ"} }, true},
		{"UpdateConfiguration", "PUT", func(c, _, _ string) string { return "/v1/configurations/" + c }, func(string) any { return map[string]any{"data": mqXML("<a/>")} }, true},
		{"UpdateBroker", "PUT", func(_, b, _ string) string { return "/v1/brokers/" + b }, func(c string) any {
			return map[string]any{"engineVersion": "5.17.7", "configuration": map[string]any{"id": c, "revision": 2}}
		}, true},
		{"RebootBroker", "POST", func(_, b, _ string) string { return "/v1/brokers/" + b + "/reboot" }, nil, true},
		{"DeleteBroker", "DELETE", func(_, b, _ string) string { return "/v1/brokers/" + b }, nil, true},
		{"CreateUser", "POST", func(_, b, _ string) string { return "/v1/brokers/" + b + "/users/bob" }, func(string) any { return user }, true},
		{"UpdateUser", "PUT", func(_, b, _ string) string { return "/v1/brokers/" + b + "/users/alice1" }, func(string) any { return map[string]any{"consoleAccess": true} }, true},
		{"DeleteUser", "DELETE", func(_, b, _ string) string { return "/v1/brokers/" + b + "/users/alice1" }, nil, true},
		{"CreateTags", "POST", func(_, _, arn string) string { return "/v1/tags/" + arn }, func(string) any { return map[string]any{"tags": map[string]any{"k": "v"}} }, true},
		{"DeleteTags", "DELETE", func(_, _, arn string) string { return "/v1/tags/" + arn + "?tagKeys=team" }, nil, true},
		{"DeleteConfiguration", "DELETE", func(_, _, _ string) string { return "/v1/configurations/c-spare" }, nil, true},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{amazonMQ})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, method, path string, body any) (map[string]any, error) {
					var data []byte
					if body != nil {
						data, _ = json.Marshal(body)
					}
					req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
					sign(req, "mq", "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					var out map[string]any
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					if w.Code >= 400 {
						return nil, errors.New(w.Body.String())
					}
					return out, nil
				}
				must := func(out map[string]any, err error) map[string]any {
					if err != nil {
						t.Fatal(err)
					}
					return out
				}
				bg := context.Background()
				c := must(send(bg, "POST", "/v1/configurations", map[string]any{"name": "c", "engineType": "ACTIVEMQ"}))["id"].(string)
				must(send(bg, "PUT", "/v1/configurations/"+c, map[string]any{"data": mqXML("")}))
				if _, err := db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
				('mq','us-east-1','configuration','','c-spare','spare','arn:aws:mq:us-east-1:000000000000:configuration:c-spare','{"Id":"c-spare","Name":"spare","Arn":"arn:aws:mq:us-east-1:000000000000:configuration:c-spare","Created":"2026-11-01T00:00:00Z","EngineType":"ACTIVEMQ","AuthenticationStrategy":"SIMPLE","LatestRevision":{"Created":"2026-11-01T00:00:00Z","Revision":1}}','{}',90,1)`); err != nil {
					t.Fatal(err)
				}
				input := mqBrokerInput("faulty", map[string]any{"tags": map[string]any{"team": "a"}, "configuration": map[string]any{"id": c}})
				created := must(send(bg, "POST", "/v1/brokers", input))
				b, arn := created["brokerId"].(string), created["brokerArn"].(string)
				now = now.Add(time.Hour)
				return func(ctx context.Context) error {
					var body any
					if s.body != nil {
						body = s.body(c)
					}
					_, err := send(ctx, s.method, s.path(c, b, arn), body)
					return err
				}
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
