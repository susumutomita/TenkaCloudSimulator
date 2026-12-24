package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// DiscoveryExportPath is the local address of the stored export archives. It
// stands in for the bucket managed by AWS that the download URL names.
const DiscoveryExportPath = "/_simulator/v1/discovery/exports/"

// discoveryTaskLimit is the number of latest tasks kept per kind.
const discoveryTaskLimit = 32

// storeDiscoveryTask records a task that ran in this transaction and drops the
// oldest one of its kind beyond the limit. The document holds the official
// members, so a task is described exactly as it ended.
func storeDiscoveryTask(q *request, tx *sql.Tx, kind, id string, doc map[string]any, archive []byte) error {
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_ads_tasks(id,region,kind,doc,archive) VALUES(?,?,?,?,?)", id, q.region, kind, string(data), archive)); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, `DELETE FROM aws_ads_tasks WHERE region=?1 AND kind=?2 AND seq NOT IN
	(SELECT seq FROM aws_ads_tasks WHERE region=?1 AND kind=?2 ORDER BY seq DESC LIMIT ?3)`, q.region, kind, discoveryTaskLimit)
	return err
}

// discoveryArchive writes the inventory as the CSV files of an AWS server
// export that the stored configurations can fill. AWS documents the file names
// (https://docs.aws.amazon.com/application-discovery/latest/userguide/export-server-data.html)
// but no columns, so the columns are the documented configuration fields.
func discoveryArchive(account string, configs []discoveryConfig) ([]byte, error) {
	servers := [][]string{{"server.configurationId", "server.hostName"}}
	applications := [][]string{{"application.configurationId", "application.name", "application.serverCount"}}
	members := [][]string{{"application.configurationId", "server.configurationId"}}
	interfaces := [][]string{{"server.configurationId", "server.networkInterfaceInfo.ipAddress"}}
	for _, c := range configs {
		if c.kind == "APPLICATION" {
			applications = append(applications, []string{c.id, c.name, strconv.Itoa(c.serverCount)})
			continue
		}
		servers = append(servers, []string{c.id, c.name})
		for _, app := range c.applications {
			members = append(members, []string{app["applicationId"], c.id})
		}
		for _, network := range c.interfaces {
			interfaces = append(interfaces, []string{c.id, network["ipAddress"]})
		}
	}
	var out bytes.Buffer
	archive := zip.NewWriter(&out)
	for _, file := range []struct {
		name string
		rows [][]string
	}{{"Server", servers}, {"Application", applications}, {"ApplicationResourceAssociation", members}, {"NetworkInterface", interfaces}} {
		if file.name == "NetworkInterface" && len(file.rows) == 1 {
			continue // Only the exercise collector learns addresses.
		}
		entry, err := archive.Create(account + "_" + file.name + ".csv")
		if err != nil {
			return nil, err
		}
		if err := csv.NewWriter(entry).WriteAll(file.rows); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func startDiscoveryExport(q *request, tx *sql.Tx) (map[string]any, error) {
	for _, member := range []string{"filters", "startTime", "endTime", "preferences"} {
		if _, sent := q.input[member]; sent {
			return nil, invalid("%s selects detailed agent data (processes, connections and performance) or EC2 recommendations, which the simulator does not have.", member)
		}
	}
	configs, err := importConfigurations(q, tx)
	if err != nil {
		return nil, err
	}
	archive, err := discoveryArchive(q.e.cfg.Account, configs)
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	id = "export-" + id
	return map[string]any{"exportId": id}, storeDiscoveryTask(q, tx, "EXPORT", id, map[string]any{
		"exportId": id, "exportStatus": "SUCCEEDED", "exportRequestTime": q.now().Format(time.RFC3339Nano),
		"statusMessage": "The export ran and its ZIP archive is at the download URL. Send this simulator's access token to fetch it.",
	}, archive)
}

// localURL addresses a path of this simulator through the listener that
// accepted the request, never through a client header.
func (q *request) localURL(path string) string {
	addr, ok := q.ctx.Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return path
	}
	if q.tls {
		return "https://" + addr.String() + path
	}
	return "http://" + addr.String() + path
}

func describeDiscoveryExports(q *request, tx *sql.Tx) (map[string]any, error) {
	if _, sent := q.input["filters"]; sent {
		return nil, invalid("filters selects exports of detailed agent data, which the simulator does not have.")
	}
	ids := migrationValues(q.input["exportIds"])
	if err := distinctIDs(ids, 0, 100, "export"); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT printf('%020d',seq),id,doc FROM aws_ads_tasks WHERE region=? AND kind='EXPORT'", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := map[string]migrationItem{}
	for rows.Next() {
		var key, id string
		var data []byte
		if err := rows.Scan(&key, &id, &data); err != nil {
			return nil, err
		}
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			return nil, err
		}
		doc["configurationsDownloadUrl"] = q.localURL(DiscoveryExportPath + id + ".zip")
		stored[id] = migrationItem{key, doc}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var items []migrationItem
	for _, id := range ids {
		item, found := stored[id]
		if !found {
			return nil, migrationMissing("The export " + id)
		}
		items = append(items, item)
	}
	if len(ids) == 0 {
		for _, item := range stored {
			items = append(items, item)
		}
	}
	return migrationPage(q, tx, items, "exportsInfo", 100)
}

// DiscoveryExport returns the ZIP archive of one export to a principal that may
// read its download URL with DescribeExportTasks.
func (e *Engine) DiscoveryExport(ctx context.Context, principal, id string) ([]byte, error) {
	decision, err := e.cfg.Authorize(ctx, principal, "discovery:DescribeExportTasks", "*")
	if err != nil {
		return nil, err
	}
	if decision != "allowed" {
		return nil, core.Fail("AccessDeniedException", "The export needs discovery:DescribeExportTasks.")
	}
	var archive []byte
	err = e.store.db.QueryRowContext(ctx, "SELECT archive FROM aws_ads_tasks WHERE kind='EXPORT' AND id=?", id).Scan(&archive)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.Fail("NotFoundException", "The export does not exist.")
	}
	return archive, err
}

func startDiscoveryDeletion(q *request, tx *sql.Tx) (map[string]any, error) {
	ids := migrationValues(q.input["configurationIds"])
	if len(ids) > 200 {
		return nil, Failure("LimitExceededException", "The limit of 200 configuration IDs per request has been exceeded.")
	}
	if err := distinctIDs(ids, 1, 200, "configuration"); err != nil {
		return nil, err
	}
	started := q.now().Format(time.RFC3339Nano)
	deleted, failed := []any{}, []any{}
	for _, id := range ids {
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ads_configurations WHERE region=? AND kind='SERVER' AND id=?", q.region, id)
		if err != nil {
			return nil, err
		}
		found, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if found == 1 {
			deleted = append(deleted, id)
		} else {
			failed = append(failed, map[string]any{"configurationId": id, "errorStatusCode": http.StatusNotFound, "errorMessage": "No server has this configuration ID."})
		}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"taskId": id}, storeDiscoveryTask(q, tx, "DELETE", id, map[string]any{
		"taskId": id, "status": "COMPLETED", "startTime": started, "endTime": q.now().Format(time.RFC3339Nano),
		"configurationType": q.input["configurationType"], "requestedConfigurations": ids,
		"deletedConfigurations": deleted, "failedConfigurations": failed, "deletionWarnings": []any{},
	}, nil)
}

func describeDiscoveryDeletion(q *request, tx *sql.Tx) (map[string]any, error) {
	var data []byte
	err := tx.QueryRowContext(q.ctx, "SELECT doc FROM aws_ads_tasks WHERE region=? AND kind='DELETE' AND id=?", q.region, q.input["taskId"]).Scan(&data)
	if err != nil {
		return nil, migrationRequired(err, "The deletion task")
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return map[string]any{"task": doc}, nil
}

// discoverySummary counts the stored inventory and agents. Every counter of
// the official shape starts at zero, which is the true count of the connectors,
// AWS collectors and tags that cannot exist here.
func discoverySummary(q *request, tx *sql.Tx) (map[string]any, error) {
	out := map[string]any{"serversMappedtoTags": 0}
	for name, member := range q.b.model.shape(q.official.Output).Members {
		if shape := q.b.model.shape(member.Shape); shape.Type == "structure" {
			counters := map[string]any{}
			for counter := range shape.Members {
				counters[counter] = 0
			}
			out[name] = counters
		}
	}
	var servers, applications, mapped int
	if err := tx.QueryRowContext(q.ctx, `SELECT count(*) FILTER(WHERE kind='SERVER'),count(*) FILTER(WHERE kind='APPLICATION'),
	count(*) FILTER(WHERE EXISTS(SELECT 1 FROM aws_ads_members m WHERE m.server=c.id))
	FROM aws_ads_configurations c WHERE region=?`, q.region).Scan(&servers, &applications, &mapped); err != nil {
		return nil, err
	}
	out["servers"], out["applications"], out["serversMappedToApplications"] = servers, applications, mapped
	agents, err := discoveryAgents(q, tx)
	if err != nil {
		return nil, err
	}
	summary := out["agentSummary"].(map[string]any)
	summary["totalAgents"] = len(agents)
	for _, agent := range agents {
		counter := discoveryAgentHealth[agent["health"].(string)]
		summary[counter] = summary[counter].(int) + 1
	}
	return out, nil
}
