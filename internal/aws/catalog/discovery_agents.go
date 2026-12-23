package catalog

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// The Application Discovery API has no operation that registers an agent: the
// AWS Discovery Agent does it from the host it runs on. The simulator runs no
// agent and no collector, so an agent exists only after the team operator
// reported it through ReportDiscoveryAgent.

const (
	discoveryAgentLimit = 100
	// discoveryTime is the format of the agent's text timestamps. Its fixed
	// width keeps stored values in time order.
	discoveryTime = "2006-01-02T15:04:05Z"
)

// discoveryAgentHealth maps the health of an agent to its GetDiscoverySummary
// counter. RUNNING and BLACKLISTED are absent because no agent of the
// simulator collects data or is deny-listed.
var discoveryAgentHealth = map[string]string{
	"HEALTHY": "healthyAgents", "UNHEALTHY": "unhealthyAgents", "SHUTDOWN": "shutdownAgents", "UNKNOWN": "unknownAgents",
}

// DiscoveryAgentRegistration answers a report with the ID of the host's agent.
type DiscoveryAgentRegistration struct {
	AgentID string `json:"agentId"`
}

// DiscoveryAgentReport is one health report of a synthetic agent.
type DiscoveryAgentReport struct {
	HostName   string `json:"hostName"`
	IPAddress  string `json:"ipAddress"`
	MACAddress string `json:"macAddress"`
	Version    string `json:"version"`
	Health     string `json:"health"`
}

// ReportDiscoveryAgent stores one report of the team operator. The first
// report of a host registers its agent; a later one updates it. A host whose
// agent was deleted is registered again under a new ID, as BatchDeleteAgents
// documents.
func (e *Engine) ReportDiscoveryAgent(ctx context.Context, report DiscoveryAgentReport) (DiscoveryAgentRegistration, error) {
	var agent DiscoveryAgentRegistration
	ip, ipErr := netip.ParseAddr(report.IPAddress)
	mac, macErr := net.ParseMAC(report.MACAddress)
	if ipErr != nil || macErr != nil || !importCell(report.HostName, 255) || !importCell(report.Version, 64) ||
		!slices.Contains([]string{"HEALTHY", "UNHEALTHY", "SHUTDOWN"}, report.Health) {
		return agent, controlRefusal(http.StatusBadRequest, "Supply hostName, ipAddress, macAddress, version and a health of HEALTHY, UNHEALTHY or SHUTDOWN.")
	}
	id, err := migrationID("o-", 9)
	if err != nil {
		return agent, err
	}
	// The documented form is o- and 17 hexadecimal characters.
	err = e.store.db.QueryRowContext(ctx, `INSERT INTO aws_ads_agents(id,region,host,ip,mac,version,health,registered,pinged)
	SELECT ?1,?2,?3,?4,?5,?6,?7,?8,?8 WHERE EXISTS(SELECT 1 FROM aws_ads_agents WHERE region=?2 AND host=?3)
	OR (SELECT count(*) FROM aws_ads_agents WHERE region=?2)<?9
	ON CONFLICT(region,host) DO UPDATE SET ip=excluded.ip,mac=excluded.mac,version=excluded.version,health=excluded.health,pinged=excluded.pinged
	RETURNING id`, id[:19], migrationHomeRegion, report.HostName, ip.String(), mac.String(), report.Version, report.Health,
		e.cfg.Now().UTC().Format(discoveryTime), discoveryAgentLimit).Scan(&agent.AgentID)
	if errors.Is(err, sql.ErrNoRows) {
		return agent, controlRefusal(http.StatusConflict, "The local limit of %d agents was reached.", discoveryAgentLimit)
	}
	return agent, err
}

