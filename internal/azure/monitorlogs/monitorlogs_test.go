package monitorlogs

import (
	"bytes"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	logs     = "Microsoft.OperationalInsights/workspaces/"
	logsAPI  = "?api-version=2025-07-01"
	ruleKind = "Microsoft.Insights/dataCollectionRules/rule-one?api-version=2023-03-11"
)

// host is a data plane with a workspace, a table App_CL and a rule. upload is
// the request of the rule and query that of the workspace.
type host struct {
	*datatest.Host
	plane                 *Handler
	workspace, id, upload string
}

func tableColumns(pairs ...string) map[string]any {
	list := []any{}
	for i := 0; i < len(pairs); i += 2 {
		list = append(list, map[string]any{"name": pairs[i], "type": pairs[i+1]})
	}
	return map[string]any{"columns": list}
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{}
	h.Host = datatest.NewWithCatalog(t, arm.WorkspaceType, func(db *sql.DB, cfg dataplane.Config, catalog *arm.Engine) (http.Handler, error) {
		var err error
		h.plane, err = New(db, Config{cfg, catalog})
		return h.plane, err
	})
	h.Resource("2025-07-01", "logs", map[string]any{"location": "eastus"})
	made := h.Manage("GET "+logs+"logs"+logsAPI, nil)
	h.workspace, h.id = made["id"].(string), made["properties"].(map[string]any)["customerId"].(string)
	h.table("App_CL", "TimeGenerated", "dateTime", "Message", "string", "Level", "int", "Data", "dynamic", "Took", "real")
	h.rule("", "Custom-App_CL")
	return h
}

func (h *host) table(name string, pairs ...string) {
	h.Manage("PUT "+logs+"logs/tables/"+name+logsAPI, map[string]any{"properties": map[string]any{"schema": tableColumns(pairs...)}})
}

func (h *host) rule(transform string, outputs ...string) {
	flows := []any{}
	for _, output := range outputs {
		flows = append(flows, map[string]any{"streams": []any{"Custom-Raw"}, "destinations": []any{"la"}, "outputStream": output, "transformKql": transform})
	}
	made := h.Manage("PUT "+ruleKind, map[string]any{"location": "eastus", "kind": "Direct", "properties": map[string]any{
		"streamDeclarations": map[string]any{"Custom-Raw": tableColumns("TimeGenerated", "datetime", "Message", "string", "Level", "int", "Data", "dynamic", "Took", "real"),
			"Custom-Unused": tableColumns("Message", "string")},
		"destinations": map[string]any{"logAnalytics": []any{map[string]any{"name": "la", "workspaceResourceId": h.workspace}}},
		"dataFlows":    flows,
	}})
	h.upload = "POST /dataCollectionRules/" + made["properties"].(map[string]any)["immutableId"].(string) + "/streams/Custom-Raw?api-version=" + IngestionVersion
}

// query wants the rows, which are written as JSON, as the answer to a query.
func (h *host) query(t *testing.T, query, rows string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"query": query})
	h.Want("POST /v1/workspaces/"+h.id+"/query", string(body), 200, `"rows":`+rows+"}]}")
}

