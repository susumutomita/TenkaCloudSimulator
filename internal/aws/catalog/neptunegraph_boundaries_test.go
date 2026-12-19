package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNeptuneGraphSnapshotsArePointInTimeAndRestore(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("source")
	h.results(id, "CREATE (:Item {n: 1})", nil)
	snap := h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "first", "tags": map[string]any{"k": "v"}})
	expect(t, snap, 201, "")
	sid := str(snap.body["id"])
	if len(sid) != 13 || !strings.HasPrefix(sid, "gs-") || snap.body["status"] != "CREATING" || snap.body["sourceGraphId"] != id ||
		snap.body["arn"] != "arn:aws:neptune-graph:us-east-1:000000000000:graph-snapshot/"+sid || snap.body["snapshotCreateTime"] != json.Number("1793966402.13") {
		t.Fatalf("snapshot %v", snap.body)
	}
	// The graph is SNAPSHOTTING and still answers queries; later writes are not in the snapshot.
	if s := h.status(id); s != "SNAPSHOTTING" {
		t.Fatalf("graph %s", s)
	}
	h.results(id, "CREATE (:Item {n: 2})", nil)
	expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "second"}), 409, "ConflictException")
	expect(t, h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "early"}), 409, "ConflictException")
	expect(t, h.call("DELETE", "/snapshots/"+sid, nil), 409, "ConflictException")
	h.settle()
	if got := h.call("GET", "/snapshots/"+sid, nil); got.body["status"] != "AVAILABLE" {
		t.Fatalf("snapshot %v", got.body)
	}
	expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "first"}), 409, "ConflictException")
	restored := h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "copy", "deletionProtection": false})
	expect(t, restored, 201, "")
	copyID := str(restored.body["id"])
	if restored.body["sourceSnapshotId"] != sid || restored.body["status"] != "CREATING" || restored.body["provisionedMemory"] != json.Number("16") ||
		restored.body["replicaCount"] != json.Number("1") {
		t.Fatalf("restore %v", restored.body)
	}
	h.settle()
	rows := h.results(copyID, "MATCH (i:Item) RETURN i.n AS n", nil)
	if len(rows) != 1 || rows[0].(map[string]any)["n"] != json.Number("1") {
		t.Fatalf("restored data %v", rows)
	}
	// The copy is independent of the source.
	h.results(copyID, "CREATE (:Item {n: 3})", nil)
	if rows := h.results(id, "MATCH (i:Item) RETURN count(i) AS c", nil); rows[0].(map[string]any)["c"] != json.Number("2") {
		t.Fatalf("source %v", rows)
	}
	// Reset empties the data; a snapshot outlives its graph.
	expect(t, h.call("PUT", "/graphs/"+id, map[string]any{"skipSnapshot": false}), 400, "ValidationException")
	reset := h.call("PUT", "/graphs/"+id, map[string]any{"skipSnapshot": true})
	if reset.body["status"] != "RESETTING" {
		t.Fatalf("reset %v", reset.body)
	}
	h.settle()
	if rows := h.results(id, "MATCH (n) RETURN count(n) AS c", nil); rows[0].(map[string]any)["c"] != json.Number("0") {
		t.Fatalf("reset left %v", rows)
	}
	expect(t, h.call("DELETE", "/graphs/"+id+"?skipSnapshot=true", nil), 200, "")
	list := h.call("GET", "/snapshots?graphIdentifier="+id, nil)
	if items := list.body["graphSnapshots"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != sid {
		t.Fatalf("snapshots %v", list.body)
	}
	if other := h.call("GET", "/snapshots?graphIdentifier="+copyID, nil); len(other.body["graphSnapshots"].([]any)) != 0 {
		t.Fatalf("filter %v", other.body)
	}
	del := h.call("DELETE", "/snapshots/"+sid, nil)
	if del.body["status"] != "DELETING" {
		t.Fatalf("delete %v", del.body)
	}
	expect(t, h.call("GET", "/snapshots/"+sid, nil), 404, "ResourceNotFoundException")
	expect(t, h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "late"}), 404, "ResourceNotFoundException")
	expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": "g-0000000000", "snapshotName": "x"}), 404, "ResourceNotFoundException")
}