// discoveryAgents reads every agent as its official AgentInfo. An agent that
// reported nothing for over an hour is UNKNOWN unless it said it shut down
// (https://docs.aws.amazon.com/application-discovery/latest/userguide/sort-data-collectors.html).
// Nothing collects data here, so a start instruction stays START_SCHEDULED and
// a stop instruction leaves the agent STOPPED.
func discoveryAgents(q *request, tx *sql.Tx) ([]map[string]any, error) {
	rows, err := tx.QueryContext(q.ctx, `SELECT id,host,ip,mac,version,registered,pinged,
	CASE WHEN health<>'SHUTDOWN' AND pinged<? THEN 'UNKNOWN' ELSE health END,
	CASE WHEN start_requested THEN 'START_SCHEDULED' ELSE 'STOPPED' END
	FROM aws_ads_agents WHERE region=? ORDER BY id`, q.now().Add(-time.Hour).Format(discoveryTime), q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var agents []map[string]any
	for rows.Next() {
		var id, host, ip, mac, version, registered, pinged, health, collection string
		if err := rows.Scan(&id, &host, &ip, &mac, &version, &registered, &pinged, &health, &collection); err != nil {
			return nil, err
		}
		agents = append(agents, map[string]any{
			"agentId": id, "hostName": host, "version": version, "health": health, "collectionStatus": collection,
			"registeredTime": registered, "lastHealthPingTime": pinged,
			"agentNetworkInfoList": []any{map[string]any{"ipAddress": ip, "macAddress": mac}},
		})
	}
	return agents, rows.Err()
}

func findDiscoveryAgent(agents []map[string]any, id string) map[string]any {
	if i := slices.IndexFunc(agents, func(agent map[string]any) bool { return agent["agentId"] == id }); i >= 0 {
		return agents[i]
	}
	return nil
}

// discoveryAgentFilter is one DescribeAgents filter. The values of a filter
// are alternatives, and NOT_ negates the whole comparison.
type discoveryAgentFilter struct {
	member            string
	values            []string
	contains, negated bool
}

func newDiscoveryAgentFilter(raw any) (discoveryAgentFilter, error) {
	in := raw.(map[string]any)
	comparison, negated := strings.CutPrefix(in["condition"].(string), "NOT_")
	f := discoveryAgentFilter{member: in["name"].(string), values: migrationValues(in["values"]), contains: comparison == "CONTAINS", negated: negated}
	if !f.contains && comparison != "EQUALS" || len(f.values) == 0 ||
		!slices.Contains([]string{"agentId", "hostName", "version", "health", "collectionStatus"}, f.member) {
		return f, invalid("Filter agentId, hostName, version, health or collectionStatus with values and EQUALS, NOT_EQUALS, CONTAINS or NOT_CONTAINS.")
	}
	return f, nil
}

func (f discoveryAgentFilter) matches(agent map[string]any) bool {
	value := agent[f.member].(string)
	return f.negated != slices.ContainsFunc(f.values, func(want string) bool {
		return value == want || f.contains && strings.Contains(value, want)
	})
}

func describeDiscoveryAgents(q *request, tx *sql.Tx) (map[string]any, error) {
	ids := migrationValues(q.input["agentIds"])
	if err := distinctIDs(ids, 0, 100, "agent"); err != nil {
		return nil, err
	}
	agents, err := discoveryAgents(q, tx)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if findDiscoveryAgent(agents, id) == nil {
			return nil, migrationMissing("The agent " + id)
		}
	}
	raw, _ := q.input["filters"].([]any)
	filters := make([]discoveryAgentFilter, len(raw))
	for i := range raw {
		if filters[i], err = newDiscoveryAgentFilter(raw[i]); err != nil {
			return nil, err
		}
	}
	var items []migrationItem
	for _, agent := range agents {
		id := agent["agentId"].(string)
		if (len(ids) == 0 || slices.Contains(ids, id)) &&
			!slices.ContainsFunc(filters, func(f discoveryAgentFilter) bool { return !f.matches(agent) }) {
			items = append(items, migrationItem{id, agent})
		}
	}
	return migrationPage(q, tx, items, "agentsInfo", 100)
}

// instructDiscoveryAgents records a start or stop instruction. As documented,
// an unknown agent is reported in the description and does not fail the call.
func instructDiscoveryAgents(start bool) func(*request, *sql.Tx) (map[string]any, error) {
	return func(q *request, tx *sql.Tx) (map[string]any, error) {
		ids := migrationValues(q.input["agentIds"])
		if err := distinctIDs(ids, 1, 100, "agent"); err != nil {
			return nil, err
		}
		results := make([]any, 0, len(ids))
		for _, id := range ids {
			updated, err := tx.ExecContext(q.ctx, "UPDATE aws_ads_agents SET start_requested=? WHERE region=? AND id=?", start, q.region, id)
			if err != nil {
				return nil, err
			}
			found, err := updated.RowsAffected()
			if err != nil {
				return nil, err
			}
			description := "Succeeded"
			if found == 0 {
				description = "Failed"
			}
			results = append(results, map[string]any{"agentId": id, "operationSucceeded": found == 1, "description": description})
		}
		return map[string]any{"agentsConfigurationStatus": results}, nil
	}
}

func deleteDiscoveryAgents(q *request, tx *sql.Tx) (map[string]any, error) {
	requests := q.input["deleteAgents"].([]any)
	ids := make([]string, len(requests))
	for i, raw := range requests {
		ids[i] = raw.(map[string]any)["agentId"].(string)
	}
	if err := distinctIDs(ids, 1, 50, "agent"); err != nil {
		return nil, err
	}
	agents, err := discoveryAgents(q, tx)
	if err != nil {
		return nil, err
	}
	failures := []any{}
	fail := func(id, code, message string) {
		failures = append(failures, map[string]any{"agentId": id, "errorCode": code, "errorMessage": message})
	}
	for i, id := range ids {
		agent := findDiscoveryAgent(agents, id)
		force, _ := requests[i].(map[string]any)["force"].(bool)
		switch {
		case agent == nil:
			fail(id, "NOT_FOUND", "The agent does not exist.")
		case !force && (agent["health"] == "HEALTHY" || agent["health"] == "UNHEALTHY"):
			fail(id, "AGENT_IN_USE", "Set force to delete an agent that is reporting its health.")
		default:
			if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_ads_agents WHERE region=? AND id=?", q.region, id)); err != nil {
				return nil, err
			}
		}
	}
	return map[string]any{"errors": failures}, nil
}