func TestUpload(t *testing.T) {
	h := newHost(t)
	// A record keeps its declared members. The time is that of the arrival when
	// there is none, or when it is too old or too far ahead.
	w := h.Want(h.upload, `[{"TimeGenerated":"2027-01-14T08:00:00Z","Message":"a","Level":"2","Data":{"x":[1,2.5,null]},"Took":3,"Other":1},
		{"TimeGenerated":"2027-01-12T00:00:00Z","Message":7},{"TimeGenerated":"2027-01-17T00:00:00Z"},{"message":"not this member"}]`, 204)
	if w.Body.Len() > 0 {
		t.Fatal(w.Body)
	}
	now := `"2027-01-15T08:00:00Z"`
	h.query(t, "App_CL | project-away TenantId, Type", `[["2027-01-14T08:00:00Z","a",2,"{\"x\":[1,2.5,null]}",3.0],[`+now+`,"7",null,null,null],[`+now+`,"",null,null,null],[`+now+`,"",null,null,null]]`)

	var packed bytes.Buffer
	z := gzip.NewWriter(&packed)
	fmt.Fprintf(z, `[{"Message":"%s"}]`, strings.Repeat("é", maxText))
	z.Close()
	datatest.Check(t, "gzip", h.Call(h.upload, packed.String(), "Content-Encoding: gzip"), 204)
	h.query(t, "App_CL | summarize max(strlen(Message))", `[[32768]]`)

	packed.Reset()
	z.Reset(&packed)
	fmt.Fprintf(z, `[%s{}]`, strings.Repeat(" ", maxUnpacked))
	z.Close()
	datatest.Check(t, "long gzip", h.Call(h.upload, packed.String(), "Content-Encoding: gzip"), 413, "ContentLengthLimitExceeded")
	datatest.Check(t, "no gzip", h.Call(h.upload, "[]", "Content-Encoding: gzip"), 400, "InvalidPayload")
	datatest.Check(t, "other encoding", h.Call(h.upload, "[]", "Content-Encoding: br"), 415)
	h.Want(h.upload, `[`+strings.Repeat(" ", maxUpload)+`]`, 413, "ContentLengthLimitExceeded")
	for _, body := range []string{"", "{}", `[1]`, `[{}] []`, `[{}`, "null"} {
		h.Want(h.upload, body, 400, "InvalidPayload")
	}
	h.Want(strings.Replace(h.upload, "Raw", "Unused", 1), "[{}]", 400, "InvalidStream")
	h.Want(strings.Replace(h.upload, "Raw", "None", 1), "[{}]", 400, "InvalidStream")
	h.Want(strings.Replace(h.upload, "dcr-", "dcr-0", 1), "[{}]", 404, "NotFound")
	h.Want(strings.Replace(h.upload, IngestionVersion, "2021-01-01", 1), "[{}]", 400, "UnsupportedApiVersion")

	// A value that is too deep to be read again is not stored. An array for a
	// string is kept as its text.
	nested := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	h.rule("source | extend Data=iff(Level == 1, parse_json(Message), Data)", "Custom-App_CL")
	h.Want(h.upload, `[{"Message":"deep","Data":`+nested(101)+`}]`, 400, "InvalidPayload", "100 levels")
	h.Want(h.upload, `[{"Message":"`+nested(5000)+`","Level":1}]`, 400, "InvalidPayload", "100 levels")
	h.Want(h.upload, `[{"Message":{"a":[1]},"Level":9,"Data":`+nested(100)+`}]`, 204)
	h.query(t, "App_CL | where Level == 9 | project Message, strlen(tostring(Data))", `[["{\"a\":[1]}",200]]`)

	// All tables of a rule get the records, or none does.
	h.table("Other_CL", "TimeGenerated", "dateTime", "Text", "string", "Level", "int")
	h.rule("source | where Level > 1 | extend Text=strcat(Message, '!'), Level=toint(Level*9223372036854775807)", "Custom-App_CL", "Custom-Other_CL", "Custom-Other_CL")
	h.Want(h.upload, `[{"Message":"b","Level":1},{"Message":"c","Level":2}]`, 400, "InvalidTransformOutput")
	h.rule("source | where Level > 1 | extend Text=strcat(Message, '!')", "Custom-App_CL", "Custom-Other_CL", "Custom-Other_CL")
	h.Want(h.upload, `[{"Message":"b","Level":1},{"Message":"c","Level":2}]`, 204)
	h.query(t, "Other_CL | project Text, Level, Type, TenantId", `[["c!",2,"Other_CL","`+h.id+`"],["c!",2,"Other_CL","`+h.id+`"]]`)
	h.query(t, "App_CL | where Level == 2 and Message == 'c' | count", `[[1]]`)
	h.Manage("DELETE "+logs+"logs/tables/Other_CL"+logsAPI, nil)
	h.Want(h.upload, `[{"Message":"d","Level":3}]`, 404, "TableNotFound")
	h.query(t, "App_CL | where Message == 'd' | count", `[[0]]`)

	// Many flows can make much of one request.
	h.rule("", strings.Fields(strings.Repeat("Custom-App_CL ", 20))...)
	h.Want(h.upload, "["+strings.Repeat(`{"Message":"`+strings.Repeat("x", 60_000)+`"},`, 16)+"{}]", 413, "ContentLengthLimitExceeded", "16 MiB")
	h.rule("", "Custom-App_CL")
	h.Manage("PATCH "+logs+"logs"+logsAPI, map[string]any{"properties": map[string]any{"publicNetworkAccessForIngestion": "Disabled", "publicNetworkAccessForQuery": "Disabled"}})
	h.Want(h.upload, "[{}]", 403)
	h.Want("GET /v1/workspaces/"+h.id+"/metadata", "", 403)
}