func TestNeptuneGraphValidatesNamesTagsAndSettings(t *testing.T) {
	h := newNG(t)
	for _, name := range []string{"g-abc", "Upper", "a--b", "a-", "1abc", "has space", strings.Repeat("a", 64)} {
		expect(t, h.call("POST", "/graphs", map[string]any{"graphName": name, "provisionedMemory": 16}), 400, "ValidationException")
	}
	for _, key := range []string{"has space", "k@x", "aws:owner", "k#"} {
		expect(t, h.call("POST", "/graphs", map[string]any{"graphName": "tagged", "provisionedMemory": 16, "tags": map[string]any{key: "v"}}), 400, "ValidationException")
	}
	expect(t, h.call("POST", "/graphs", map[string]any{"graphName": "nul", "provisionedMemory": 16, "tags": map[string]any{"k": "a\u0000"}}), 400, "ValidationException")
	expect(t, h.call("POST", "/graphs", map[string]any{"graphName": "small", "provisionedMemory": 8}), 400, "ValidationException")
	expect(t, h.call("POST", "/graphs", map[string]any{"graphName": "many", "provisionedMemory": 16, "replicaCount": 3}), 400, "ValidationException")
	expect(t, h.call("POST", "/graphs", map[string]any{"graphName": "kms", "provisionedMemory": 16,
		"kmsKeyIdentifier": "arn:aws:kms:us-east-1:000000000000:key/" + strings.Repeat("a", 36)}), 400, "ValidationException")
	// The look-ahead rules allow what they do not name: digits and + - = . _ : / in keys.
	ok := h.call("POST", "/graphs", map[string]any{"graphName": "g1-tags", "provisionedMemory": 16, "replicaCount": 0, "publicConnectivity": true,
		"tags": map[string]any{"a1+-=._:/": "v", "awsx": ""}})
	expect(t, ok, 201, "")
	if ok.body["replicaCount"] != json.Number("0") || ok.body["publicConnectivity"] != true {
		t.Fatalf("settings %v", ok.body)
	}
	expect(t, h.call("POST", "/graphs", map[string]any{"graphName": "g1-tags", "provisionedMemory": 16}), 409, "ConflictException")
	expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": str(ok.body["id"]), "snapshotName": "gs-x"}), 400, "ValidationException")
	expect(t, h.call("GET", "/graphs/not-an-id", nil), 400, "ValidationException")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_ng_graphs").Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("refusals stored rows: %d %v", rows, err)
	}
}

