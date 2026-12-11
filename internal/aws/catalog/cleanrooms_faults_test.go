package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// crSweep runs one Clean Rooms request after a fresh world on every storage
// operation it performs, failing a different one each time.
func crSweep(t *testing.T, mode faultMode, method string, path func(crWorld) string, body func(crWorld) any) {
	t.Helper()
	sweepFaultsMode(t, mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
		h := newCRHarnessOn(t, db)
		w := h.world(2)
		h.query(w, "SELECT region, SUM(amount) FROM orders GROUP BY region")
		var input any
		if body != nil {
			input = body(w)
		}
		target := path(w)
		return func(context.Context) error {
			r := h.cr(method, target, input)
			if r.status >= 300 {
				return fmt.Errorf("status %d: %s", r.status, r.raw)
			}
			return nil
		}
	})
}

func TestCleanRoomsWritesAreAtomicUnderStorageFaults(t *testing.T) {
	queryBody := func(crWorld) any {
		return map[string]any{"type": "SQL", "sqlParameters": map[string]any{"queryString": "SELECT region, SUM(amount) FROM orders GROUP BY region"}}
	}
	cases := map[string]struct {
		method string
		path   func(crWorld) string
		body   func(crWorld) any
	}{
		"StartProtectedQuery": {"POST", func(w crWorld) string { return "/memberships/" + w.membership + "/protectedQueries" }, queryBody},
		"CreateCollaboration": {"POST", func(crWorld) string { return "/collaborations" }, func(crWorld) any {
			return crCollaborationBody(map[string]any{"accountId": "111122223333", "memberAbilities": []any{}, "displayName": "P"})
		}},
		"DeleteCollaboration": {"DELETE", func(w crWorld) string { return "/collaborations/" + w.collaboration }, nil},
		"UpdateMembership": {"PATCH", func(w crWorld) string { return "/memberships/" + w.membership }, func(crWorld) any {
			return map[string]any{"queryLogStatus": "ENABLED", "jobLogStatus": "ENABLED", "defaultResultConfiguration": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/results-writer",
				"outputConfiguration": map[string]any{"s3": map[string]any{"resultFormat": "CSV", "bucket": "other"}}}}
		}},
		"CreateConfiguredTableAssociation": {"POST", func(w crWorld) string { return "/memberships/" + w.membership + "/configuredTableAssociations" }, func(w crWorld) any {
			return map[string]any{"name": "second", "configuredTableIdentifier": w.table, "roleArn": "arn:aws:iam::000000000000:role/clean-rooms-reader", "tags": map[string]any{"k": "v"}}
		}},
		"DeleteConfiguredTableAssociation": {"DELETE", func(w crWorld) string {
			return "/memberships/" + w.membership + "/configuredTableAssociations/" + w.association
		}, nil},
		"DeleteConfiguredTableAnalysisRule": {"DELETE", func(w crWorld) string { return "/configuredTables/" + w.table + "/analysisRule/AGGREGATION" }, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) { crSweep(t, faultAtomic, tc.method, tc.path, tc.body) })
	}
}

func TestCleanRoomsJoinAndRuleCreationAreAtomicUnderStorageFaults(t *testing.T) {
	for _, step := range []string{"CreateMembership", "CreateConfiguredTableAnalysisRule"} {
		t.Run(step, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := newCRHarnessOn(t, db)
				h.glueTable("customer:string", "region:string", "amount:bigint")
				c := str(crObj(h.ok("POST", "/collaborations", crCollaborationBody())["collaboration"])["id"])
				table := str(crObj(h.ok("POST", "/configuredTables", map[string]any{"name": "orders", "analysisMethod": "DIRECT_QUERY",
					"tableReference": map[string]any{"glue": map[string]any{"databaseName": "sales", "tableName": "orders"}},
					"allowedColumns": []any{"customer", "region", "amount"}})["configuredTable"])["id"])
				return func(context.Context) error {
					var r reply
					if step == "CreateMembership" {
						r = h.cr("POST", "/memberships", map[string]any{"collaborationIdentifier": c, "queryLogStatus": "DISABLED", "tags": map[string]any{"k": "v"}})
					} else {
						r = h.cr("POST", "/configuredTables/"+table+"/analysisRule", crAggregationRule(2))
					}
					if r.status != 200 {
						return fmt.Errorf("status %d: %s", r.status, r.raw)
					}
					return nil
				}
			})
		})
	}
}

func TestCleanRoomsReadsReportStorageFaults(t *testing.T) {
	for name, path := range map[string]func(crWorld) string{
		"GetMembership":                  func(w crWorld) string { return "/memberships/" + w.membership },
		"ListMemberships":                func(crWorld) string { return "/memberships" },
		"ListMembers":                    func(w crWorld) string { return "/collaborations/" + w.collaboration + "/members" },
		"GetConfiguredTableAnalysisRule": func(w crWorld) string { return "/configuredTables/" + w.table + "/analysisRule/AGGREGATION" },
		"GetConfiguredTableAssociation": func(w crWorld) string {
			return "/memberships/" + w.membership + "/configuredTableAssociations/" + w.association
		},
		"ListConfiguredTableAssociations": func(w crWorld) string { return "/memberships/" + w.membership + "/configuredTableAssociations" },
		"ListProtectedQueries":            func(w crWorld) string { return "/memberships/" + w.membership + "/protectedQueries" },
	} {
		t.Run(name, func(t *testing.T) { crSweep(t, faultReported, "GET", path, nil) })
	}
}