func TestQueryAPI(t *testing.T) {
	h := newHost(t)
	path := "/v1/workspaces/" + h.id + "/query"
	h.Want(h.upload, `[{"TimeGenerated":"2027-01-14T07:59:59Z","Message":"old","Level":1},{"TimeGenerated":"2027-01-15T07:30:00Z","Message":"new","Level":2}]`, 204)
	h.Want("POST "+path, `{"query":"App_CL | project Message, n=Level*1.5, t=1h"}`, 200,
		`{"tables":[{"name":"PrimaryResult","columns":[{"name":"Message","type":"string"},{"name":"n","type":"real"},{"name":"t","type":"timespan"}],"rows":[["old",1.5,"01:00:00"],["new",3.0,"01:00:00"]]}]}`)
	for span, want := range map[string]string{
		"": "2", "P1D": "1", "PT1H": "1", "P1DT1S": "2", "PT0.5S": "0", "P1W": "2", "P9000D": "2",
		"PT1H/2027-01-14T08:00:00Z": "1", "2027-01-14/P1D": "1", "2027-01-14/2027-01-15T07:30:00Z": "2", "2027-01-15T07:30:00Z/2027-01-16": "1",
	} {
		h.Want("GET "+path+"?query=App_CL|count&timespan="+url.QueryEscape(span), "", 200, `"rows":[[`+want+`]]`)
	}
	for _, span := range []string{"P", "PT", "P1M", "P1Y", "1d", "PT99999999H", "2027-01-14", "2027-01-15/2027-01-14", "P1D/P1D", "/"} {
		h.Want("GET "+path+"?query=App_CL&timespan="+url.QueryEscape(span), "", 400, "BadArgumentError")
	}
	h.Want("POST "+path, `{"query":"App_CL |\n where Nothing == 1"}`, 400, "BadArgumentError", "SemanticError", `"line":2,`, "Nothing", `"pos":8`)
	h.Want("POST "+path, `{"query":"App_CL | where ("}`, 400, "SyntaxError")
	h.Want("POST "+path, `{"query":"app_cl"}`, 400, "SemanticError")
	h.Want("POST "+path, `{"query":"range a from 1 to 10000000 step 1 | sort by a"}`, 400, "LimitExceeded")
	h.Want("POST "+path, `{"query":"print parse_json('`+strings.Repeat("[", 200)+strings.Repeat("]", 200)+`')"}`, 400, "LimitExceeded", "100 levels")
	h.Want("POST "+path, `{"query":"range a from 1 to 10001 step 1"}`, 200, `[10000]]}],"error":{"code":"PartialError"`)
	h.Want("POST "+path, `{"query":"range a from 1 to 40 step 1 | extend b=strcat_delim('`+strings.Repeat("x", 60_000)+`','','','','','','','','')"}`, 200, `"PartialError"`)
	h.Want("POST "+path, `{"query":"let s=replace_string('`+strings.Repeat("x", 1000)+`','x','`+strings.Repeat("y", 1000)+`'); print a=1, pack_array(`+strings.Repeat("s,", 16)+`s)"}`, 200, `"rows":[]}],"error":{"code":"PartialError"`)
	h.Want("POST "+path, `{"query":" "}`, 400, "BadArgumentError")
	h.Want("POST "+path, `{"quary":"App_CL"}`, 400, "BadArgumentError")
	h.Want("POST "+path, `{"query":"App_CL","workspaces":["x"]}`, 501)
	h.Want("POST "+path+"?timespan=P1D", `{"query":"App_CL"}`, 400)
	h.Want("POST /v1/$batch", `{}`, 501)
	h.Want("POST /v1/subscriptions/x/resourceGroups/rg/query", `{}`, 501)
	h.Want("GET /v1/other", "", 404, "PathNotFoundError")
	h.Want("DELETE "+path, "", 405)
	h.Want("GET /v1/workspaces/one/query?query=App_CL", "", 404, "WorkspaceNotFoundError")
	h.Want("GET /v1/workspaces/"+strings.Repeat("0", 8)+h.id[8:]+"/query?query=App_CL", "", 404, "WorkspaceNotFoundError")
	h.Want("GET /v1/workspaces/"+strings.ToUpper(h.id)+"/metadata", "", 200, `"columns":[{"name":"TenantId","type":"string"},{"name":"TimeGenerated","type":"datetime"}`, `"name":"App_CL"`, `"name":"logs"`)
	body := `{"query":"App_CL | count"}`
	datatest.Check(t, "wait", h.Call("POST "+path, body, "Prefer: wait=600, include-statistics=false"), 200)
	datatest.Check(t, "no wait", h.Call("POST "+path, body, "Prefer: wait=0"), 400)
	datatest.Check(t, "statistics", h.Call("POST "+path, body, "Prefer: include-statistics=true"), 501)

	// One place is left for a query while another request computes.
	h.plane.computing <- struct{}{}
	h.Want("POST "+path, body, 200)
	<-h.plane.computing
	if len(h.plane.computing) != 0 {
		t.Fatal("a request keeps its place")
	}

	h.Subject = "intruder"
	h.Want("POST "+path, body, 403, "InsufficientAccessError")
	h.Want(h.upload, "[{}]", 403, "InsufficientAccessError")
	h.Subject = ""
	h.Want("POST "+path, body, 401, "AuthenticationFailed")
}

