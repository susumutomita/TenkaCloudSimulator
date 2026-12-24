package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A panel shows the samples the local Prometheus workspace stores, and only
// when the user, the workspace's data source, the workspace role and the
// caller's own policy all allow it.
func TestGrafanaPanelShowsStoredPrometheusSamples(t *testing.T) {
	g := &grafanaTest{newHarness(t, grafana, managedPrometheus)}
	g.now = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	const region = "us-east-1"
	metrics := ampWorkspaceID(t, g.harness, region)
	arn := "arn:aws:aps:" + region + ":000000000000:workspace/" + metrics
	roleAllows := true
	g.engine.cfg.GrafanaRole = func(_ context.Context, _ *sql.Tx, role string) (func(string, string) bool, error) {
		return func(action, resource string) bool {
			return roleAllows && role == grafanaRole && action == "aps:QueryMetrics" && resource == arn
		}, nil
	}
	now := g.now.UnixMilli()
	expect(t, g.ampWrite(region, metrics, ampWriteRequest(
		ampTestSeries{[][2]string{{"__name__", "orders"}, {"shop", "a"}}, [][2]float64{{3, float64(now - 120_000)}, {5, float64(now - 60_000)}, {4, float64(now)}}},
		ampTestSeries{[][2]string{{"__name__", "orders"}, {"shop", "b"}}, [][2]float64{{7.5, float64(now)}}})), 200, "")
	shown := g.workspace(region, map[string]any{"workspaceDataSources": []any{"PROMETHEUS"}})
	bare := g.workspace(region, map[string]any{"workspaceDataSources": []any{"CLOUDWATCH"}})
	viewer, stranger := grafanaUser(1)["id"].(string), grafanaUser(2)["id"].(string)
	for _, id := range []string{shown, bare} {
		if problems := g.grant(region, id, grafanaInstruction("ADD", "VIEWER", grafanaUser(1))); len(problems) != 0 {
			t.Fatal(problems)
		}
	}
	at := g.now.Unix()
	panel := func(changes ...string) reply {
		values := url.Values{"workspaceId": {shown}, "userId": {viewer}, "prometheusWorkspaceId": {metrics}, "query": {"orders"},
			"start": {fmt.Sprint(at - 180)}, "end": {fmt.Sprint(at)}, "step": {"60"}}
		for i := 0; i < len(changes); i += 2 {
			values.Set(changes[i], changes[i+1])
		}
		return g.call(region, "GET", grafanaPanelPath+"?"+values.Encode(), nil)
	}
	before := g.snapshot()

	shows := func(r reply, want string) {
		t.Helper()
		expect(t, r, 200, "")
		if got, _ := json.Marshal(r.body["series"]); string(got) != want || r.body["role"] != "VIEWER" {
			t.Fatalf("want %s, got %s", want, r.raw)
		}
	}
	shows(panel(), fmt.Sprintf(`[{"labels":{"__name__":"orders","shop":"a"},"points":[[%d,"3"],[%d,"5"],[%d,"4"]]},{"labels":{"__name__":"orders","shop":"b"},"points":[[%d,"7.5"]]}]`, at-120, at-60, at, at))
	shows(panel("query", "sum(orders)", "start", fmt.Sprint(at)), fmt.Sprintf(`[{"labels":{},"points":[[%d,"11.5"]]}]`, at))
	shows(panel("query", "orders == 100"), "[]") // samples exist, and none is 100

	g.refused("a user without a role", before, panel("userId", stranger), 403, "AccessDeniedException")
	g.refused("a workspace without the data source", before, panel("workspaceId", bare), 400, "ValidationException")
	g.refused("too many points", before, panel("start", fmt.Sprint(at-grafanaPanelPoints*60)), 400, "ValidationException")
	many := make([]ampStored, 1000)
	for i := range many {
		many[i].labels = []ampLabel{{"__name__", "up"}, {"instance", fmt.Sprint(i)}}
	}
	for query, allowed := range map[string]bool{"sum(up)": true, `sum(up{` + strings.Repeat(`instance!~"b",`, 280) + `})`: true,
		`sum({__name__!=""}` + strings.Repeat("+1", 100) + ")": false, `sum(up{instance=~"` + strings.Repeat(".{0,1000}", 450) + `"})`: false} {
		expr, err := ampParse(query)
		if err == nil {
			_, err = ampRange(t.Context(), expr, many, 0, (grafanaPanelPoints-1)*1000, 1000, grafanaPanelSeries)
		}
		if (err == nil) != allowed {
			t.Fatal(query, err)
		}
	}
	g.refused("a constant", before, panel("query", "1"), 400, "ValidationException")
	roleAllows = false
	g.refused("a workspace role without the action", before, panel(), 403, "AccessDeniedException")
	roleAllows = true
	for _, action := range []string{"grafana:DescribeWorkspace", "grafana:ListPermissions", "aps:QueryMetrics"} {
		g.decide(action, "explicitDeny")
		g.refused("a caller without "+action, before, panel(), 403, "AccessDeniedException")
	}
}
