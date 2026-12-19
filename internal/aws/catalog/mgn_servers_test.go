package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// mgnLab is a harness with a policy snapshot and an in-memory S3 source.
type mgnLab struct {
	*harness
	objects map[string]string
	reads   []string
}

func newMGNLab(t *testing.T) *mgnLab {
	t.Helper()
	l := &mgnLab{harness: newHarness(t, applicationMigration), objects: map[string]string{}}
	l.engine.cfg.AuthorizeSnapshot = func(ctx context.Context, principal string) (func(string, string) string, error) {
		return func(action, resource string) string {
			decision, _ := l.policy.authorize(ctx, principal, action, resource)
			return decision
		}, nil
	}
	l.engine.cfg.DiscoveryImportObject = func(_ context.Context, _ *sql.Tx, region, bucket, key string, limit int) ([]byte, error) {
		l.reads = append(l.reads, region+"/"+bucket+"/"+key)
		data, ok := l.objects[region+"/"+bucket+"/"+key]
		if !ok || len(data) > limit {
			return nil, sql.ErrNoRows
		}
		return []byte(data), nil
	}
	return l
}

func (l *mgnLab) call(op string, input map[string]any) reply {
	l.t.Helper()
	return l.rest("mgn", "POST", "/"+op, input)
}

func (l *mgnLab) put(key, data string) { l.objects["us-east-1/inventory/"+key] = data }

func (l *mgnLab) importFile(key string) reply {
	l.t.Helper()
	return l.call("StartImport", map[string]any{"s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": key}})
}