func TestNeptuneGraphQuotasAndPagination(t *testing.T) {
	h := newNG(t)
	var ids []string
	for i := 0; i < ngMaxGraphs; i++ {
		ids = append(ids, h.createGraph(fmt.Sprintf("graph-%d", i), nil))
	}
	over := h.call("POST", "/graphs", map[string]any{"graphName": "eleven", "provisionedMemory": 16})
	expect(t, over, 402, "ServiceQuotaExceededException")
	// Another Region has its own quota and its own graphs.
	other := h.in("ap-northeast-1", "POST", "/graphs", map[string]any{"graphName": "eleven", "provisionedMemory": 16}, "")
	expect(t, other, 201, "")
	if !strings.Contains(str(other.body["arn"]), ":ap-northeast-1:") {
		t.Fatalf("arn %v", other.body)
	}
	expect(t, h.call("GET", "/graphs/"+str(other.body["id"]), nil), 404, "ResourceNotFoundException")
	// Default page of 10, then pages of 4 with nextToken.
	if page := h.call("GET", "/graphs", nil); len(page.body["graphs"].([]any)) != 10 || page.body["nextToken"] != nil {
		t.Fatalf("default page %v", page.body)
	}
	var seen []string
	token := ""
	for {
		path := "/graphs?maxResults=4"
		if token != "" {
			path += "&nextToken=" + token
		}
		page := h.call("GET", path, nil)
		expect(t, page, 200, "")
		for _, g := range page.body["graphs"].([]any) {
			seen = append(seen, str(g.(map[string]any)["id"]))
		}
		token = str(page.body["nextToken"])
		if token == "" {
			break
		}
	}
	if strings.Join(seen, ",") != strings.Join(ids, ",") {
		t.Fatalf("paged %v want %v", seen, ids)
	}
	first := h.call("GET", "/graphs?maxResults=4", nil)
	tok := str(first.body["nextToken"])
	expect(t, h.call("GET", "/snapshots?nextToken="+tok, nil), 400, "ValidationException")
	expect(t, h.in("ap-northeast-1", "GET", "/graphs?nextToken="+tok, nil, ""), 400, "ValidationException")
	expect(t, h.call("GET", "/graphs?nextToken=AAAA"+tok[4:], nil), 400, "ValidationException")
	// Snapshot quota and paging.
	h.settle()
	for i := 0; i < ngMaxSnapshots; i++ {
		expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": ids[i%len(ids)], "snapshotName": fmt.Sprintf("s-%d", i)}), 201, "")
		if i%len(ids) == len(ids)-1 {
			h.settle()
		}
	}
	h.settle()
	expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": ids[0], "snapshotName": "over"}), 402, "ServiceQuotaExceededException")
	page := h.call("GET", "/snapshots?graphIdentifier="+ids[0]+"&maxResults=3", nil)
	if len(page.body["graphSnapshots"].([]any)) != 3 || page.body["nextToken"] == nil {
		t.Fatalf("snapshot page %v", page.body)
	}
	// A token is bound to its filter.
	expect(t, h.call("GET", "/snapshots?graphIdentifier="+ids[1]+"&nextToken="+str(page.body["nextToken"]), nil), 400, "ValidationException")
	rest := h.call("GET", "/snapshots?graphIdentifier="+ids[0]+"&nextToken="+str(page.body["nextToken"]), nil)
	if len(rest.body["graphSnapshots"].([]any)) != 2 || rest.body["nextToken"] != nil {
		t.Fatalf("snapshot rest %v", rest.body)
	}
}

func TestNeptuneGraphAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("guarded")
	h.results(id, "CREATE (:A {v: 1})-[:R]->(:B)", nil)
	snap := h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "guarded"})
	sid := str(snap.body["id"])
	h.settle()
	graphARN := "arn:aws:neptune-graph:us-east-1:000000000000:graph/" + id
	snapARN := "arn:aws:neptune-graph:us-east-1:000000000000:graph-snapshot/" + sid
	state := func() string {
		var out string
		if err := h.db.QueryRow("SELECT group_concat(status||changed_ms||memory||protection||tags||data,'|') FROM (SELECT * FROM aws_ng_graphs ORDER BY seq)").Scan(&out); err != nil {
			t.Fatal(err)
		}
		var snaps string
		if err := h.db.QueryRow("SELECT ifnull(group_concat(id||status||tags,'|'),'') FROM aws_ng_snapshots").Scan(&snaps); err != nil {
			t.Fatal(err)
		}
		return out + "#" + snaps
	}
	type attempt struct {
		deny, method, path string
		input              any
		graph              string
	}
	attempts := []attempt{
		{"CreateGraph", "POST", "/graphs", map[string]any{"graphName": "new", "provisionedMemory": 16}, ""},
		{"TagResource", "POST", "/graphs", map[string]any{"graphName": "new", "provisionedMemory": 16, "tags": map[string]any{"a": "b"}}, ""},
		{"GetGraph", "GET", "/graphs/" + id, nil, ""},
		{"ListGraphs", "GET", "/graphs", nil, ""},
		{"UpdateGraph", "PATCH", "/graphs/" + id, map[string]any{"provisionedMemory": 32}, ""},
		{"StopGraph", "POST", "/graphs/" + id + "/stop", nil, ""},
		{"ResetGraph", "PUT", "/graphs/" + id, map[string]any{"skipSnapshot": true}, ""},
		{"DeleteGraph", "DELETE", "/graphs/" + id + "?skipSnapshot=true", nil, ""},
		{"CreateGraphSnapshot", "POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "more"}, ""},
		{"CreateGraphSnapshot " + graphARN, "POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "more"}, ""},
		{"TagResource", "POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "more", "tags": map[string]any{"a": "b"}}, ""},
		{"GetGraphSnapshot", "GET", "/snapshots/" + sid, nil, ""},
		{"ListGraphSnapshots", "GET", "/snapshots", nil, ""},
		{"DeleteGraphSnapshot", "DELETE", "/snapshots/" + sid, nil, ""},
		{"RestoreGraphFromSnapshot", "POST", "/snapshots/" + sid + "/restore", map[string]any{"graphName": "copy"}, ""},
		{"RestoreGraphFromSnapshot " + snapARN, "POST", "/snapshots/" + sid + "/restore", map[string]any{"graphName": "copy"}, ""},
		{"TagResource", "POST", "/snapshots/" + sid + "/restore", map[string]any{"graphName": "copy", "tags": map[string]any{"a": "b"}}, ""},
		{"ReadDataViaQuery", "POST", "/queries", map[string]any{"query": "MATCH (n) RETURN n", "language": "OPEN_CYPHER"}, id},
		{"ReadDataViaQuery", "POST", "/queries", map[string]any{"query": "MATCH (n:A) SET n.v = 2", "language": "OPEN_CYPHER"}, id},
		{"WriteDataViaQuery", "POST", "/queries", map[string]any{"query": "CREATE (:C)", "language": "OPEN_CYPHER"}, id},
		{"WriteDataViaQuery", "POST", "/queries", map[string]any{"query": "MATCH (n:A) SET n.v = 2", "language": "OPEN_CYPHER"}, id},
		{"DeleteDataViaQuery", "POST", "/queries", map[string]any{"query": "MATCH (n) DETACH DELETE n", "language": "OPEN_CYPHER"}, id},
		{"GetGraphSummary", "GET", "/summary", nil, id},
		{"TagResource", "POST", ngTagPath(graphARN), map[string]any{"tags": map[string]any{"a": "b"}}, ""},
		{"UntagResource", "DELETE", ngTagPath(snapARN) + "?tagKeys=a", nil, ""},
		{"ListTagsForResource", "GET", ngTagPath(snapARN), nil, ""},
	}
	before := state()
	for _, a := range attempts {
		h.policy.deny = map[string]bool{"neptune-graph:" + a.deny: true}
		r := h.in("us-east-1", a.method, a.path, a.input, a.graph)
		expect(t, r, 403, "AccessDeniedException")
		if state() != before {
			t.Fatalf("denied %s %s changed state", a.deny, a.path)
		}
	}
	// A denial is the answer whether or not the resource exists.
	h.policy.deny = map[string]bool{"neptune-graph:GetGraph": true, "neptune-graph:GetGraphSnapshot": true}
	expect(t, h.call("GET", "/graphs/g-0000000000", nil), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/snapshots/gs-0000000000", nil), 403, "AccessDeniedException")
	// An implicit deny refuses as well, and each action is checked on the documented resources.
	h.policy.deny = map[string]bool{}
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		h.policy.calls = append(h.policy.calls, action+" "+resource)
		if action == "neptune-graph:StartGraph" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, h.call("POST", "/graphs/"+id+"/start", nil), 403, "AccessDeniedException")
	h.policy.calls = nil
	restored := h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "copy", "tags": map[string]any{"a": "b"}})
	expect(t, restored, 201, "")
	newARN := str(restored.body["arn"])
	want := []string{"neptune-graph:RestoreGraphFromSnapshot " + snapARN, "neptune-graph:RestoreGraphFromSnapshot " + newARN, "neptune-graph:TagResource " + newARN}
	if strings.Join(h.policy.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("restore checks %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, h.call("POST", "/graphs", map[string]any{"graphName": "plain", "provisionedMemory": 16}), 201, "")
	if len(h.policy.calls) != 1 || !strings.HasPrefix(h.policy.calls[0], "neptune-graph:CreateGraph arn:aws:neptune-graph:us-east-1:000000000000:graph/g-") {
		t.Fatalf("create without tags checks %v", h.policy.calls)
	}
	h.policy.calls = nil
	h.results(id, "MATCH (a:A) CREATE (a)-[:S]->(:D) RETURN a", nil)
	if strings.Join(h.policy.calls, "|") != "neptune-graph:ReadDataViaQuery "+graphARN+"|neptune-graph:WriteDataViaQuery "+graphARN {
		t.Fatalf("query checks %v", h.policy.calls)
	}
}

func TestNeptuneGraphTags(t *testing.T) {
	h := newNG(t)
	id := h.createGraph("tags", map[string]any{"tags": map[string]any{"a": "1"}})
	arn := "arn:aws:neptune-graph:us-east-1:000000000000:graph/" + id
	expect(t, h.call("POST", ngTagPath(arn), map[string]any{"tags": map[string]any{"b": "2"}}), 200, "")
	expect(t, h.call("DELETE", ngTagPath(arn)+"?tagKeys=a&tagKeys=zz", nil), 200, "")
	list := h.call("GET", ngTagPath(arn), nil)
	if tags := list.body["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
		t.Fatalf("tags %v", list.body)
	}
	expect(t, h.call("POST", ngTagPath(arn), map[string]any{"tags": map[string]any{"bad key": "x"}}), 400, "ValidationException")
	many := map[string]any{}
	for i := 0; i < 50; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	expect(t, h.call("POST", ngTagPath(arn), map[string]any{"tags": many}), 400, "ValidationException")
	if tags := h.call("GET", ngTagPath(arn), nil).body["tags"].(map[string]any); len(tags) != 1 {
		t.Fatalf("a refused tag call changed tags: %v", tags)
	}
	// ARNs of another Region or account, other services and unknown ids are not found, and nothing changes.
	for _, foreign := range []string{
		strings.Replace(arn, "us-east-1", "ap-northeast-1", 1), strings.Replace(arn, "000000000000", "111111111111", 1),
		"arn:aws:neptune-graph:us-east-1:000000000000:graph/g-0000000000", "arn:aws:rds:us-east-1:000000000000:db:x",
		"arn:aws:neptune-graph:us-east-1:000000000000:graph-snapshot/" + id,
	} {
		expect(t, h.call("POST", ngTagPath(foreign), map[string]any{"tags": map[string]any{"c": "3"}}), 404, "ResourceNotFoundException")
		expect(t, h.call("GET", ngTagPath(foreign), nil), 404, "ResourceNotFoundException")
		expect(t, h.call("DELETE", ngTagPath(foreign)+"?tagKeys=b", nil), 404, "ResourceNotFoundException")
	}
	if tags := h.call("GET", ngTagPath(arn), nil).body["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
		t.Fatalf("foreign ARN changed tags: %v", tags)
	}
}

func TestNeptuneGraphSurvivesRestartAndKeepsRegionsApart(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("durable")
	h.results(id, "CREATE (:P {name: 'x', f: 1.5, i: 7, b: true})", nil)
	expect(t, h.in("ap-northeast-1", "POST", "/queries", map[string]any{"query": "MATCH (n) RETURN n", "language": "OPEN_CYPHER"}, id), 400, "ValidationException")
	engine, err := New(h.db, h.engine.cfg, []*Service{neptuneAnalytics})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if s := h.status(id); s != "AVAILABLE" {
		t.Fatalf("after restart %s", s)
	}
	rows := h.results(id, "MATCH (n:P) RETURN n.f AS f, n.i AS i, n.b AS b, n.name AS name", nil)
	row := rows[0].(map[string]any)
	if row["f"] != json.Number("1.5") || row["i"] != json.Number("7") || row["b"] != true || row["name"] != "x" {
		t.Fatalf("restored values %v", row)
	}
}

func TestNeptuneGraphUnboundOperationsAnswer501(t *testing.T) {
	h := newNG(t)
	for _, c := range [][2]string{
		{"GET", "/queries?maxResults=1"}, {"GET", "/queries/q1"}, {"DELETE", "/queries/q1"},
		{"GET", "/importtasks"}, {"GET", "/exporttasks"}, {"POST", "/importtasks"},
		{"GET", "/graphs/g-0000000000/endpoints/"}, {"DELETE", "/exporttasks/t1"},
	} {
		r := h.in("us-east-1", c[0], c[1], nil, "g-0000000000")
		expect(t, r, 501, "UnknownOperationException")
	}
}

func TestNeptuneGraphConcurrentQueriesNeverFail(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("busy")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			statuses <- h.query("us-east-1", id, "CREATE (:W {i: $i})", map[string]any{"i": i}).status
		}(i)
		go func() {
			defer wg.Done()
			statuses <- h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": fmt.Sprintf("c-%d", time.Now().UnixNano())}).status
		}()
	}
	wg.Wait()
	close(statuses)
	created := 0
	for s := range statuses {
		if s >= 500 {
			t.Fatalf("status %d", s)
		}
		if s == 201 {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("%d snapshots while the graph was SNAPSHOTTING", created)
	}
	if rows := h.results(id, "MATCH (w:W) RETURN count(w) AS c", nil); rows[0].(map[string]any)["c"] != json.Number("20") {
		t.Fatalf("lost writes %v", rows)
	}
}

func TestNeptuneGraphDamagedRowsFailWithoutChange(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("damaged")
	inject(t, h.db, "UPDATE aws_ng_graphs SET data='{\"nodes\":[{\"id\":\"a\"}],\"edges\":[{\"id\":\"e\",\"type\":\"T\",\"start\":\"a\",\"end\":\"missing\"}]}'")
	before := h.graphData(id)
	expect(t, h.query("us-east-1", id, "CREATE (:X)", nil), 500, "")
	expect(t, h.in("us-east-1", "GET", "/summary", nil, id), 500, "")
	if h.graphData(id) != before {
		t.Fatal("damaged data rewritten")
	}
	inject(t, h.db, "UPDATE aws_ng_graphs SET tags='nope'")
	expect(t, h.call("GET", ngTagPath("arn:aws:neptune-graph:us-east-1:000000000000:graph/"+id), nil), 500, "")
}

func TestNeptuneGraphRestoreKeepsSettingsAndQuotas(t *testing.T) {
	h := newNG(t)
	id := h.createGraph("vectors", map[string]any{"deletionProtection": false, "provisionedMemory": 32, "vectorSearchConfiguration": map[string]any{"dimension": 8}})
	h.settle()
	h.results(id, "CREATE (:A {k: 1})-[:E {w: 1}]->(:B), (:A {k: 2})-[:E]->(:B)", nil)
	sum := h.in("us-east-1", "GET", "/summary?mode=DETAILED", nil, id)
	gs := sum.body["graphSummary"].(map[string]any)
	if gs["numEdges"] != json.Number("2") || gs["totalEdgePropertyValues"] != json.Number("1") || len(gs["edgeStructures"].([]any)) != 2 ||
		gs["edgeProperties"].([]any)[0].(map[string]any)["w"] != json.Number("1") {
		t.Fatalf("summary %s", sum.raw)
	}
	snap := h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "vec"})
	sid := str(snap.body["id"])
	h.settle()
	expect(t, h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "Bad"}), 400, "ValidationException")
	// The quota counts the source graph: one more graph than allowed is refused.
	for i := 1; i < ngMaxGraphs; i++ {
		h.createGraph(fmt.Sprintf("fill-%d", i), nil)
	}
	expect(t, h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "over"}), 402, "ServiceQuotaExceededException")
	expect(t, h.call("DELETE", "/graphs/"+id+"?skipSnapshot=true", nil), 200, "")
	restored := h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "big", "provisionedMemory": 64, "publicConnectivity": true})
	expect(t, restored, 201, "")
	if restored.body["provisionedMemory"] != json.Number("64") || restored.body["publicConnectivity"] != true || restored.body["deletionProtection"] != true ||
		restored.body["vectorSearchConfiguration"].(map[string]any)["dimension"] != json.Number("8") {
		t.Fatalf("restore %v", restored.body)
	}
	if got := h.call("GET", "/snapshots/"+sid, nil); got.body["sourceGraphId"] != id {
		t.Fatalf("snapshot outlives its graph %v", got.body)
	}
}

