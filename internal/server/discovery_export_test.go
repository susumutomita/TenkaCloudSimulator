package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

// An imported inventory is counted, exported to a ZIP archive that the caller
// fetches from the returned URL, and deleted by a task, while an agent exists
// only through the operator's report and never starts collecting.
func TestDiscoveryAgentsExportAndDeletion(t *testing.T) {
	h, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeState() })
	token := strings.Repeat("b", 64)
	access, err := NewAccess(h, token, false)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(access)
	t.Cleanup(s.Close)
	owner := map[string]string{"X-Simulator-Token": token}
	decode := func(raw []byte) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err, string(raw))
		}
		return out
	}
	ads := func(who map[string]string, op, body string, want int) map[string]any {
		t.Helper()
		return decode(status(t, s, "POST", "/", body, want, map[string]string{"X-Simulator-Token": who["X-Simulator-Token"],
			"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AWSPoseidonService_V2015_11_01." + op}))
	}
	first := func(doc map[string]any, list string) map[string]any {
		t.Helper()
		items, _ := doc[list].([]any)
		if len(items) == 0 {
			t.Fatalf("no %s in %v", list, doc)
		}
		return items[0].(map[string]any)
	}
	status(t, s, "PUT", "/inventory", "", 200, owner)
	status(t, s, "PUT", "/inventory/servers.csv", "ExternalId,HostName,Applications\na,web.example,Shop\nb,db.example,\n", 200, owner)
	ads(owner, "StartImportTask", `{"name":"inventory","importUrl":"s3://inventory/servers.csv"}`, 200)
	status(t, s, "PUT", "/_simulator/v1/iam/principals/viewer/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"discovery:DescribeAgents","Resource":"*"}]}`, 200, owner)
	viewer := map[string]string{"X-Simulator-Token": decode(status(t, s, "POST", "/_simulator/v1/access", `{"Principal":"viewer"}`, 200, owner))["AccessToken"].(string)}

	// An agent exists only after the operator's report.
	const agentsPath = "/_simulator/v1/discovery/agents"
	report := `{"hostName":"web.example","ipAddress":"10.0.0.5","macAddress":"02:00:00:00:00:05","version":"2.0.0","health":"HEALTHY"}`
	status(t, s, "POST", agentsPath, strings.Replace(report, "HEALTHY", "RUNNING", 1), 400, owner)
	agent := decode(status(t, s, "POST", agentsPath, report, 200, owner))["agentId"].(string)
	ads(viewer, "StartDataCollectionByAgentIds", `{"agentIds":["`+agent+`"]}`, 400)
	started := ads(owner, "StartDataCollectionByAgentIds", `{"agentIds":["`+agent+`","o-0123456789abcdef0"]}`, 200)["agentsConfigurationStatus"].([]any)
	if started[0].(map[string]any)["operationSucceeded"] != true || started[1].(map[string]any)["operationSucceeded"] != false {
		t.Fatal(started)
	}
	status(t, s, "POST", agentsPath, report, 200, owner)
	seen := first(ads(viewer, "DescribeAgents", `{"filters":[{"name":"hostName","values":["web"],"condition":"CONTAINS"}]}`, 200), "agentsInfo")
	if seen["agentId"] != agent || seen["health"] != "HEALTHY" || seen["collectionStatus"] != "START_SCHEDULED" {
		t.Fatal(seen)
	}
	summary := ads(owner, "GetDiscoverySummary", `{}`, 200)
	agents := summary["agentSummary"].(map[string]any)
	if summary["servers"] != 2.0 || summary["applications"] != 1.0 || summary["serversMappedToApplications"] != 1.0 || agents["totalAgents"] != 1.0 || agents["healthyAgents"] != 1.0 || agents["activeAgents"] != 0.0 {
		t.Fatal(summary)
	}
	if e := first(ads(owner, "BatchDeleteAgents", `{"deleteAgents":[{"agentId":"`+agent+`"}]}`, 200), "errors"); e["errorCode"] != "AGENT_IN_USE" {
		t.Fatal(e)
	}
	ads(owner, "BatchDeleteAgents", `{"deleteAgents":[{"agentId":"`+agent+`","force":true}]}`, 200)
	if again := decode(status(t, s, "POST", agentsPath, report, 200, owner))["agentId"]; again == agent {
		t.Fatal("a deleted agent came back under its old ID")
	}

	// The archive holds the stored inventory and needs the caller's permission.
	ads(owner, "StartExportTask", `{"preferences":{"ec2RecommendationsPreferences":{"enabled":true}}}`, 400)
	export := ads(owner, "StartExportTask", `{}`, 200)["exportId"].(string)
	info := first(ads(owner, "DescribeExportTasks", `{"exportIds":["`+export+`"]}`, 200), "exportsInfo")
	path, local := strings.CutPrefix(info["configurationsDownloadUrl"].(string), s.URL)
	if !local || info["exportStatus"] != "SUCCEEDED" {
		t.Fatal(info)
	}
	status(t, s, "GET", path, "", 403, viewer)
	servers := ads(owner, "ListConfigurations", `{"configurationType":"SERVER"}`, 200)["configurations"].([]any)
	id := servers[0].(map[string]any)["server.configurationId"].(string)
	task := ads(owner, "StartBatchDeleteConfigurationTask", `{"configurationType":"SERVER","configurationIds":["`+id+`","d-server-none"]}`, 200)["taskId"].(string)
	done := ads(owner, "DescribeBatchDeleteConfigurationTask", `{"taskId":"`+task+`"}`, 200)["task"].(map[string]any)
	if deleted := done["deletedConfigurations"].([]any); done["status"] != "COMPLETED" || len(deleted) != 1 || deleted[0] != id || first(done, "failedConfigurations")["configurationId"] != "d-server-none" {
		t.Fatal(done)
	}
	if left := ads(owner, "GetDiscoverySummary", `{}`, 200)["servers"]; left != 1.0 {
		t.Fatal("servers left", left)
	}
	data := status(t, s, "GET", path, "", 200, owner)
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) != 3 {
		t.Fatal(err, "export archive")
	}
	file, err := archive.Open("000000000000_Server.csv")
	if err != nil {
		t.Fatal(err)
	}
	if text, err := io.ReadAll(file); err != nil || !strings.Contains(string(text), id+",") || strings.Count(string(text), "\n") != 3 {
		t.Fatalf("%v %s", err, text)
	}
}