func (l *mgnLab) servers(filters map[string]any) []map[string]any {
	l.t.Helper()
	r := l.call("DescribeSourceServers", map[string]any{"filters": filters})
	expect(l.t, r, 200, "")
	out := []map[string]any{}
	for _, item := range r.body["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func (l *mgnLab) serverID(provided string) string {
	l.t.Helper()
	for _, s := range l.servers(map[string]any{}) {
		if strings.EqualFold(str(s["userProvidedID"]), provided) {
			return str(s["sourceServerID"])
		}
	}
	l.t.Fatalf("no source server %s", provided)
	return ""
}

func (l *mgnLab) count(kind string) int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='mgn' AND kind=?", kind).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

func mgnNumber(v any) int64 {
	n, _ := v.(json.Number).Int64()
	return n
}

const mgnInventory = "mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework,mgn:server:tag:team,mgn:app:name,mgn:app:description,mgn:wave:name,mgn:launch:boot-mode,mgn:launch:operating-system-licensing,mgn:launch:start-instance,mgn:replication:bandwidth-throttling,mgn:replication:security-group-id:0,mgn:replication:security-group-id:1,mgn:replication:staging-area-tag:cost,mgn:replication:ebs-encryption\n" +
	"web-1,web-1.corp.example,blue,shop,storefront,wave one,UEFI,BYOL,false,100,sg-0123456789abcdef0,sg-0123456789abcdef1,mig,DEFAULT\n" +
	"WEB-2,web-2.corp.example,blue,shop,,wave one,,LI,true,,,,,\n"

func TestMGNImportCreatesServersApplicationsAndWaves(t *testing.T) {
	l := newMGNLab(t)
	l.put("servers.csv", mgnInventory)
	r := l.importFile("servers.csv")
	expect(t, r, 202, "")
	task := r.body["importTask"].(map[string]any)
	importID := str(task["importID"])
	summary := task["summary"].(map[string]any)
	if task["status"] != "SUCCEEDED" || !strings.HasPrefix(importID, "import-") || len(importID) != 24 || mgnNumber(task["progressPercentage"]) != 100 ||
		mgnNumber(summary["servers"].(map[string]any)["createdCount"]) != 2 || mgnNumber(summary["applications"].(map[string]any)["createdCount"]) != 1 ||
		mgnNumber(summary["applications"].(map[string]any)["modifiedCount"]) != 1 || mgnNumber(summary["waves"].(map[string]any)["createdCount"]) != 1 {
		t.Fatalf("import %v", task)
	}
	if src := task["s3BucketSource"].(map[string]any); src["s3Bucket"] != "inventory" || src["s3Key"] != "servers.csv" || src["s3BucketOwner"] != "000000000000" {
		t.Fatalf("source %v", src)
	}
	servers := l.servers(map[string]any{})
	if len(servers) != 2 {
		t.Fatalf("servers %v", servers)
	}
	one := servers[0]
	life := one["lifeCycle"].(map[string]any)
	if one["userProvidedID"] != "web-1" || one["fqdnForActionFramework"] != "web-1.corp.example" || one["replicationType"] != "AGENT_BASED" || one["isArchived"] != false ||
		life["state"] != "PENDING_INSTALLATION" || life["addedToServiceDateTime"] != "2026-11-06T12:00:00.000Z" || one["tags"].(map[string]any)["team"] != "blue" ||
		one["arn"] != "arn:aws:mgn:us-east-1:000000000000:source-server/"+str(one["sourceServerID"]) {
		t.Fatalf("server %v", one)
	}
	apps := l.call("ListApplications", map[string]any{})
	app := apps.body["items"].([]any)[0].(map[string]any)
	waves := l.call("ListWaves", map[string]any{})
	wave := waves.body["items"].([]any)[0].(map[string]any)
	if app["name"] != "shop" || app["description"] != "storefront" || app["waveID"] != wave["waveID"] || wave["name"] != "wave one" || one["applicationID"] != app["applicationID"] || servers[1]["applicationID"] != app["applicationID"] {
		t.Fatalf("app %v wave %v", app, wave)
	}
	launch := l.call("GetLaunchConfiguration", map[string]any{"sourceServerID": one["sourceServerID"]})
	expect(t, launch, 200, "")
	if launch.body["bootMode"] != "UEFI" || launch.body["licensing"].(map[string]any)["osByol"] != true || launch.body["launchDisposition"] != "STOPPED" || launch.body["sourceServerID"] != one["sourceServerID"] {
		t.Fatalf("launch %v", launch.body)
	}
	second := l.call("GetLaunchConfiguration", map[string]any{"sourceServerID": servers[1]["sourceServerID"]})
	if second.body["licensing"].(map[string]any)["osByol"] != false || second.body["launchDisposition"] != "STARTED" || second.body["bootMode"] != nil {
		t.Fatalf("second launch %v", second.body)
	}
	replication := l.call("GetReplicationConfiguration", map[string]any{"sourceServerID": one["sourceServerID"]})
	if mgnNumber(replication.body["bandwidthThrottling"]) != 100 || fmt.Sprint(replication.body["replicationServersSecurityGroupsIDs"]) != "[sg-0123456789abcdef0 sg-0123456789abcdef1]" ||
		replication.body["stagingAreaTags"].(map[string]any)["cost"] != "mig" || replication.body["ebsEncryption"] != "DEFAULT" {
		t.Fatalf("replication %v", replication.body)
	}

	// A second import finds the server by user-provided ID in any letter case
	// and the application and wave by name, so it modifies instead of creating.
	l.put("again.csv", "mgn:server:user-provided-id,mgn:server:tag:team,mgn:app:name,mgn:launch:copy-private-ip\nweb-2,green,shop,true\n")
	again := l.importFile("again.csv")
	expect(t, again, 202, "")
	sum := again.body["importTask"].(map[string]any)["summary"].(map[string]any)
	if mgnNumber(sum["servers"].(map[string]any)["modifiedCount"]) != 1 || mgnNumber(sum["servers"].(map[string]any)["createdCount"]) != 0 || l.count("sourceServer") != 2 {
		t.Fatalf("again %v", sum)
	}
	if got := l.servers(map[string]any{"sourceServerIDs": []any{servers[1]["sourceServerID"]}}); len(got) != 1 || got[0]["tags"].(map[string]any)["team"] != "green" || got[0]["userProvidedID"] != "WEB-2" {
		t.Fatalf("modified %v", got)
	}

	// Filters and pages.
	if got := l.servers(map[string]any{"applicationIDs": []any{app["applicationID"]}, "lifeCycleStates": []any{"PENDING_INSTALLATION"}, "replicationTypes": []any{"AGENT_BASED"}, "isArchived": false}); len(got) != 2 {
		t.Fatalf("filtered %v", got)
	}
	if got := l.servers(map[string]any{"lifeCycleStates": []any{"DISCONNECTED"}}); len(got) != 0 {
		t.Fatalf("disconnected %v", got)
	}
	page := l.call("DescribeSourceServers", map[string]any{"maxResults": 1})
	if len(page.body["items"].([]any)) != 1 || page.body["nextToken"] == nil {
		t.Fatalf("page %v", page.body)
	}
	rest := l.call("DescribeSourceServers", map[string]any{"maxResults": 1, "nextToken": page.body["nextToken"]})
	if len(rest.body["items"].([]any)) != 1 || rest.body["nextToken"] != nil || rest.body["items"].([]any)[0].(map[string]any)["sourceServerID"] != servers[1]["sourceServerID"] {
		t.Fatalf("rest %v", rest.body)
	}
	expect(t, l.call("DescribeSourceServers", map[string]any{"nextToken": strings.Repeat("0", 32)}), 400, "ValidationException")
	expect(t, l.call("DescribeSourceServers", map[string]any{"filters": map[string]any{"sourceServerIDs": []any{"s-x"}}}), 400, "ValidationException")
	imports := l.call("ListImports", map[string]any{"maxResults": 1})
	if len(imports.body["items"].([]any)) != 1 || imports.body["nextToken"] == nil {
		t.Fatalf("imports %v", imports.body)
	}
	expect(t, l.call("ListImports", map[string]any{"nextToken": strings.Repeat("f", 32)}), 400, "ValidationException")
	if got := l.call("ListImports", map[string]any{"filters": map[string]any{"importIDs": []any{importID}}}); len(got.body["items"].([]any)) != 1 {
		t.Fatalf("filtered imports %v", got.body)
	}
	expect(t, l.call("ListImports", map[string]any{"filters": map[string]any{"importIDs": []any{"import-x"}}}), 400, "ValidationException")
}

func TestMGNImportRowErrorsLeaveOtherRows(t *testing.T) {
	l := newMGNLab(t)
	rows := []string{
		"mgn:server:user-provided-id,mgn:app:name,mgn:wave:name,mgn:server:platform,mgn:launch:boot-mode,mgn:server:tag:aws:owner,mgn:account-id,mgn:region,mgn:replication:ebs-encryption,mgn:replication:security-group-id:1,mgn:app:id",
		"good,,,,,,,,,,",                    // row 2: applied
		",,,Linux,,,,,,,",                   // row 3: unsupported column
		"bad-boot,,,,FAST,,,,,,",            // row 4: bad enum
		"reserved,,,,,yes,,,,,",             // row 5: reserved tag key
		"other,,,,,,111111111111,,,,",       // row 6: other account
		"west,,,,,,,us-west-2,,,",           // row 7: other Region
		"wave-only,,w1,,,,,,,,",             // row 8: server and wave without application
		"custom,,,,,,,,CUSTOM,,",            // row 9: CUSTOM without key
		"gap,,,,,,,,,sg-0123456789abcdef0,", // row 10: group index gap
		",,,,,,,,,,app-00000000000000000",   // row 11: unknown application ID
		",,w2,,,,,,,,",                      // row 12: wave alone, applied
		"good,,,,UEFI,,,,,,",                // row 13: applied
		"good,,,,LEGACY_BIOS,,,,,,",         // row 14: conflicts with row 13
	}
	l.put("mixed.csv", strings.Join(rows, "\n")+"\n")
	r := l.importFile("mixed.csv")
	expect(t, r, 202, "")
	task := r.body["importTask"].(map[string]any)
	if task["status"] != "SUCCEEDED" || l.count("sourceServer") != 1 || l.count("wave") != 1 || l.count("application") != 0 {
		t.Fatalf("task %v servers %d", task, l.count("sourceServer"))
	}
	id := str(task["importID"])
	errs := l.call("ListImportErrors", map[string]any{"importID": id})
	expect(t, errs, 200, "")
	items := errs.body["items"].([]any)
	want := []int64{3, 4, 5, 6, 7, 8, 9, 10, 11, 14}
	if len(items) != len(want) {
		t.Fatalf("errors %v", items)
	}
	for i, item := range items {
		e := item.(map[string]any)
		data := e["errorData"].(map[string]any)
		if mgnNumber(data["rowNumber"]) != want[i] || e["errorType"] != "VALIDATION_ERROR" || str(data["rawError"]) == "" {
			t.Fatalf("error %d %v", i, e)
		}
	}
	if !strings.Contains(str(items[0].(map[string]any)["errorData"].(map[string]any)["rawError"]), "mgn:server:platform") {
		t.Fatalf("unsupported column error %v", items[0])
	}
	if data := items[len(items)-1].(map[string]any)["errorData"].(map[string]any); data["sourceServerID"] != l.serverID("good") {
		t.Fatalf("conflict error ids %v", data)
	}
	page := l.call("ListImportErrors", map[string]any{"importID": id, "maxResults": 4})
	if len(page.body["items"].([]any)) != 4 || page.body["nextToken"] == nil {
		t.Fatalf("page %v", page.body)
	}
	tail := l.call("ListImportErrors", map[string]any{"importID": id, "maxResults": 100, "nextToken": page.body["nextToken"]})
	if len(tail.body["items"].([]any)) != 6 || tail.body["nextToken"] != nil {
		t.Fatalf("tail %v", tail.body)
	}
	expect(t, l.call("ListImportErrors", map[string]any{"importID": id, "nextToken": strings.Repeat("0", 32)}), 400, "ValidationException")
	expect(t, l.call("ListImportErrors", map[string]any{"importID": "import-00000000000000000"}), 400, "ValidationException")
	expect(t, l.call("ListImportErrors", map[string]any{"importID": "import-x"}), 400, "ValidationException")

	// A file whose every row fails is FAILED and changes nothing.
	l.put("all-bad.csv", "mgn:server:user-provided-id,mgn:launch:boot-mode\nx,FAST\ny,SLOW\n")
	failed := l.importFile("all-bad.csv")
	expect(t, failed, 202, "")
	if failed.body["importTask"].(map[string]any)["status"] != "FAILED" || l.count("sourceServer") != 1 {
		t.Fatalf("failed %v", failed.body)
	}
}

func TestMGNImportRefusesUnreadableSources(t *testing.T) {
	l := newMGNLab(t)
	cases := map[string]string{
		"header.csv":  "name,ip\nweb,10.0.0.1\n",
		"twice.csv":   "mgn:app:name,mgn:app:name\nx,y\n",
		"wide.csv":    "mgn:app:name\nx,y\n",
		"quote.csv":   "mgn:app:name\n\"x\n",
		"empty.csv":   "",
		"rows.csv":    "mgn:wave:name\n" + strings.Repeat("w\n", mgnImportRows+1),
		"bom.csv":     "\ufeffmgn:wave:name\nbom\n",
		"big.csv":     "mgn:wave:name\n" + strings.Repeat("x", mgnImportBytes),
		"exactly.csv": "mgn:wave:name\n" + strings.Repeat("w\n", 1000),
	}
	for key, data := range cases {
		l.put(key, data)
	}
	for _, key := range []string{"header.csv", "twice.csv", "wide.csv", "quote.csv", "empty.csv", "rows.csv"} {
		expect(t, l.importFile(key), 400, "ValidationException")
	}
	expect(t, l.importFile("big.csv"), 404, "ResourceNotFoundException")
	expect(t, l.importFile("missing.csv"), 404, "ResourceNotFoundException")
	expect(t, l.importFile("bom.csv"), 202, "")
	expect(t, l.importFile("exactly.csv"), 202, "")
	expect(t, l.call("StartImport", map[string]any{"s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "bom.csv", "s3BucketOwner": "111111111111"}}), 400, "ValidationException")
	expect(t, l.call("StartImport", map[string]any{"s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "bom.txt"}}), 400, "ValidationException")
	if l.count("import") != 2 || l.count("wave") != 2 {
		t.Fatalf("imports %d waves %d", l.count("import"), l.count("wave"))
	}

	// Client tokens replay the first import and refuse other parameters.
	first := l.call("StartImport", map[string]any{"clientToken": "t-1", "s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "bom.csv"}})
	expect(t, first, 202, "")
	reads := len(l.reads)
	replay := l.call("StartImport", map[string]any{"clientToken": "t-1", "s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "bom.csv"}})
	if replay.body["importTask"].(map[string]any)["importID"] != first.body["importTask"].(map[string]any)["importID"] || len(l.reads) != reads || l.count("import") != 3 {
		t.Fatalf("replay %v", replay.body)
	}
	expect(t, l.call("StartImport", map[string]any{"clientToken": "t-1", "s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "exactly.csv"}}), 409, "ConflictException")

	// The simulator keeps at most 100 imports per Region.
	if _, err := l.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<97)
		SELECT 'mgn','us-east-1','import','','import-fill'||printf('%012d',i),'','arn:aws:mgn:us-east-1:000000000000:import/import-fill'||printf('%012d',i),'{}','{}',100000+i,1 FROM n`); err != nil {
		t.Fatal(err)
	}
	if mgnImports != 100 || l.count("import") != 100 {
		t.Fatalf("import bound %d %d", mgnImports, l.count("import"))
	}
	expect(t, l.importFile("bom.csv"), 402, "ServiceQuotaExceededException")
}

func TestMGNImportAuthorization(t *testing.T) {
	l := newMGNLab(t)
	l.put("servers.csv", mgnInventory)
	l.policy.deny["mgn:StartImport"] = true
	expect(t, l.importFile("servers.csv"), 403, "AccessDeniedException")
	delete(l.policy.deny, "mgn:StartImport")
	l.policy.deny["s3:GetObject arn:aws:s3:::inventory/servers.csv"] = true
	expect(t, l.importFile("servers.csv"), 403, "AccessDeniedException")
	if len(l.reads) != 0 || l.count("import") != 0 {
		t.Fatalf("read %v before authorization", l.reads)
	}
	// A denied object is refused before its existence is disclosed.
	l.policy.deny["s3:GetObject arn:aws:s3:::inventory/missing.csv"] = true
	expect(t, l.importFile("missing.csv"), 403, "AccessDeniedException")
	l.policy.deny = map[string]bool{"mgn:TagResource": true}
	r := l.importFile("servers.csv")
	expect(t, r, 202, "")
	if r.body["importTask"].(map[string]any)["status"] != "FAILED" || l.count("sourceServer") != 0 {
		t.Fatalf("tagging denied %v", r.body)
	}
	l.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(action, resource string) string {
			if action == "s3:GetObject" {
				return "implicit-deny"
			}
			return "allowed"
		}, nil
	}
	expect(t, l.importFile("servers.csv"), 403, "AccessDeniedException")
	l.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, nil }
	expect(t, l.importFile("servers.csv"), 500, "")
	l.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) { return nil, fmt.Errorf("down") }
	expect(t, l.importFile("servers.csv"), 500, "")
	l.engine.cfg.AuthorizeSnapshot = nil
	expect(t, l.importFile("servers.csv"), 500, "")
	l = newMGNLab(t)
	l.engine.cfg.DiscoveryImportObject = nil
	expect(t, l.importFile("servers.csv"), 400, "ValidationException")
}

// mgnImported imports one server named web-1 in application shop.
func mgnImported(t *testing.T) (*mgnLab, string, string) {
	l := newMGNLab(t)
	l.put("one.csv", "mgn:server:user-provided-id,mgn:app:name\nweb-1,shop\n")
	expect(t, l.importFile("one.csv"), 202, "")
	server := l.serverID("web-1")
	app := str(l.call("ListApplications", map[string]any{}).body["items"].([]any)[0].(map[string]any)["applicationID"])
	return l, server, app
}

func TestMGNSourceServerLifecycle(t *testing.T) {
	l, id, app := mgnImported(t)
	expect(t, l.call("MarkAsArchived", map[string]any{"sourceServerID": id}), 409, "ConflictException")
	expect(t, l.call("ChangeServerLifeCycleState", map[string]any{"sourceServerID": id, "lifeCycle": map[string]any{"state": "READY_FOR_TEST"}}), 409, "ConflictException")
	expect(t, l.call("ChangeServerLifeCycleState", map[string]any{"sourceServerID": "s-00000000000000000", "lifeCycle": map[string]any{"state": "READY_FOR_TEST"}}), 404, "ResourceNotFoundException")
	disconnected := l.call("DisconnectFromService", map[string]any{"sourceServerID": id})
	expect(t, disconnected, 200, "")
	if disconnected.body["lifeCycle"].(map[string]any)["state"] != "DISCONNECTED" {
		t.Fatalf("disconnect %v", disconnected.body)
	}
	expect(t, l.call("DisconnectFromService", map[string]any{"sourceServerID": id}), 409, "ConflictException")
	archived := l.call("MarkAsArchived", map[string]any{"sourceServerID": id})
	if archived.body["isArchived"] != true {
		t.Fatalf("archive %v", archived.body)
	}
	expect(t, l.call("MarkAsArchived", map[string]any{"sourceServerID": id}), 409, "ConflictException")
	expect(t, l.call("DisconnectFromService", map[string]any{"sourceServerID": id}), 409, "ConflictException")
	expect(t, l.call("UpdateLaunchConfiguration", map[string]any{"sourceServerID": id, "bootMode": "UEFI"}), 409, "ConflictException")
	expect(t, l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{}}), 409, "ConflictException")
	if got := l.servers(map[string]any{"isArchived": true}); len(got) != 1 {
		t.Fatalf("archived filter %v", got)
	}
	// An archived server cannot be updated by import either.
	l.put("archived.csv", "mgn:server:id,mgn:server:fqdn-for-action-framework\n"+id+",x.example\n")
	r := l.importFile("archived.csv")
	if r.body["importTask"].(map[string]any)["status"] != "FAILED" {
		t.Fatalf("archived import %v", r.body)
	}
	expect(t, l.call("DeleteApplication", map[string]any{"applicationID": app}), 409, "ConflictException")
	expect(t, l.call("DeleteSourceServer", map[string]any{"sourceServerID": id}), 204, "")
	expect(t, l.call("DeleteSourceServer", map[string]any{"sourceServerID": id}), 404, "ResourceNotFoundException")
	expect(t, l.call("GetLaunchConfiguration", map[string]any{"sourceServerID": id}), 404, "ResourceNotFoundException")
	expect(t, l.call("DeleteApplication", map[string]any{"applicationID": app}), 204, "")
	expect(t, l.call("DeleteSourceServer", map[string]any{"sourceServerID": "bad"}), 400, "ValidationException")
}

func TestMGNUpdateSourceServerConnector(t *testing.T) {
	l, id, _ := mgnImported(t)
	connector := l.call("CreateConnector", map[string]any{"name": "dc", "ssmInstanceID": "i-0123456789abcdef0"})
	expect(t, connector, 201, "")
	arn := str(connector.body["arn"])
	secret := "arn:aws:secretsmanager:us-east-1:000000000000:secret:mgn-creds"
	r := l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{"connectorArn": arn, "credentialsSecretArn": secret}})
	expect(t, r, 200, "")
	if action := r.body["connectorAction"].(map[string]any); action["connectorArn"] != arn || action["credentialsSecretArn"] != secret {
		t.Fatalf("connector %v", r.body)
	}
	expect(t, l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{"credentialsSecretArn": secret}}), 400, "ValidationException")
	expect(t, l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{"connectorArn": arn, "credentialsSecretArn": "arn:aws:s3:::x"}}), 400, "ValidationException")
	expect(t, l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{"connectorArn": strings.Replace(arn, "connector-", "connector-0", 1)[:len(arn)]}}), 404, "ResourceNotFoundException")
	unchanged := l.call("UpdateSourceServer", map[string]any{"sourceServerID": id})
	if unchanged.body["connectorAction"] == nil {
		t.Fatalf("no-op update %v", unchanged.body)
	}
	cleared := l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{}})
	if cleared.body["connectorAction"] != nil {
		t.Fatalf("cleared %v", cleared.body)
	}
}

func TestMGNConfigurations(t *testing.T) {
	l, id, _ := mgnImported(t)
	launch := l.call("UpdateLaunchConfiguration", map[string]any{"sourceServerID": id, "bootMode": "USE_SOURCE", "copyTags": true, "licensing": map[string]any{"osByol": true},
		"launchDisposition": "STARTED", "targetInstanceTypeRightSizingMethod": "BASIC", "name": "web", "enableMapAutoTagging": true, "mapAutoTaggingMpeID": "mpe-1", "copyPrivateIp": false})
	expect(t, launch, 200, "")
	if launch.body["bootMode"] != "USE_SOURCE" || launch.body["targetInstanceTypeRightSizingMethod"] != "BASIC" || launch.body["ec2LaunchTemplateID"] != nil || launch.body["copyPrivateIp"] != false {
		t.Fatalf("launch %v", launch.body)
	}
	expect(t, l.call("UpdateLaunchConfiguration", map[string]any{"sourceServerID": id, "postLaunchActions": map[string]any{"deployment": "TEST_AND_CUTOVER"}}), 400, "ValidationException")
	expect(t, l.call("UpdateLaunchConfiguration", map[string]any{"sourceServerID": id, "bootMode": "FAST"}), 400, "ValidationException")
	key := "arn:aws:kms:us-east-1:000000000000:key/00000000-0000-0000-0000-000000000000"
	replication := l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "ebsEncryption": "CUSTOM", "ebsEncryptionKeyArn": key, "useFipsEndpoint": true,
		"stagingAreaTags": map[string]any{"cost": "mig"}, "replicationServersSecurityGroupsIDs": []any{"sg-0123456789abcdef0"}, "stagingAreaSubnetId": "subnet-0123456789abcdef0"})
	expect(t, replication, 200, "")
	if replication.body["ebsEncryptionKeyArn"] != key || replication.body["useFipsEndpoint"] != true {
		t.Fatalf("replication %v", replication.body)
	}
	expect(t, l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "ebsEncryption": "DEFAULT", "ebsEncryptionKeyArn": key}), 400, "ValidationException")
	plain := l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "ebsEncryption": "DEFAULT"})
	if plain.body["ebsEncryptionKeyArn"] != nil || plain.body["ebsEncryption"] != "DEFAULT" {
		t.Fatalf("default %v", plain.body)
	}
	expect(t, l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "ebsEncryption": "CUSTOM"}), 400, "ValidationException")
	expect(t, l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "replicatedDisks": []any{map[string]any{"deviceName": "/dev/sda"}}}), 400, "ValidationException")
	expect(t, l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "stagingAreaTags": map[string]any{"AWS:cost": "x"}}), 400, "ValidationException")
	expect(t, l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "replicatedDisks": []any{}}), 200, "")
	got := l.call("GetReplicationConfiguration", map[string]any{"sourceServerID": id})
	if got.body["stagingAreaTags"].(map[string]any)["cost"] != "mig" || got.body["useFipsEndpoint"] != true {
		t.Fatalf("stored %v", got.body)
	}
	expect(t, l.call("GetReplicationConfiguration", map[string]any{"sourceServerID": "s-00000000000000000"}), 404, "ResourceNotFoundException")
}

func TestMGNServerAuthorizationPrecedesLookup(t *testing.T) {
	l, id, app := mgnImported(t)
	missing := "s-00000000000000000"
	for _, op := range []string{"GetLaunchConfiguration", "GetReplicationConfiguration", "DisconnectFromService", "MarkAsArchived", "DeleteSourceServer", "UpdateSourceServer", "UpdateLaunchConfiguration", "UpdateReplicationConfiguration"} {
		l.policy.deny["mgn:"+op] = true
		expect(t, l.call(op, map[string]any{"sourceServerID": missing}), 403, "AccessDeniedException")
		expect(t, l.call(op, map[string]any{"sourceServerID": id}), 403, "AccessDeniedException")
		delete(l.policy.deny, "mgn:"+op)
	}
	if !strings.Contains(strings.Join(l.policy.calls, "\n"), "mgn:GetLaunchConfiguration arn:aws:mgn:us-east-1:000000000000:source-server/"+missing) {
		t.Fatalf("calls %v", l.policy.calls)
	}
	l.policy.deny["mgn:DescribeSourceServers"] = true
	expect(t, l.call("DescribeSourceServers", map[string]any{}), 403, "AccessDeniedException")
	l.policy.deny["mgn:ListImports"] = true
	expect(t, l.call("ListImports", map[string]any{}), 403, "AccessDeniedException")
	l.policy.deny["mgn:ListImportErrors"] = true
	expect(t, l.call("ListImportErrors", map[string]any{"importID": "import-00000000000000000"}), 403, "AccessDeniedException")
	// Associations authorize the container and then every member.
	l.policy.deny["mgn:AssociateSourceServers arn:aws:mgn:us-east-1:000000000000:source-server/"+missing] = true
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id, missing}}), 403, "AccessDeniedException")
	l.policy.deny["mgn:DisassociateSourceServers arn:aws:mgn:us-east-1:000000000000:application/"+app] = true
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 403, "AccessDeniedException")
	l.policy.deny = map[string]bool{}
	if got := l.servers(map[string]any{}); got[0]["applicationID"] != app {
		t.Fatalf("denied disassociation changed %v", got)
	}
}

func TestMGNAssociations(t *testing.T) {
	l, id, app := mgnImported(t)
	other := l.call("CreateApplication", map[string]any{"name": "billing"})
	otherID := str(other.body["applicationID"])
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": otherID, "sourceServerIDs": []any{id}}), 409, "ConflictException")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 200, "")
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": otherID, "sourceServerIDs": []any{id}}), 409, "ConflictException")
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 200, "")
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 200, "")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": otherID, "sourceServerIDs": []any{id}}), 200, "")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": "app-00000000000000000", "sourceServerIDs": []any{id}}), 404, "ResourceNotFoundException")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{"s-00000000000000000"}}), 404, "ResourceNotFoundException")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id, id}}), 400, "ValidationException")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{"s-1"}}), 400, "ValidationException")

	wave := l.call("CreateWave", map[string]any{"name": "w"})
	waveID := str(wave.body["waveID"])
	expect(t, l.call("AssociateApplications", map[string]any{"waveID": waveID, "applicationIDs": []any{app, otherID}}), 200, "")
	apps := l.call("ListApplications", map[string]any{})
	for _, item := range apps.body["items"].([]any) {
		if item.(map[string]any)["waveID"] != waveID {
			t.Fatalf("apps %v", apps.body)
		}
	}
	expect(t, l.call("DeleteWave", map[string]any{"waveID": waveID}), 409, "ConflictException")
	expect(t, l.call("DisassociateApplications", map[string]any{"waveID": waveID, "applicationIDs": []any{app, otherID}}), 200, "")
	expect(t, l.call("DeleteWave", map[string]any{"waveID": waveID}), 204, "")

	// Max source servers per application is 200.
	if mgnServersPerApplication != 200 || mgnApplicationsPerWave != 1000 || mgnServerQuota != 4000 {
		t.Fatal("quota constants changed")
	}
	if _, err := l.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<200)
		SELECT 'mgn','us-east-1','sourceServer','','s-fill'||printf('%015d',i),'fill'||i,'arn:aws:mgn:us-east-1:000000000000:source-server/s-fill'||printf('%015d',i),
		json_object('applicationID',?,'isArchived',json('false')),'{}',200000+i,1 FROM n`, app); err != nil {
		t.Fatal(err)
	}
	l2 := l.call("CreateApplication", map[string]any{"name": "spare"})
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": str(l2.body["applicationID"]), "sourceServerIDs": []any{id}}), 409, "ConflictException")
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": otherID, "sourceServerIDs": []any{id}}), 200, "")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 402, "ServiceQuotaExceededException")
	if got := l.servers(map[string]any{"sourceServerIDs": []any{id}}); got[0]["applicationID"] != nil {
		t.Fatalf("refused association stored %v", got)
	}
	// An import that would exceed the quota fails that row.
	l.put("full.csv", "mgn:server:id,mgn:app:id\n"+id+","+app+"\n")
	if r := l.importFile("full.csv"); r.body["importTask"].(map[string]any)["status"] != "FAILED" {
		t.Fatalf("quota import %v", r.body)
	}
}

func TestMGNTagsAndTagOnCreate(t *testing.T) {
	l, id, _ := mgnImported(t)
	for _, key := range []string{"aws:x", "AWS:x", "Aws:owner"} {
		expect(t, l.call("CreateApplication", map[string]any{"name": "a", "tags": map[string]any{key: "v"}}), 400, "ValidationException")
		expect(t, l.call("CreateWave", map[string]any{"name": "w", "tags": map[string]any{key: "v"}}), 400, "ValidationException")
		expect(t, l.rest("mgn", "POST", "/tags/"+url.PathEscape("arn:aws:mgn:us-east-1:000000000000:source-server/"+id), map[string]any{"tags": map[string]any{key: "v"}}), 400, "ValidationException")
	}
	l.policy.deny["mgn:TagResource"] = true
	expect(t, l.call("CreateApplication", map[string]any{"name": "tagged", "tags": map[string]any{"team": "a"}}), 403, "AccessDeniedException")
	expect(t, l.call("CreateWave", map[string]any{"name": "tagged", "tags": map[string]any{"team": "a"}}), 403, "AccessDeniedException")
	expect(t, l.call("CreateApplication", map[string]any{"name": "untagged"}), 201, "")
	delete(l.policy.deny, "mgn:TagResource")
	if l.count("application") != 2 || l.count("wave") != 0 {
		t.Fatalf("denied create stored rows")
	}
	arn := "arn:aws:mgn:us-east-1:000000000000:source-server/" + id
	expect(t, l.rest("mgn", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"env": "test"}}), 200, "")
	// A stored reserved key stays removable.
	if _, err := l.db.Exec(`UPDATE aws_catalog_resources SET tags=json_set(tags,'$."aws:legacy"','1') WHERE arn=?`, arn); err != nil {
		t.Fatal(err)
	}
	expect(t, l.rest("mgn", "DELETE", "/tags/"+url.PathEscape(arn)+"?tagKeys=aws%3Alegacy", nil), 200, "")
	tags := l.rest("mgn", "GET", "/tags/"+url.PathEscape(arn), nil)
	if fmt.Sprint(tags.body["tags"]) != "map[env:test]" {
		t.Fatalf("tags %v", tags.body)
	}
}

func TestMGNConcurrentAssociationsAgree(t *testing.T) {
	l, id, app := mgnImported(t)
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 200, "")
	a := str(l.call("CreateApplication", map[string]any{"name": "a"}).body["applicationID"])
	b := str(l.call("CreateApplication", map[string]any{"name": "b"}).body["applicationID"])
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, target := range []string{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = l.call("AssociateSourceServers", map[string]any{"applicationID": target, "sourceServerIDs": []any{id}}).status
		}()
	}
	wg.Wait()
	if codes[0]+codes[1] != 200+409 {
		t.Fatalf("codes %v", codes)
	}
	if got := l.servers(map[string]any{}); got[0]["applicationID"] != a && got[0]["applicationID"] != b {
		t.Fatalf("server %v", got)
	}
}

func TestMGNStateSurvivesRestartAndRegionIsolation(t *testing.T) {
	l, id, _ := mgnImported(t)
	engine, err := New(l.db, l.engine.cfg, []*Service{applicationMigration})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = engine
	if got := l.servers(map[string]any{}); len(got) != 1 || got[0]["sourceServerID"] != id {
		t.Fatalf("after restart %v", got)
	}
	req := l.call("GetLaunchConfiguration", map[string]any{"sourceServerID": id})
	expect(t, req, 200, "")
	if _, err := l.db.Exec("UPDATE aws_catalog_resources SET region='ap-northeast-1' WHERE kind='sourceServer'"); err != nil {
		t.Fatal(err)
	}
	expect(t, l.call("GetLaunchConfiguration", map[string]any{"sourceServerID": id}), 404, "ResourceNotFoundException")
	if got := l.servers(map[string]any{}); len(got) != 0 {
		t.Fatalf("other Region listed %v", got)
	}
}

func TestMGNCanceledImportChangesNothing(t *testing.T) {
	l := newMGNLab(t)
	l.put("servers.csv", mgnInventory)
	ctx, cancel := context.WithCancel(context.Background())
	l.engine.cfg.DiscoveryImportObject = func(_ context.Context, _ *sql.Tx, _, _, _ string, _ int) ([]byte, error) {
		cancel()
		return []byte(mgnInventory), nil
	}
	req := mgnRequest(t, l, ctx)
	l.do(req)
	if l.count("sourceServer") != 0 || l.count("import") != 0 || l.count("application") != 0 {
		t.Fatalf("canceled import stored rows")
	}
}

func mgnRequest(t *testing.T, l *mgnLab, ctx context.Context) *http.Request {
	t.Helper()
	data, _ := json.Marshal(map[string]any{"s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "servers.csv"}})
	req := httptest.NewRequest("POST", "/StartImport", bytes.NewReader(data)).WithContext(ctx)
	sign(req, "mgn", "us-east-1")
	return req
}

// TestMGNImportRowRules runs one single-row import per rule and checks the
// row's error or effect.
func TestMGNImportRowRules(t *testing.T) {
	l, base, app := mgnImported(t)
	other := str(l.call("CreateApplication", map[string]any{"name": "other"}).body["applicationID"])
	archivedApp := str(l.call("CreateApplication", map[string]any{"name": "old"}).body["applicationID"])
	expect(t, l.call("ArchiveApplication", map[string]any{"applicationID": archivedApp}), 200, "")
	long := strings.Repeat("x", 257)
	many := func(prefix string, n int) (string, string) {
		var header, values []string
		for i := 0; i < n; i++ {
			header = append(header, fmt.Sprintf("%s%d", prefix, i))
			values = append(values, "v")
		}
		return strings.Join(header, ","), strings.Join(values, ",")
	}
	tagHeader, tagValues := many("mgn:server:tag:k", 51)
	stagingHeader, stagingValues := many("mgn:replication:staging-area-tag:k", 51)
	cases := []struct{ name, header, row, fails string }{
		{"blank cells skipped", "mgn:wave:name,mgn:wave:description", ",", "SUCCEEDED-EMPTY"},
		{"server moves application", "mgn:server:id,mgn:app:id", base + "," + other, "already belongs"},
		{"bad application id", "mgn:app:id", "app-1", "must match"},
		{"application without identity", "mgn:app:description", "d", "must name mgn:app:id or mgn:app:name"},
		{"archived application", "mgn:app:id,mgn:app:description", archivedApp + ",d", "archived"},
		{"description too long", "mgn:app:name,mgn:app:description", "shop," + strings.Repeat("d", 601), "at most 600"},
		{"bad server id", "mgn:server:id", "s-1", "must match"},
		{"unknown server id", "mgn:server:id", "s-00000000000000000", "does not exist"},
		{"server without identity", "mgn:server:fqdn-for-action-framework", "x.example", "must name mgn:server:id"},
		{"user-provided ID too long", "mgn:server:user-provided-id", long, "at most 256"},
		{"fqdn too long", "mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework", "web-1," + long, "at most 256"},
		{"tag too long", "mgn:server:user-provided-id,mgn:server:tag:k", "web-1," + long, "at most 256"},
		{"too many tags", "mgn:server:user-provided-id," + tagHeader, "web-1," + tagValues, "at most 50 tags"},
		{"too many staging tags", "mgn:server:user-provided-id," + stagingHeader, "web-1," + stagingValues, "At most 50 staging"},
		{"reserved staging tag", "mgn:server:user-provided-id,mgn:replication:staging-area-tag:aws:x", "web-1,v", "reserved"},
		{"group index too large", "mgn:server:user-provided-id,mgn:replication:security-group-id:32", "web-1,sg-0123456789abcdef0", "index"},
		{"bad group", "mgn:server:user-provided-id,mgn:replication:security-group-id:0", "web-1,default", "security group ID"},
		{"key without custom", "mgn:server:user-provided-id,mgn:replication:ebs-encryption-key-arn", "web-1,arn:aws:kms:us-east-1:000000000000:key/k", "applies only when"},
		{"bad key", "mgn:server:user-provided-id,mgn:replication:ebs-encryption,mgn:replication:ebs-encryption-key-arn", "web-1,CUSTOM,key", "KMS key ARN"},
		{"bad boolean", "mgn:server:user-provided-id,mgn:launch:copy-private-ip", "web-1,yes", "true or false"},
		{"bad start-instance", "mgn:server:user-provided-id,mgn:launch:start-instance", "web-1,1", "true or false"},
		{"bad licensing", "mgn:server:user-provided-id,mgn:launch:operating-system-licensing", "web-1,byol", "BYOL or LI"},
		{"bad routing", "mgn:server:user-provided-id,mgn:replication:data-replication-routing", "web-1,VPN", "PRIVATE_IP"},
		{"bad disk type", "mgn:server:user-provided-id,mgn:replication:default-large-staging-disk-type", "web-1,IO2", "GP2"},
		{"bad throttling", "mgn:server:user-provided-id,mgn:replication:bandwidth-throttling", "web-1,10001", "0 to 10000"},
		{"long MPE ID", "mgn:server:user-provided-id,mgn:launch:map-tag-value", "web-1," + long, "at most 256"},
		{"bad subnet", "mgn:server:user-provided-id,mgn:replication:staging-area-subnet-id", "web-1,net-1", "subnet ID"},
		{"bad instance type", "mgn:server:user-provided-id,mgn:replication:replication-server-instance-type", "web-1,large", "instance type"},
		{"duplicate user-provided ID", "mgn:server:id,mgn:server:user-provided-id", "SECOND,web-1", "already has the user-provided ID"},
		{"all replication members", "mgn:server:user-provided-id,mgn:replication:data-replication-routing,mgn:replication:default-large-staging-disk-type,mgn:replication:staging-area-subnet-id,mgn:replication:replication-server-instance-type,mgn:replication:create-public-ip,mgn:replication:use-dedicated-replication-server,mgn:replication:associate-default-security-group,mgn:replication:use-fips-endpoint,mgn:replication:ebs-encryption,mgn:replication:ebs-encryption-key-arn,mgn:launch:map-tag-value,mgn:launch:map-tagging,mgn:launch:transfer-server-tags",
			"web-1,PRIVATE_IP,GP3,subnet-0123456789abcdef0,t3.small,false,false,true,false,CUSTOM,arn:aws:kms:us-east-1:000000000000:key/k,mpe-1,true,true", ""},
		{"rename by id", "mgn:app:id,mgn:app:name,mgn:app:description", app + ",shop-renamed,new", ""},
		{"rename server by id", "mgn:server:id,mgn:server:user-provided-id", base + ",WEB-ONE", ""},
	}
	second := ""
	for i, c := range cases {
		if c.name == "duplicate user-provided ID" {
			l.put("second.csv", "mgn:server:user-provided-id\nweb-2\n")
			expect(t, l.importFile("second.csv"), 202, "")
			second = l.serverID("web-2")
			c.row = strings.Replace(c.row, "SECOND", second, 1)
		}
		key := fmt.Sprintf("case-%d.csv", i)
		l.put(key, c.header+"\n"+c.row+"\n")
		r := l.importFile(key)
		expect(t, r, 202, "")
		task := r.body["importTask"].(map[string]any)
		errs := l.call("ListImportErrors", map[string]any{"importID": task["importID"]}).body["items"].([]any)
		switch c.fails {
		case "":
			if task["status"] != "SUCCEEDED" || len(errs) != 0 {
				t.Fatalf("%s: %v %v", c.name, task, errs)
			}
		case "SUCCEEDED-EMPTY":
			if task["status"] != "SUCCEEDED" || len(errs) != 0 || fmt.Sprint(task["summary"]) != "map[applications:map[createdCount:0 modifiedCount:0] servers:map[createdCount:0 modifiedCount:0] waves:map[createdCount:0 modifiedCount:0]]" {
				t.Fatalf("%s: %v", c.name, task)
			}
		default:
			if task["status"] != "FAILED" || len(errs) != 1 || !strings.Contains(str(errs[0].(map[string]any)["errorData"].(map[string]any)["rawError"]), c.fails) {
				t.Fatalf("%s: %v %v", c.name, task, errs)
			}
		}
	}
	apps := l.call("ListApplications", map[string]any{}).body["items"].([]any)
	if apps[0].(map[string]any)["name"] != "shop-renamed" || apps[0].(map[string]any)["description"] != "new" || apps[0].(map[string]any)["lastModifiedDateTime"] == nil {
		t.Fatalf("renamed %v", apps[0])
	}
	if got := l.servers(map[string]any{"sourceServerIDs": []any{base}}); got[0]["userProvidedID"] != "WEB-ONE" {
		t.Fatalf("server rename %v", got)
	}
	replication := l.call("GetReplicationConfiguration", map[string]any{"sourceServerID": base})
	if replication.body["dataPlaneRouting"] != "PRIVATE_IP" || replication.body["replicationServerInstanceType"] != "t3.small" || replication.body["associateDefaultSecurityGroup"] != true {
		t.Fatalf("replication %v", replication.body)
	}
}

func TestMGNImportQuotas(t *testing.T) {
	l := newMGNLab(t)
	fill := func(kind, prefix string, n int) {
		t.Helper()
		if _, err := l.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
			SELECT 'mgn','us-east-1',?,'',?||printf('%017d',i),'fill'||i,'arn:aws:mgn:us-east-1:000000000000:'||?||'/'||?||printf('%017d',i),json_object('isArchived',json('false')),'{}',300000+i,1 FROM n`,
			n, kind, prefix, kind, prefix); err != nil {
			t.Fatal(err)
		}
	}
	fill("application", "app-", 50)
	l.put("app.csv", "mgn:app:name\nnew\n")
	if r := l.importFile("app.csv"); r.body["importTask"].(map[string]any)["status"] != "FAILED" {
		t.Fatalf("application limit %v", r.body)
	}
	if _, err := l.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<4000)
		SELECT 'mgn','us-east-1','sourceServer','','s-'||printf('%017d',i),'fill'||i,'arn:aws:mgn:us-east-1:000000000000:source-server/s-'||printf('%017d',i),json_object('isArchived',json('false')),'{}',400000+i,1 FROM n`); err != nil {
		t.Fatal(err)
	}
	l.put("server.csv", "mgn:server:user-provided-id\nnew\n")
	r := l.importFile("server.csv")
	errs := l.call("ListImportErrors", map[string]any{"importID": r.body["importTask"].(map[string]any)["importID"]}).body["items"].([]any)
	if len(errs) != 1 || !strings.Contains(str(errs[0].(map[string]any)["errorData"].(map[string]any)["rawError"]), "4000") {
		t.Fatalf("server quota %v", errs)
	}
	// Archived servers do not count against the non-archived quota.
	if _, err := l.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.isArchived',json('true')) WHERE id='s-00000000000000001'`); err != nil {
		t.Fatal(err)
	}
	if r := l.importFile("server.csv"); r.body["importTask"].(map[string]any)["status"] != "SUCCEEDED" {
		t.Fatalf("after archive %v", r.body)
	}
}

// TestMGNImportConflictingRows checks that a second row may not contradict
// what an earlier row of the same import set.
func TestMGNImportConflictingRows(t *testing.T) {
	l, base, app := mgnImported(t)
	waveA := str(l.call("CreateWave", map[string]any{"name": "a"}).body["waveID"])
	waveB := str(l.call("CreateWave", map[string]any{"name": "b"}).body["waveID"])
	expect(t, l.call("AssociateApplications", map[string]any{"waveID": waveA, "applicationIDs": []any{app}}), 200, "")
	header := "mgn:server:id,mgn:server:user-provided-id,mgn:server:tag:k,mgn:app:id,mgn:app:name,mgn:app:description,mgn:wave:id,mgn:replication:staging-area-tag:c,mgn:replication:security-group-id:0"
	rows := []string{
		base + ",,one,,,,,,",                  // 2 ok
		base + ",,two,,,,,,",                  // 3 tag conflict
		",,," + app + ",n1,,,,",               // 4 ok (rename)
		",,," + app + ",n2,,,,",               // 5 name conflict
		",,," + app + ",,d1,,,",               // 6 ok
		",,," + app + ",,d2,,,",               // 7 description conflict
		base + ",p1,,,,,,,",                   // 8 ok
		base + ",p2,,,,,,,",                   // 9 user-provided ID conflict
		base + ",,,,,,,x,",                    // 10 ok
		base + ",,,,,,,y,",                    // 11 staging tag conflict
		base + ",,,,,,,,sg-0123456789abcdef0", // 12 ok
		base + ",,,,,,,,sg-0123456789abcdef1", // 13 security group conflict
		",,," + app + ",,," + waveB + ",,",    // 14 application in another wave
	}
	l.put("conflicts.csv", header+"\n"+strings.Join(rows, "\n")+"\n")
	r := l.importFile("conflicts.csv")
	expect(t, r, 202, "")
	errs := l.call("ListImportErrors", map[string]any{"importID": r.body["importTask"].(map[string]any)["importID"]}).body["items"].([]any)
	got := []int64{}
	for _, e := range errs {
		got = append(got, mgnNumber(e.(map[string]any)["errorData"].(map[string]any)["rowNumber"]))
	}
	if fmt.Sprint(got) != "[3 5 7 9 11 13 14]" {
		t.Fatalf("conflicting rows %v %v", got, errs)
	}
	expect(t, l.call("DescribeSourceServers", map[string]any{"filters": map[string]any{"sourceServerIDs": []any{base, base}}}), 400, "ValidationException")
}

// TestMGNStorageFaultsRollBack makes each write of an import fail in SQLite
// and checks that the request fails with HTTP 500 and stores nothing.
func TestMGNStorageFaultsRollBack(t *testing.T) {
	faults := map[string]string{
		"insert server":      "BEFORE INSERT ON aws_catalog_resources WHEN NEW.kind='sourceServer'",
		"insert application": "BEFORE INSERT ON aws_catalog_resources WHEN NEW.kind='application'",
		"insert wave":        "BEFORE INSERT ON aws_catalog_resources WHEN NEW.kind='wave'",
		"insert import":      "BEFORE INSERT ON aws_catalog_resources WHEN NEW.kind='import'",
		"update server":      "BEFORE UPDATE ON aws_catalog_resources WHEN NEW.kind='sourceServer'",
		"update application": "BEFORE UPDATE ON aws_catalog_resources WHEN NEW.kind='application'",
		"token":              "BEFORE INSERT ON aws_catalog_idempotency",
		"sequence":           "BEFORE UPDATE ON aws_catalog_sequence",
	}
	for name, when := range faults {
		t.Run(name, func(t *testing.T) {
			l := newMGNLab(t)
			l.put("servers.csv", mgnInventory)
			if _, err := l.db.Exec("CREATE TRIGGER mgn_fault " + when + " BEGIN SELECT RAISE(ABORT,'injected fault'); END"); err != nil {
				t.Fatal(err)
			}
			r := l.call("StartImport", map[string]any{"clientToken": "t", "s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "servers.csv"}})
			expect(t, r, 500, "")
			if l.count("sourceServer")+l.count("application")+l.count("wave")+l.count("import") != 0 {
				t.Fatalf("%s left rows", name)
			}
		})
	}
	// The same faults fail server operations without a change.
	l, id, app := mgnImported(t)
	if _, err := l.db.Exec("CREATE TRIGGER mgn_fault BEFORE UPDATE ON aws_catalog_resources BEGIN SELECT RAISE(ABORT,'injected fault'); END"); err != nil {
		t.Fatal(err)
	}
	expect(t, l.call("DisconnectFromService", map[string]any{"sourceServerID": id}), 500, "")
	expect(t, l.call("UpdateLaunchConfiguration", map[string]any{"sourceServerID": id, "bootMode": "UEFI"}), 500, "")
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 500, "")
	if got := l.servers(map[string]any{}); got[0]["applicationID"] != app || got[0]["lifeCycle"].(map[string]any)["state"] != "PENDING_INSTALLATION" {
		t.Fatalf("faulted writes changed %v", got)
	}
	if _, err := l.db.Exec("DROP TRIGGER mgn_fault; CREATE TRIGGER mgn_fault BEFORE UPDATE ON aws_catalog_resources WHEN NEW.kind='import' BEGIN SELECT 1; END; DROP TABLE aws_catalog_idempotency"); err != nil {
		t.Fatal(err)
	}
	expect(t, l.call("StartImport", map[string]any{"clientToken": "t", "s3BucketSource": map[string]any{"s3Bucket": "inventory", "s3Key": "one.csv"}}), 500, "")
}

// TestMGNReviewRegressions pins the fixes of the independent review: lookups
// follow renames, a refused row constrains nothing, errors never name rolled
// back resources, connectors in use cannot be deleted and archived containers
// take no new members.
func TestMGNReviewRegressions(t *testing.T) {
	l, id, app := mgnImported(t)
	// A server renamed by import is found by its new user-provided ID only.
	l.put("rename.csv", "mgn:server:id,mgn:server:user-provided-id\n"+id+",new-host\n")
	expect(t, l.importFile("rename.csv"), 202, "")
	l.put("by-new.csv", "mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework\nNEW-HOST,x.example\n")
	r := l.importFile("by-new.csv")
	if sum := r.body["importTask"].(map[string]any)["summary"].(map[string]any)["servers"].(map[string]any); mgnNumber(sum["createdCount"]) != 0 || mgnNumber(sum["modifiedCount"]) != 1 || l.count("sourceServer") != 1 {
		t.Fatalf("rename lookup %v", r.body)
	}
	// An application renamed by UpdateApplication is found by its new name.
	expect(t, l.call("UpdateApplication", map[string]any{"applicationID": app, "name": "store"}), 200, "")
	l.put("by-app.csv", "mgn:app:name,mgn:app:description\nstore,renamed\n")
	r = l.importFile("by-app.csv")
	if sum := r.body["importTask"].(map[string]any)["summary"].(map[string]any)["applications"].(map[string]any); mgnNumber(sum["createdCount"]) != 0 || l.count("application") != 1 {
		t.Fatalf("application rename lookup %v", r.body)
	}
	// A refused row does not constrain a later row.
	l.put("retry.csv", "mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework,mgn:launch:boot-mode\nnew-host,a.example,FAST\nnew-host,b.example,\n")
	r = l.importFile("retry.csv")
	errs := l.call("ListImportErrors", map[string]any{"importID": r.body["importTask"].(map[string]any)["importID"]}).body["items"].([]any)
	if len(errs) != 1 || mgnNumber(errs[0].(map[string]any)["errorData"].(map[string]any)["rowNumber"]) != 2 {
		t.Fatalf("retry rows %v", errs)
	}
	if got := l.servers(map[string]any{}); got[0]["fqdnForActionFramework"] != "b.example" {
		t.Fatalf("second row not applied %v", got)
	}
	// The error of a refused row that created a server names no server.
	l.put("new-bad.csv", "mgn:server:user-provided-id,mgn:launch:boot-mode\nfresh,FAST\n")
	r = l.importFile("new-bad.csv")
	errs = l.call("ListImportErrors", map[string]any{"importID": r.body["importTask"].(map[string]any)["importID"]}).body["items"].([]any)
	if data := errs[0].(map[string]any)["errorData"].(map[string]any); data["sourceServerID"] != nil {
		t.Fatalf("error names a rolled back server %v", data)
	}
	// A connector named by a server cannot be deleted.
	connector := l.call("CreateConnector", map[string]any{"name": "dc", "ssmInstanceID": "i-0123456789abcdef0"})
	expect(t, l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{"connectorArn": connector.body["arn"]}}), 200, "")
	// DeleteConnector models no ConflictException, so the refusal is its ValidationException.
	expect(t, l.call("DeleteConnector", map[string]any{"connectorID": connector.body["connectorID"]}), 400, "ValidationException")
	expect(t, l.call("UpdateSourceServer", map[string]any{"sourceServerID": id, "connectorAction": map[string]any{}}), 200, "")
	expect(t, l.call("DeleteConnector", map[string]any{"connectorID": connector.body["connectorID"]}), 204, "")
	// Archived containers take no new members.
	expect(t, l.call("DisassociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 200, "")
	expect(t, l.call("ArchiveApplication", map[string]any{"applicationID": app}), 200, "")
	expect(t, l.call("AssociateSourceServers", map[string]any{"applicationID": app, "sourceServerIDs": []any{id}}), 409, "ConflictException")
	wave := str(l.call("CreateWave", map[string]any{"name": "w"}).body["waveID"])
	expect(t, l.call("ArchiveWave", map[string]any{"waveID": wave}), 200, "")
	other := str(l.call("CreateApplication", map[string]any{"name": "other"}).body["applicationID"])
	expect(t, l.call("AssociateApplications", map[string]any{"waveID": wave, "applicationIDs": []any{other}}), 409, "ConflictException")
}

func TestMGNImportRestoreContainerNames(t *testing.T) {
	l, _, app := mgnImported(t)
	wave := str(l.call("CreateWave", map[string]any{"name": "first"}).body["waveID"])
	expect(t, l.call("UpdateApplication", map[string]any{"applicationID": app, "name": "new-shop"}), 200, "")
	expect(t, l.call("UpdateWave", map[string]any{"waveID": wave, "name": "second"}), 200, "")
	l.put("restore.csv", "mgn:app:id,mgn:app:name,mgn:wave:id,mgn:wave:name\n"+
		app+",shop,"+wave+",first\n"+app+",conflict,,\n,,"+wave+",conflict\n")
	r := l.importFile("restore.csv")
	expect(t, r, 202, "")
	task := r.body["importTask"].(map[string]any)
	errs := l.call("ListImportErrors", map[string]any{"importID": task["importID"]}).body["items"].([]any)
	if task["status"] != "SUCCEEDED" || len(errs) != 2 {
		t.Fatalf("restore names %v errors %v", task, errs)
	}
	for i, want := range []struct{ kind, id string }{{"applicationID", app}, {"waveID", wave}} {
		data := errs[i].(map[string]any)["errorData"].(map[string]any)
		if data[want.kind] != want.id || mgnNumber(data["rowNumber"]) != int64(i+3) {
			t.Fatalf("lost resolved %s on conflict: %v", want.kind, data)
		}
	}
	for op, name := range map[string]string{"ListApplications": "shop", "ListWaves": "first"} {
		items := l.call(op, map[string]any{}).body["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["name"] != name {
			t.Fatalf("%s after restore: %v", op, items)
		}
	}
}

func TestMGNImportErrorBudget(t *testing.T) {
	l := newMGNLab(t)
	// Repeated conflicts include the tag key in each diagnostic. JSON escapes
	// the ampersands, making the errors larger than one catalog document.
	key := strings.Repeat("界&", 60)
	l.put("errors.csv", "mgn:server:user-provided-id,mgn:app:name,mgn:wave:name,mgn:server:tag:"+key+"\n"+
		"web,shop,wave,first\n"+strings.Repeat("web,shop,wave,conflict\n", mgnImportErrors+1))
	r := l.importFile("errors.csv")
	expect(t, r, 202, "")
	task := r.body["importTask"].(map[string]any)
	servers := l.servers(map[string]any{})
	if task["status"] != "SUCCEEDED" || len(servers) != 1 || servers[0]["tags"].(map[string]any)[key] != "first" {
		t.Fatalf("first row lost: %v %v", task, servers)
	}
	list := l.call("ListImportErrors", map[string]any{"importID": task["importID"]})
	expect(t, list, 200, "")
	errs := list.body["items"].([]any)
	if len(errs) != mgnImportErrors {
		t.Fatalf("kept %d errors", len(errs))
	}
	for i, item := range errs {
		data := item.(map[string]any)["errorData"].(map[string]any)
		if mgnNumber(data["rowNumber"]) != int64(i+3) || data["sourceServerID"] != servers[0]["sourceServerID"] ||
			data["applicationID"] != servers[0]["applicationID"] || data["waveID"] == nil || !strings.HasSuffix(str(data["rawError"]), "...") {
			t.Fatalf("error %d: %v", i, data)
		}
	}
}

func TestMGNReplicationEncryptionTransitions(t *testing.T) {
	l, id, _ := mgnImported(t)
	key := "arn:aws:kms:us-east-1:000000000000:key/k"
	keyOnly := map[string]any{"sourceServerID": id, "ebsEncryptionKeyArn": key}
	expect(t, l.call("UpdateReplicationConfiguration", keyOnly), 400, "ValidationException")
	expect(t, l.call("UpdateReplicationConfiguration", map[string]any{"sourceServerID": id, "ebsEncryption": "CUSTOM", "ebsEncryptionKeyArn": key + "1"}), 200, "")
	expect(t, l.call("UpdateReplicationConfiguration", keyOnly), 200, "")
	header := "mgn:server:id,mgn:replication:ebs-encryption,mgn:replication:ebs-encryption-key-arn\n"
	for _, tc := range []struct{ row, status, mode, storedKey string }{
		{"DEFAULT," + key, "FAILED", "CUSTOM", key},
		{"DEFAULT,", "SUCCEEDED", "DEFAULT", ""},
		{"," + key, "FAILED", "DEFAULT", ""},
	} {
		l.put("encryption.csv", header+id+","+tc.row+"\n")
		r := l.importFile("encryption.csv")
		expect(t, r, 202, "")
		got := l.call("GetReplicationConfiguration", map[string]any{"sourceServerID": id})
		if r.body["importTask"].(map[string]any)["status"] != tc.status || got.body["ebsEncryption"] != tc.mode ||
			str(got.body["ebsEncryptionKeyArn"]) != tc.storedKey {
			t.Fatalf("row %s: %v %v", tc.row, r.body, got.body)
		}
	}
	expect(t, l.call("UpdateReplicationConfiguration", keyOnly), 400, "ValidationException")
}

func TestMGNImportUnicodeFields(t *testing.T) {
	l := newMGNLab(t)
	id := "É" + strings.Repeat("界", 255)
	desc := strings.Repeat("波", 600)
	l.put("unicode.csv", "mgn:app:name,mgn:app:description,mgn:wave:name,mgn:wave:description,mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework,mgn:launch:map-tag-value\n"+
		strings.Join([]string{"app", desc, "wave", desc, id, id, id}, ",")+"\n")
	r := l.importFile("unicode.csv")
	expect(t, r, 202, "")
	if r.body["importTask"].(map[string]any)["status"] != "SUCCEEDED" {
		t.Fatalf("valid Unicode row failed: %v", r.body)
	}
	server := l.serverID(id)
	for _, op := range []string{"ListApplications", "ListWaves"} {
		items := l.call(op, map[string]any{}).body["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["description"] != desc {
			t.Fatalf("%s description did not round trip", op)
		}
	}
	l.put("fold.csv", "mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework\n"+strings.ToLower(id)+",updated.example\n")
	expect(t, l.importFile("fold.csv"), 202, "")
	got := l.servers(map[string]any{})
	if len(got) != 1 || got[0]["sourceServerID"] != server || got[0]["fqdnForActionFramework"] != "updated.example" {
		t.Fatalf("case-insensitive update did not reuse server: %v", got)
	}
	for _, tc := range []struct{ header, row string }{
		{"mgn:app:name,mgn:app:description", "app," + desc + "波"},
		{"mgn:wave:name,mgn:wave:description", "wave," + desc + "波"},
		{"mgn:server:user-provided-id", id + "界"},
		{"mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework", id + "," + id + "界"},
		{"mgn:server:user-provided-id,mgn:launch:map-tag-value", id + "," + id + "界"},
	} {
		l.put("oversize.csv", tc.header+"\n"+tc.row+"\n")
		r := l.importFile("oversize.csv")
		expect(t, r, 202, "")
		if r.body["importTask"].(map[string]any)["status"] != "FAILED" || l.count("sourceServer") != 1 {
			t.Fatalf("oversize %s: %v", tc.header, r.body)
		}
	}
}

func TestMGNImportNameAndTagBounds(t *testing.T) {
	l := newMGNLab(t)
	bound := strings.Repeat("界", 256)
	long := bound + "界"
	l.put("max.csv", "mgn:app:name,mgn:wave:name,mgn:server:user-provided-id,mgn:server:tag:"+bound+",mgn:replication:staging-area-tag:"+bound+"\n"+
		strings.Join([]string{bound, bound, "web", bound, bound}, ",")+"\n")
	r := l.importFile("max.csv")
	expect(t, r, 202, "")
	if r.body["importTask"].(map[string]any)["status"] != "SUCCEEDED" {
		t.Fatalf("256 characters: %v", r.body)
	}
	const tagRow = "mgn:app:name,mgn:server:user-provided-id,"
	for _, tc := range []struct{ header, row string }{
		{"mgn:app:name", long},
		{"mgn:wave:name", long},
		{tagRow + "mgn:server:tag:" + long, "extra,extra,x"},
		{tagRow + "mgn:server:tag:x", "extra,extra," + long},
		{tagRow + "mgn:replication:staging-area-tag:" + long, "extra,extra,x"},
		{tagRow + "mgn:replication:staging-area-tag:x", "extra,extra," + long},
	} {
		l.put("large.csv", tc.header+"\n"+tc.row+"\n")
		r := l.importFile("large.csv")
		expect(t, r, 202, "")
		if r.body["importTask"].(map[string]any)["status"] != "FAILED" || l.count("application") != 1 || l.count("wave") != 1 || l.count("sourceServer") != 1 {
			t.Fatalf("257 characters in %s: %v", tc.header, r.body)
		}
	}
}
