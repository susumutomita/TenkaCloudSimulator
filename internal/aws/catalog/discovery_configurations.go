package catalog

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
)

type discoveryConfig struct {
	id, kind, name string
	serverCount    int
	applications   []map[string]string
	// What the exercise collector found; empty for a server that was only imported.
	agent, created string
	interfaces     []map[string]string
}

func (c discoveryConfig) document() (map[string]any, error) {
	if c.kind == "APPLICATION" {
		return map[string]any{"application.configurationId": c.id, "application.name": c.name, "application.serverCount": strconv.Itoa(c.serverCount)}, nil
	}
	apps, err := json.Marshal(c.applications)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{"server.configurationId": c.id, "server.hostName": c.name, "server.applications": string(apps), "server.applications.hasMoreValues": "false"}
	if c.agent == "" {
		return doc, nil
	}
	created, err := time.Parse(time.RFC3339, c.created)
	if err != nil {
		return nil, err
	}
	interfaces, err := json.Marshal(c.interfaces)
	if err != nil {
		return nil, err
	}
	doc["server.agentId"], doc["server.timeOfCreation"] = c.agent, created.Format("2006-01-02 15:04:05.0")
	doc["server.networkInterfaceInfo"], doc["server.networkInterfaceInfo.hasMoreValues"] = string(interfaces), "false"
	return doc, nil
}

func importConfigurations(q *request, tx *sql.Tx) ([]discoveryConfig, error) {
	rows, err := tx.QueryContext(q.ctx, `SELECT c.id,c.kind,c.name,(SELECT count(*) FROM aws_ads_members m WHERE m.app=c.id),
	(SELECT json_group_array(json_object('name',a.name,'applicationId',a.id) ORDER BY a.name)
	FROM aws_ads_members m JOIN aws_ads_configurations a ON a.id=m.app WHERE m.server=c.id),
	coalesce(f.agent,''),coalesce(f.created,''),coalesce(f.interfaces,'[]')
	FROM aws_ads_configurations c LEFT JOIN aws_ads_collected f ON f.server=c.id WHERE c.region=? ORDER BY c.id`, q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []discoveryConfig
	for rows.Next() {
		var c discoveryConfig
		var apps, interfaces []byte
		if err := rows.Scan(&c.id, &c.kind, &c.name, &c.serverCount, &apps, &c.agent, &c.created, &interfaces); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(interfaces, &c.interfaces); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(apps, &c.applications); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type discoveryFilter struct {
	key    string
	values []string
}

func newDiscoveryFilter(input map[string]any, kind string) (discoveryFilter, error) {
	var filter discoveryFilter
	if _, sent := input["orderBy"]; sent {
		return filter, invalid("Custom configuration ordering is unsupported.")
	}
	raw, _ := input["filters"].([]any)
	if len(raw) == 0 {
		return filter, nil
	}
	if len(raw) != 1 {
		return filter, invalid("Supply a single configuration filter.")
	}
	f := raw[0].(map[string]any)
	filter.key = f["name"].(string)
	filter.values = migrationValues(f["values"])
	if len(filter.values) == 0 || !slices.Contains([]string{"EQUALS", "EQ"}, f["condition"].(string)) {
		return filter, invalid("Configuration filters require equality and at least one value.")
	}
	allowed := []string{"application.configurationId", "application.name"}
	if kind == "SERVER" {
		allowed = []string{"server.configurationId", "server.hostName", "server.application.configurationId", "server.application.name", "server.agentId"}
	}
	if !slices.Contains(allowed, filter.key) {
		return filter, invalid("Unsupported configuration filter for the selected asset type.")
	}
	return filter, nil
}
func (f discoveryFilter) matches(c discoveryConfig) bool {
	if f.key == "" {
		return true
	}
	switch f.key {
	case "server.application.configurationId", "server.application.name":
		field := "applicationId"
		if strings.HasSuffix(f.key, ".name") {
			field = "name"
		}
		for _, app := range c.applications {
			if slices.Contains(f.values, app[field]) {
				return true
			}
		}
		return false
	case "server.agentId":
		return slices.Contains(f.values, c.agent)
	case "server.configurationId", "application.configurationId":
		return slices.Contains(f.values, c.id)
	default:
		return slices.Contains(f.values, c.name)
	}
}

func discoveryConfigurations(q *request, tx *sql.Tx) (map[string]any, error) {
	configs, err := importConfigurations(q, tx)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "DescribeConfigurations" {
		ids := migrationValues(q.input["configurationIds"])
		if len(ids) == 0 || len(ids) > 100 {
			return nil, invalid("Supply one to 100 configuration IDs of the same asset type.")
		}
		byID := map[string]discoveryConfig{}
		for _, c := range configs {
			byID[c.id] = c
		}
		kind := ""
		docs := make([]any, 0, len(ids))
		for _, id := range ids {
			c, found := byID[id]
			if !found || kind != "" && kind != c.kind {
				return nil, invalid("Every configuration ID must exist and describe the same asset type.")
			}
			kind = c.kind
			doc, err := c.document()
			if err != nil {
				return nil, err
			}
			docs = append(docs, doc)
			delete(byID, id)
		}
		return map[string]any{"configurations": docs}, nil
	}
	kind := q.input["configurationType"].(string)
	if kind != "APPLICATION" && kind != "SERVER" {
		return nil, invalid("Only APPLICATION and SERVER configurations are available.")
	}
	filter, err := newDiscoveryFilter(q.input, kind)
	if err != nil {
		return nil, err
	}
	var items []migrationItem
	for _, c := range configs {
		if kind != c.kind || !filter.matches(c) {
			continue
		}
		doc, err := c.document()
		if err != nil {
			return nil, err
		}
		// AWS documents the network interfaces for DescribeConfigurations only.
		delete(doc, "server.networkInterfaceInfo")
		delete(doc, "server.networkInterfaceInfo.hasMoreValues")
		items = append(items, migrationItem{c.id, doc})
	}
	return migrationPage(q, tx, items, "configurations", 100)
}
