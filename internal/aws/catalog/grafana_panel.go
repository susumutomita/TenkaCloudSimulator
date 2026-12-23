package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
)

// grafanaPanelPath draws one panel: a PromQL expression over a time range,
// answered from the samples the local Amazon Managed Service for Prometheus
// stores. It is a control of this simulator, not the Grafana HTTP API: no
// dashboard or data source object exists and nothing is stored.
// GET /_grafana/panel?workspaceId=&userId=&prometheusWorkspaceId=&query=&start=&end=&step=
// The request names the IAM Identity Center user because AWS takes it from
// the sign-in to the workspace URL, and the simulator has neither.
const grafanaPanelPath = "/_grafana/panel"

const (
	// grafanaPanelPoints bounds the evaluations of one panel.
	grafanaPanelPoints = 300
	// grafanaPanelSeries is how many lines one panel can show and still be read.
	grafanaPanelSeries = 8
	// grafanaPanelWork bounds the ampWork of all points of a panel, about
	// three seconds of one core.
	grafanaPanelWork = 10_000_000
)

const grafanaPanelNotice = "Evaluated by this simulator from the samples stored in its local Amazon Managed Service for Prometheus workspace. No Grafana server, dashboard or Grafana HTTP API took part, and the named user did not sign in."

var (
	grafanaWorkspaceID    = regexp.MustCompile(`^g-[0-9a-f]{10}$`)
	grafanaPrometheusID   = regexp.MustCompile(`^ws-[0-9a-zA-Z-]{1,61}$`)
	grafanaPanelParameter = []string{"workspaceId", "userId", "prometheusWorkspaceId", "query", "start", "end", "step"}
)

type grafanaSeries struct {
	Labels map[string]string `json:"labels"`
	// Points holds [Unix seconds, value] as the Prometheus API writes them. A
	// step without a sample in the lookback window has no point.
	Points [][2]any `json:"points"`
	key    string
}

type grafanaPanel struct {
	WorkspaceID  string          `json:"workspaceId"`
	UserID       string          `json:"userId"`
	Role         string          `json:"role"`
	DataSource   string          `json:"dataSource"`
	PrometheusID string          `json:"prometheusWorkspaceId"`
	Query        string          `json:"query"`
	Start        json.Number     `json:"start"`
	End          json.Number     `json:"end"`
	Step         int64           `json:"step"`
	Series       []grafanaSeries `json:"series"`
	Notice       string          `json:"notice"`
}

// serveGrafanaPanel answers grafanaPanelPath behind the local token perimeter.
// Nothing is written.
func (e *Engine) serveGrafanaPanel(w http.ResponseWriter, r *http.Request) bool {
	bindings := e.bySigning["grafana"]
	if len(bindings) == 0 || r.URL.Path != grafanaPanelPath || restService(r) != "grafana" || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	b := bindings[0]
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, b.model, "ValidationException", http.StatusMethodNotAllowed, "Use GET.")
		return true
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	q := &request{e: e, b: b, op: b.ops["DescribeWorkspace"], principal: principal, ctx: r.Context(), header: r.Header, w: w}
	var panel grafanaPanel
	var err error
	if q.region, err = e.region(r, b); err == nil {
		panel, err = q.grafanaPanel(r.URL.RawQuery)
	}
	if err != nil {
		e.fail(w, b, q.op, err)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(panel)
	return true
}

// grafanaPanel applies, in order, what stands between a user and the data:
// the user's role in the workspace, the workspace's data source, and the
// workspace role that queries it. The user is named and not authenticated, so
// the caller's own policy must also allow everything the answer discloses.
func (q *request) grafanaPanel(raw string) (grafanaPanel, error) {
	panel := grafanaPanel{DataSource: "PROMETHEUS", Notice: grafanaPanelNotice}
	in, err := url.ParseQuery(raw)
	valid := err == nil && len(in) == len(grafanaPanelParameter)
	for _, name := range grafanaPanelParameter {
		valid = valid && len(in[name]) == 1
	}
	if !valid {
		return panel, invalid("Send workspaceId, userId, prometheusWorkspaceId, query, start, end and step, each exactly once.")
	}
	panel.WorkspaceID, panel.UserID, panel.PrometheusID, panel.Query = in.Get("workspaceId"), in.Get("userId"), in.Get("prometheusWorkspaceId"), in.Get("query")
	if !grafanaWorkspaceID.MatchString(panel.WorkspaceID) || !grafanaUserID.MatchString(panel.UserID) || !grafanaPrometheusID.MatchString(panel.PrometheusID) {
		return panel, invalid("workspaceId must look like g-0123456789, userId like an IAM Identity Center user ID, and prometheusWorkspaceId like ws- and the ID of an Amazon Managed Service for Prometheus workspace.")
	}
	start, startErr := ampParseTime(in.Get("start"))
	end, endErr := ampParseTime(in.Get("end"))
	step, stepErr := strconv.ParseInt(in.Get("step"), 10, 32)
	if startErr != nil || endErr != nil || stepErr != nil || step < 1 || start > end || (end-start)/(step*1000) >= grafanaPanelPoints {
		return panel, invalid("start and end must be Unix seconds or RFC 3339 in that order, and step whole seconds that give at most %d points.", grafanaPanelPoints)
	}
	panel.Start, panel.End, panel.Step = ampSeconds(start), ampSeconds(end), step

	q.input = map[string]any{"workspaceId": panel.WorkspaceID}
	workspace := q.grafanaARN()
	prometheus := "arn:aws:aps:" + q.region + ":" + q.e.cfg.Account + ":workspace/" + panel.PrometheusID
	for _, need := range [][2]string{{"grafana:DescribeWorkspace", workspace}, {"grafana:ListPermissions", workspace}, {"aps:QueryMetrics", prometheus}} {
		if err := q.authorizeAction(need[0], need[1]); err != nil {
			return panel, err
		}
	}
	expr, err := ampParse(panel.Query)
	if err != nil {
		return panel, grafanaQueryFailure(err)
	}
	samples, err := q.grafanaSamples(&panel, workspace, prometheus, start-ampLookback.Milliseconds(), end)
	if err != nil {
		return panel, err
	}
	panel.Series, err = grafanaEvaluate(q.ctx, expr, samples, start, end, step*1000)
	return panel, grafanaQueryFailure(err)
}