func TestNeptuneGraphListsAuthorizeTheWildcardResourceTheReferenceNames(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("listed")
	expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "listed"}), 201, "")
	// A policy that allows the list actions only on graph/* and graph-snapshot/* of this Region and account.
	allowed := map[string]string{
		"neptune-graph:ListGraphs":         "arn:aws:neptune-graph:us-east-1:000000000000:graph/*",
		"neptune-graph:ListGraphSnapshots": "arn:aws:neptune-graph:us-east-1:000000000000:graph-snapshot/*",
	}
	var calls []string
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		calls = append(calls, action+" "+resource)
		if allowed[action] == resource {
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
	if r := h.call("GET", "/graphs", nil); r.status != 200 || len(r.body["graphs"].([]any)) != 1 {
		t.Fatalf("ListGraphs allowed on graph/*: %d %v (checks %v)", r.status, r.body, calls)
	}
	if r := h.call("GET", "/snapshots", nil); r.status != 200 || len(r.body["graphSnapshots"].([]any)) != 1 {
		t.Fatalf("ListGraphSnapshots allowed on graph-snapshot/*: %d %v (checks %v)", r.status, r.body, calls)
	}
	want := "neptune-graph:ListGraphs " + allowed["neptune-graph:ListGraphs"] + "|neptune-graph:ListGraphSnapshots " + allowed["neptune-graph:ListGraphSnapshots"]
	if got := strings.Join(calls, "|"); got != want {
		t.Fatalf("list checks %s, want %s", got, want)
	}
	// The same actions allowed only on another kind of resource are an implicit deny.
	allowed = map[string]string{"neptune-graph:ListGraphs": "arn:aws:neptune-graph:us-east-1:000000000000:graph-snapshot/*", "neptune-graph:ListGraphSnapshots": "arn:aws:neptune-graph:us-east-1:000000000000:graph/*"}
	expect(t, h.call("GET", "/graphs", nil), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/snapshots", nil), 403, "AccessDeniedException")
}

func TestNeptuneGraphSnapshotRefusalsAndSnapshotTags(t *testing.T) {
	h := newNG(t)
	id := h.availableGraph("source")
	count := func(table string) int {
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Invalid tags on CreateGraphSnapshot and RestoreGraphFromSnapshot are refused before anything is stored.
	for _, tags := range []map[string]any{{"aws:z": "1"}, {"bad key": "1"}, {"k": "nul\x00"}} {
		expect(t, h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "tagged", "tags": tags}), 400, "ValidationException")
	}
	if count("aws_ng_snapshots") != 0 {
		t.Fatal("a refused snapshot was stored")
	}
	created := h.call("POST", "/snapshots", map[string]any{"graphIdentifier": id, "snapshotName": "kept", "tags": map[string]any{"a": "1"}})
	expect(t, created, 201, "")
	sid := str(created.body["id"])
	// A snapshot still being created cannot be deleted, and a missing one is not found.
	expect(t, h.call("DELETE", "/snapshots/"+sid, nil), 409, "ConflictException")
	expect(t, h.call("DELETE", "/snapshots/gs-0000000000", nil), 404, "ResourceNotFoundException")
	h.settle()
	for _, tags := range []map[string]any{{"aws:z": "1"}, {"bad key": "1"}} {
		expect(t, h.call("POST", "/snapshots/"+sid+"/restore", map[string]any{"graphName": "copy", "tags": tags}), 400, "ValidationException")
	}
	if count("aws_ng_graphs") != 1 {
		t.Fatal("a refused restore stored a graph")
	}
	// Tag operations work on a graph snapshot ARN as on a graph ARN.
	arn := "arn:aws:neptune-graph:us-east-1:000000000000:graph-snapshot/" + sid
	expect(t, h.call("POST", ngTagPath(arn), map[string]any{"tags": map[string]any{"b": "2"}}), 200, "")
	expect(t, h.call("DELETE", ngTagPath(arn)+"?tagKeys=a", nil), 200, "")
	list := h.call("GET", ngTagPath(arn), nil)
	expect(t, list, 200, "")
	if tags := list.body["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
		t.Fatalf("snapshot tags %v", list.body)
	}
	expect(t, h.call("POST", ngTagPath(arn), map[string]any{"tags": map[string]any{"aws:z": "1"}}), 400, "ValidationException")
	expect(t, h.call("GET", ngTagPath("arn:aws:neptune-graph:us-east-1:000000000000:graph-snapshot/gs-0000000000"), nil), 404, "ResourceNotFoundException")
}