func TestRetentionAndRoom(t *testing.T) {
	h := newHost(t)
	stored := func(want int) {
		t.Helper()
		var rows int
		if err := h.DB().QueryRow("SELECT coalesce(sum(rows),0) FROM azure_monitor_chunks").Scan(&rows); err != nil || rows != want {
			t.Fatal(rows, want, err)
		}
	}
	retention := func(days int) {
		h.Manage("PATCH "+logs+"logs/tables/App_CL"+logsAPI, map[string]any{"properties": map[string]any{"retentionInDays": days}})
	}
	retention(4)
	h.Want(h.upload, `[{"TimeGenerated":"2027-01-14T08:00:00Z","Message":"a"},{"TimeGenerated":"2027-01-15T08:00:00Z","Message":"b"}]`, 204)
	h.Now = h.Now.Add(3*24*time.Hour + time.Second)
	h.query(t, "App_CL | project Message", `[["b"]]`)
	h.Restart()
	h.query(t, "App_CL | project Message", `[["b"]]`)
	stored(2)
	h.Now = h.Now.Add(24 * time.Hour)
	h.query(t, "App_CL | project Message", `[]`)
	h.Restart()
	stored(0)

	// A column that is new, or came back with another type, is empty.
	h.Want(h.upload, `[{"Message":"c","Level":5}]`, 204)
	h.table("App_CL", "TimeGenerated", "dateTime", "Message", "string", "New", "string", "Data", "dynamic", "Took", "real")
	h.table("App_CL", "TimeGenerated", "dateTime", "Message", "string", "Level", "string", "New", "string", "Data", "dynamic", "Took", "real")
	h.query(t, "App_CL | project Message, Level, New", `[["c","",""]]`)

	many := "[" + strings.Repeat("{},", 60_000) + "{}]"
	h.Want(h.upload, many, 204)
	h.Want(h.upload, many, 409, "QuotaExceeded")
	stored(60_002)
	// Expired records make room.
	h.Now = h.Now.Add(31 * 24 * time.Hour)
	h.Want(h.upload, many, 204)
	stored(60_001)
	// The tables of all workspaces have one limit more.
	h.table("Other_CL", "TimeGenerated", "dateTime", "Message", "string")
	h.rule("", "Custom-Other_CL")
	if _, err := h.DB().Exec("UPDATE azure_monitor_chunks SET bytes=?", maxStoredBytes); err != nil {
		t.Fatal(err)
	}
	h.Want(h.upload, "[{}]", 409, "QuotaExceeded", "64 MiB of log records")
	h.Delete("2025-07-01", "logs")
	stored(0)
}