// grafanaSamples checks the grants and reads the samples in (from, to]. One
// read transaction sees them together, and it ends here: the store has a
// single connection, which no evaluation may hold.
func (q *request) grafanaSamples(panel *grafanaPanel, workspace, prometheus string, from, to int64) ([]ampStored, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	stored, err := grafanaFind(tx, workspace)
	if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(q.ctx, "SELECT role FROM aws_grafana_permissions WHERE workspace_arn=? AND user_type='SSO_USER' AND user_id=?", workspace, panel.UserID).Scan(&panel.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "denied", message: "The user has no role of its own in this workspace; membership in a group is not known here."}
	}
	if err != nil {
		return nil, err
	}
	if sources, _ := stored.Document["dataSources"].([]any); !slices.Contains(sources, any(panel.DataSource)) {
		return nil, invalid("The workspace has no PROMETHEUS data source; add it to workspaceDataSources.")
	}
	if q.e.cfg.GrafanaRole == nil {
		return nil, errors.New("no IAM composition for Grafana workspace roles")
	}
	role, _ := stored.Document["workspaceRoleArn"].(string)
	allows, err := q.e.cfg.GrafanaRole(q.ctx, tx, role)
	if err != nil {
		return nil, err
	}
	if !allows("aps:QueryMetrics", prometheus) {
		return nil, &fault{kind: "denied", message: "The policy of the workspace role does not allow aps:QueryMetrics on the Prometheus workspace."}
	}
	if _, err := ampWorkspaceRead(tx, prometheus); err != nil {
		return nil, grafanaQueryFailure(err)
	}
	return ampLoad(tx, prometheus, from, to, q.now().UnixMilli())
}

// grafanaEvaluate runs the instant query of the Prometheus workspace at every
// step of the range and joins the results that share a label set.
func grafanaEvaluate(ctx context.Context, expr ampExpr, samples []ampStored, start, end, step int64) ([]grafanaSeries, error) {
	selected, err := ampSelect(ctx, expr, samples)
	if err != nil {
		return nil, err
	}
	if work, _, _ := ampWork(expr, selected); work > grafanaPanelWork/int((end-start)/step+1) {
		return nil, invalid("query: evaluating it over this many series and points is more work than the simulator does for one panel; use fewer points or operators, or narrower matchers.")
	}
	series, index := []grafanaSeries{}, map[string]int{}
	for at := start; at <= end; at += step {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := ampEval(expr, selected, at)
		if err != nil {
			return nil, err
		}
		if value.scalar {
			return nil, invalid("query: select at least one series; a constant shows no stored data.")
		}
		for _, sample := range value.vector {
			key := ampEncodeLabels(sample.labels)
			i, known := index[key]
			if !known {
				if len(series) == grafanaPanelSeries {
					return nil, invalid("query: the result has more than %d series; aggregate it or use narrower matchers.", grafanaPanelSeries)
				}
				i = len(series)
				index[key] = i
				series = append(series, grafanaSeries{Labels: ampLabelMap(sample.labels), key: key})
			}
			series[i].Points = append(series[i].Points, [2]any{ampSeconds(at), ampFormat(sample.value)})
		}
	}
	sort.Slice(series, func(i, j int) bool { return series[i].key < series[j].key })
	return series, nil
}

// grafanaQueryFailure reports a refusal of the Prometheus evaluator as an
// error of this path and keeps every other error.
func grafanaQueryFailure(err error) error {
	var refusal *ampError
	if !errors.As(err, &refusal) {
		return err
	}
	if refusal.kind == "not_found" {
		return &fault{kind: "notfound", message: "The Prometheus workspace does not exist in this Region."}
	}
	return invalid("query: %s", refusal.message)
}
