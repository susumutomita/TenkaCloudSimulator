package catalog

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"testing"
	"time"
)

type daIn = map[string]any

// daTeam sends AWS DevOps Agent requests of one simulator.
type daTeam struct {
	*harness
	t *testing.T
}

func newDevOpsAgent(t *testing.T) daTeam { return daTeam{newHarness(t, devopsAgent), t} }

func (d daTeam) ok(method, path string, input any) daIn {
	d.t.Helper()
	r := d.rest(daModel, method, path, input)
	if r.status/100 != 2 {
		d.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r.body
}

func (d daTeam) refused(status int, code, method, path string, input any) {
	d.t.Helper()
	expect(d.t, d.rest(daModel, method, path, input), status, code)
}

func (d daTeam) invalid(method, path string, input any) {
	d.t.Helper()
	d.refused(400, "ValidationException", method, path, input)
}

func (d daTeam) space(name string) string {
	d.t.Helper()
	return str(lookupPath(d.ok("POST", "/v1/agentspaces", daIn{"name": name}), "agentSpace.agentSpaceId"))
}

func (d daTeam) count(query string, args ...any) (n int) {
	d.t.Helper()
	if err := d.db.QueryRow("SELECT count(*) FROM "+query, args...).Scan(&n); err != nil {
		d.t.Fatal(err)
	}
	return n
}

func daText(path, text string) daIn {
	return daIn{"file": daIn{"path": path, "body": daIn{"text": text}}}
}

// daZip packs names and texts. A name that ends with @ is a symbolic link.
func daZip(t *testing.T, entries ...string) daIn {
	t.Helper()
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for i := 0; i < len(entries); i += 2 {
		header := &zip.FileHeader{Name: strings.TrimSuffix(entries[i], "@"), Method: zip.Deflate}
		if header.Name != entries[i] {
			header.SetMode(fs.ModeSymlink | 0o777)
		}
		entry, err := w.CreateHeader(header)
		if err == nil {
			_, err = entry.Write([]byte(entries[i+1]))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return daIn{"zip": daIn{"zipFile": base64.StdEncoding.EncodeToString(out.Bytes())}}
}

const daSkillText = "---\nname: rds-latency\ndescription: Steps for a slow\n  database.\n---\n# Steps\n"

func TestDevOpsAgentKeepsTheVersionsOfAnAsset(t *testing.T) {
	d := newDevOpsAgent(t)
	assets := "/asset/agent-space/" + d.space("ops") + "/assets"
	first := daIn{"assetType": "skill", "metadata": daIn{"agent_types": []any{"GENERIC"}, "name": "ignored"}, "clientToken": "one",
		"content": daZip(t, "SKILL.md", daSkillText, "references/", "", "references/a.md", "first", "assets/x.bin", "\x00\x01")}
	made := d.ok("POST", assets, first)["asset"].(daIn)
	asset := assets + "/" + str(made["assetId"])
	if fmt.Sprint(made["metadata"]) != "map[agent_types:[GENERIC] description:Steps for a slow database. name:rds-latency skill_type:USER status:ACTIVE]" {
		t.Fatal(made)
	}
	if again := d.ok("POST", assets, first)["asset"].(daIn); again["assetId"] != made["assetId"] {
		t.Fatal("a repeated client token made another asset")
	}
	first["metadata"] = daIn{"agent_types": []any{"CHAT"}}
	d.refused(409, "ConflictException", "POST", assets, first)

	// Version 2 changes the metadata, 3 one file, 4 adds one and 5 deletes one.
	d.ok("PATCH", asset, daIn{"metadata": daIn{"status": "INACTIVE"}})
	d.ok("PATCH", asset+"/files/references/a.md", daIn{"content": daIn{"text": "second"}, "metadata": daIn{"by": "ana"}})
	d.ok("POST", asset+"/files/references/b.md", daIn{"content": daIn{"text": ""}})
	d.refused(409, "ConflictException", "POST", asset+"/files/references/b.md", daIn{"content": daIn{"text": "b"}})
	d.refused(404, "ResourceNotFoundException", "PATCH", asset+"/files/references/c.md", daIn{"content": daIn{"text": "c"}})
	d.invalid("POST", asset+"/files/references/..%2F..%2Fc.md", daIn{"content": daIn{"text": "c"}})
	d.ok("DELETE", asset+"/files/references/b.md", nil)
	d.ok("PATCH", asset+"/files/references/a.md", daIn{"metadata": daIn{"checked": true}})
	if n := d.count("aws_devops_agent_bodies"); n != 5 {
		t.Fatalf("%d contents, but only five files had their own", n)
	}
	file := func(version string) string {
		return fmt.Sprint(lookupPath(d.ok("GET", asset+"/files/references/a.md"+version, nil), "file.content"), lookupPath(d.ok("GET", asset+"/files/references/a.md"+version, nil), "file.metadata"))
	}
	if old, now := file("?assetVersion=2"), file(""); old != "map[text:first] <nil>" || now != "map[text:second] map[by:ana checked:true]" {
		t.Fatal(old, now)
	}
	listed := func(version string) (paths []string) {
		for _, item := range d.ok("GET", asset+"/files"+version, nil)["items"].([]any) {
			paths = append(paths, str(item.(daIn)["path"]))
		}
		return paths
	}
	if got := fmt.Sprint(listed("?assetVersion=4"), listed("")); got != "[SKILL.md assets/x.bin references/a.md references/b.md] [SKILL.md assets/x.bin references/a.md]" {
		t.Fatal(got)
	}
	if old := d.ok("GET", asset+"?assetVersion=1", nil)["asset"].(daIn); lookupPath(old, "metadata.status") != "ACTIVE" {
		t.Fatal(old)
	}
	packed, err := base64.StdEncoding.DecodeString(str(lookupPath(d.ok("GET", asset+"/content?assetVersion=1", nil), "content.zipFile")))
	if err != nil {
		t.Fatal(err)
	}
	if files, err := daUnzip(packed); err != nil || len(files) != 3 || string(files[1].body) != "first" {
		t.Fatal(files, err)
	}
	versions := d.ok("GET", asset+"/versions?maxResults=4", nil)
	if rest := d.ok("GET", asset+"/versions?maxResults=4&nextToken="+str(versions["nextToken"]), nil); len(rest["items"].([]any)) != 2 || rest["nextToken"] != nil {
		t.Fatal(rest)
	}
	d.refused(404, "ResourceNotFoundException", "GET", asset+"?assetVersion=7", nil)

	// Old versions go, with the files that only they had.
	for i := range daVersionLimit {
		d.ok("PATCH", asset+"/files/references/a.md", daIn{"content": daIn{"text": fmt.Sprint(i)}})
	}
	if v, f := d.count("aws_devops_agent_versions"), d.count("aws_devops_agent_files WHERE path='references/a.md'"); v != daVersionLimit || f != daVersionLimit {
		t.Fatalf("%d versions, %d files", v, f)
	}
	if n := d.count("aws_devops_agent_bodies"); n != daVersionLimit+2 {
		t.Fatalf("%d contents of %d versions", n, daVersionLimit)
	}
	d.refused(404, "ResourceNotFoundException", "GET", asset+"/content?assetVersion=6", nil)
	// The answer of a repeated request is gone with the version, or the asset, that it made.
	first["metadata"] = daIn{"agent_types": []any{"GENERIC"}, "name": "ignored"}
	d.refused(409, "ConflictException", "POST", assets, first)
	last := daIn{"metadata": daIn{"status": "ACTIVE"}, "clientToken": "two"}
	d.ok("PATCH", asset, last)
	d.ok("PATCH", asset, last)
	d.ok("DELETE", asset, nil)
	d.refused(409, "ConflictException", "PATCH", asset, last)
	if n := d.count("aws_devops_agent_versions") + d.count("aws_devops_agent_files") + d.count("aws_devops_agent_bodies"); n != 0 {
		t.Fatalf("%d rows outlive their asset", n)
	}
}

func TestDevOpsAgentRefusesUnsafeUploads(t *testing.T) {
	d := newDevOpsAgent(t)
	assets := "/asset/agent-space/" + d.space("ops") + "/assets"
	skill := func(content daIn) daIn {
		return daIn{"assetType": "skill", "metadata": daIn{"agent_types": []any{"CHAT"}}, "content": content}
	}
	many, folders := []string{"SKILL.md", daSkillText}, []string{"SKILL.md", daSkillText}
	for i := range daSkillFiles {
		many = append(many, fmt.Sprint("references/", i), "")
	}
	for i := range daArchiveEntries {
		folders = append(folders, fmt.Sprint(i, "/"), "")
	}
	for name, content := range map[string]daIn{
		"parent folder":   daZip(t, "SKILL.md", daSkillText, "../out.md", "x"),
		"inner parent":    daZip(t, "SKILL.md", daSkillText, "references/../../out.md", "x"),
		"absolute path":   daZip(t, "SKILL.md", daSkillText, "/etc/out", "x"),
		"backslash":       daZip(t, "SKILL.md", daSkillText, `..\out.md`, "x"),
		"symbolic link":   daZip(t, "SKILL.md", daSkillText, "references/link@", "/etc/passwd"),
		"same path twice": daZip(t, "SKILL.md", daSkillText, "SKILL.md", "x"),
		"scripts":         daZip(t, "SKILL.md", daSkillText, "scripts/run.sh", "x"),
		"many files":      daZip(t, many...),
		"many folders":    daZip(t, folders...),
		"no SKILL.md":     daZip(t, "a/SKILL.md", daSkillText),
		"no frontmatter":  daZip(t, "SKILL.md", "# Steps"),
		"no archive":      {"zip": daIn{"zipFile": "UEsDBA=="}},
		"repository":      {"sourceUrl": daIn{"url": "https://github.com/o/r/tree/main/s"}},
	} {
		if r := d.rest(daModel, "POST", assets, skill(content)); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// A small archive that expands to more than an asset can hold, first as it
	// says itself and then with a size of 1 stated in its directory.
	bomb := daZip(t, "SKILL.md", daSkillText, "assets/zero", strings.Repeat("\x00", daAssetBytes))
	d.refused(413, "ContentSizeExceededException", "POST", assets, skill(bomb))
	raw, _ := base64.StdEncoding.DecodeString(str(lookupPath(bomb, "zip.zipFile")))
	at := bytes.LastIndex(raw, []byte("PK\x01\x02"))
	copy(raw[at+24:], []byte{1, 0, 0, 0})
	if files, err := daUnzip(raw); err == nil {
		t.Fatalf("%d files of a lying archive", len(files))
	}
	d.refused(413, "ContentSizeExceededException", "POST", assets, daIn{"assetType": "attachment",
		"metadata": daIn{"filename": "a.txt", "extension": "txt", "size": 1}, "content": daText("a.txt", strings.Repeat("a", daTextBytes+1))})
	if n := d.count("aws_catalog_resources WHERE kind=?", daAssetKind) + d.count("aws_devops_agent_files"); n != 0 {
		t.Fatalf("%d rows of refused uploads", n)
	}
}

func TestDevOpsAgentAssetTypesFollowTheirRules(t *testing.T) {
	d := newDevOpsAgent(t)
	space, elsewhere := d.space("ops"), d.space("other")
	assets := "/asset/agent-space/" + space + "/assets"
	body := func(kind string, metadata daIn, text string) daIn {
		return daIn{"assetType": kind, "metadata": metadata, "content": daText("FILE.md", text)}
	}
	create := func(kind string, metadata daIn, text string) string {
		return str(lookupPath(d.ok("POST", assets, body(kind, metadata, text)), "asset.assetId"))
	}
	all, prompt := []any{"GENERIC"}, "Look at the database."
	skill := create("skill", daIn{"name": "a", "description": "b", "agent_types": all}, "x")
	store := create("memory_store", daIn{"name": "runbooks", "description": "b", "agent_types": all, "status": "ACTIVE"}, "x")
	memory := create("memory", daIn{"name": "databases/rds-failover", "description": "b", "memory_store_id": store}, "x")
	agent := create("custom_agent", daIn{"name": "firefighter", "skills": []any{skill}, "memory_stores": []any{store}}, prompt)
	create("agents_md", daIn{"agent_type": "CHAT"}, "x")
	if got := d.ok("GET", assets+"/"+store, nil); lookupPath(got, "asset.metadata.status") != nil {
		t.Fatal(got)
	}
	profile := func(url string) daIn {
		return body("test_profile", daIn{"test_agent_type": "releaseUiTesting", "target_url": url}, "x")
	}
	for _, url := range []string{"https://shop.example:8443", "http://shop.example/a@b?c=d@e"} {
		d.ok("POST", assets, profile(url))
	}
	foreign := str(lookupPath(d.ok("POST", "/asset/agent-space/"+elsewhere+"/assets", body("skill", daIn{"name": "a", "description": "b", "agent_types": all}, "x")), "asset.assetId"))
	for name, input := range map[string]daIn{
		"unknown type":         body("runbook", daIn{}, "x"),
		"unknown key":          body("agents_md", daIn{"agent_type": "PREVENTION", "agent_types": all}, "x"),
		"missing key":          body("skill", daIn{"name": "a", "agent_types": all}, "x"),
		"upper case":           body("skill", daIn{"name": "A", "description": "b", "agent_types": all}, "x"),
		"learned skill":        body("skill", daIn{"name": "a", "description": "b", "agent_types": all, "skill_type": "LEARNED"}, "x"),
		"status in lower case": body("skill", daIn{"name": "a", "description": "b", "agent_types": all, "status": "active"}, "x"),
		"GENERIC with another": body("skill", daIn{"name": "a", "description": "b", "agent_types": []any{"GENERIC", "CHAT"}}, "x"),
		"release testing only": body("memory_store", daIn{"name": "a", "description": "b", "agent_types": []any{"RELEASE_TESTING"}}, "x"),
		"skill twice":          body("custom_agent", daIn{"name": "a", "skills": []any{skill, skill}}, prompt),
		"skill by name":        body("custom_agent", daIn{"name": "a", "skills": []any{"a"}}, prompt),
		"skill of a stranger":  body("custom_agent", daIn{"name": "a", "skills": []any{foreign}}, prompt),
		"store as a skill":     body("custom_agent", daIn{"name": "a", "skills": []any{store}}, prompt),
		"short prompt":         body("custom_agent", daIn{"name": "a"}, "Look."),
		"zip of an agent":      {"assetType": "custom_agent", "metadata": daIn{"name": "a"}, "content": daZip(t, "SKILL.md", daSkillText)},
		"password in a URL":    profile("https://ana:secret@shop.example/"),
		"user in a bare URL":   profile("https://ana@shop.example"),
		"user after a slash":   profile(`https://shop.example\@other.example/`),
		"metadata as a list":   {"assetType": "skill", "metadata": all, "content": daText("a.md", "x")},
	} {
		if r := d.rest(daModel, "POST", assets, input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	d.refused(413, "ContentSizeExceededException", "POST", assets, body("agents_md", daIn{"agent_type": "PREVENTION"}, strings.Repeat("a", daGuideBytes+1)))
	d.refused(409, "ConflictException", "POST", assets, body("agents_md", daIn{"agent_type": "CHAT"}, "x"))
	d.refused(409, "ConflictException", "POST", assets, body("custom_agent", daIn{"name": "firefighter"}, prompt))
	d.invalid("POST", assets+"/"+agent+"/files/MORE.md", daIn{"content": daIn{"text": "a second file"}})
	d.invalid("DELETE", assets+"/"+agent+"/files/FILE.md", nil)
	feedback := create("feedback", daIn{"agent_types": []any{"CHAT"}, "execution_id": "e1"}, "x")
	d.invalid("PATCH", assets+"/"+feedback, daIn{"metadata": daIn{"execution_id": "e2"}})

	// A list takes the type and the time of the last change.
	d.now = d.now.Add(time.Hour)
	d.ok("PATCH", assets+"/"+skill, daIn{"metadata": daIn{"description": "c"}})
	since := "?updatedAfter=" + url.QueryEscape(d.now.Format(time.RFC3339))
	if n, m := len(d.ok("GET", assets+since, nil)["items"].([]any)), len(d.ok("GET", assets+"?assetType=memory", nil)["items"].([]any)); n != 1 || m != 1 {
		t.Fatal(n, m)
	}

	// What an agent or a trigger names stays.
	d.refused(409, "ConflictException", "DELETE", assets+"/"+skill, nil)
	triggers := "/trigger/agent-space/" + space + "/triggers"
	daily := daIn{"type": "TIME_BASED", "condition": daIn{"schedule": daIn{"expression": "rate(1 day)"}}, "action": daIn{"actionType": "create:task", "task": daIn{"agent": "custom:" + agent}}}
	trigger := triggers + "/" + str(lookupPath(d.ok("POST", triggers, daily), "trigger.triggerId"))
	d.refused(409, "ConflictException", "DELETE", assets+"/"+agent, nil)
	d.ok("DELETE", trigger, nil)
	d.ok("DELETE", assets+"/"+agent, nil)
	d.ok("DELETE", assets+"/"+store, nil)
	d.refused(404, "ResourceNotFoundException", "GET", assets+"/"+memory, nil)

	// The 201st skill is over the quota of the user guide.
	if _, err := d.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<199)
		INSERT INTO aws_catalog_resources SELECT service, region, kind, parent, 'k'||i, 'k'||i, arn||i, document, tags, 1000+i, 1 FROM aws_catalog_resources, n WHERE id=?`, skill); err != nil {
		t.Fatal(err)
	}
	d.refused(402, "ServiceQuotaExceededException", "POST", assets, body("skill", daIn{"name": "a", "description": "b", "agent_types": all}, "x"))

	d.ok("DELETE", "/v1/agentspaces/"+space, nil)
	d.ok("DELETE", "/v1/agentspaces/"+space, nil)
	if n, m := d.count("aws_catalog_resources WHERE parent=?", space), d.count("aws_devops_agent_files"); n != 0 || m != 1 {
		t.Fatalf("%d rows and %d files after the deletion of a space", n, m)
	}
}

func TestDevOpsAgentStartsNothing(t *testing.T) {
	d := newDevOpsAgent(t)
	d.invalid("POST", "/v1/agentspaces", daIn{"name": "a", "kmsKeyArn": "arn:aws:kms:us-east-1:000000000000:key/12345678-1234-1234-1234-123456789012"})
	space := d.space("ops")
	agent := str(lookupPath(d.ok("POST", "/asset/agent-space/"+space+"/assets", daIn{"assetType": "custom_agent", "metadata": daIn{"name": "a"}, "content": daText("AGENT.md", "Look at the database.")}), "asset.assetId"))
	triggers := "/trigger/agent-space/" + space + "/triggers"
	trigger := func(schedule daIn, agent string) daIn {
		return daIn{"type": "TIME_BASED", "condition": daIn{"schedule": schedule}, "action": daIn{"actionType": "create:task", "task": daIn{"agent": agent}}}
	}
	window := func(recurrence daIn) daIn {
		return daIn{"spec": daIn{"timeRange": daIn{"startAfter": "09:05", "startBefore": "10:00", "recurrence": recurrence}}}
	}
	var made daIn
	for expression, schedule := range map[string]daIn{
		"cron(5 9 * * ? *)":   window(daIn{"daily": daIn{}}),
		"cron(5 9 ? * FRI *)": window(daIn{"weekly": daIn{"dayOfWeek": "FRIDAY"}}),
		"cron(5 9 31 * ? *)":  window(daIn{"monthly": daIn{"dayOfMonth": 31}}),
		"rate(2 hours)":       {"spec": daIn{"cron": daIn{"expression": "rate(2 hours)"}}},
	} {
		made = d.ok("POST", triggers, trigger(schedule, "custom:"+agent))["trigger"].(daIn)
		if got := lookupPath(made, "condition.schedule.expression"); got != expression || made["status"] != daPaused {
			t.Errorf("%v, want %s", made, expression)
		}
	}
	d.invalid("PATCH", triggers+"/"+str(made["triggerId"]), daIn{"status": "Active"})
	for name, input := range map[string]daIn{
		"both forms":     trigger(daIn{"expression": "rate(1 day)", "spec": daIn{"cron": daIn{"expression": "rate(1 day)"}}}, "custom:"+agent),
		"two day fields": trigger(daIn{"expression": "cron(0 9 1 * MON *)"}, "custom:"+agent),
		"no such agent":  trigger(daIn{"expression": "rate(1 day)"}, "custom:other"),
		"active":         {"type": "TIME_BASED", "condition": daIn{"schedule": daIn{"expression": "rate(1 day)"}}, "action": daIn{"actionType": "create:task", "task": daIn{"agent": "custom:" + agent}}, "status": "Active"},
		"other action":   trigger(daIn{"expression": "rate(1 day)"}, "arn:aws:lambda:us-east-1:000000000000:function:f"),
	} {
		if r := d.rest(daModel, "POST", triggers, input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}

	backlog := "/backlog/agent-space/" + space
	task := func(title, priority string) string {
		d.now = d.now.Add(time.Minute)
		made := d.ok("POST", backlog+"/tasks", daIn{"taskType": "INVESTIGATION", "title": title, "priority": priority})["task"].(daIn)
		if made["status"] != daWaiting || fmt.Sprint(made["version"]) != "1" {
			t.Fatal(made)
		}
		return str(made["taskId"])
	}
	low, high, late := task("low", "LOW"), task("high", "HIGH"), task("late", "LOW")
	d.invalid("POST", backlog+"/tasks", daIn{"taskType": "RELEASE_TESTING", "title": "a", "priority": "LOW"})
	d.invalid("PATCH", backlog+"/tasks/"+low, daIn{"taskStatus": "COMPLETED"})
	if got := d.ok("PATCH", backlog+"/tasks/"+low, daIn{"taskStatus": daCanceled})["task"].(daIn); got["status"] != daCanceled || fmt.Sprint(got["version"]) != "2" {
		t.Fatal(got)
	}
	titles := func(input daIn) string {
		text := []string{}
		for pages := 0; pages < 5; pages++ {
			page := d.ok("POST", backlog+"/tasks/list", input)
			for _, item := range page["tasks"].([]any) {
				text = append(text, str(item.(daIn)["title"]))
			}
			if page["nextToken"] == nil {
				break
			}
			input["nextToken"] = page["nextToken"]
		}
		return strings.Join(text, " ")
	}
	for want, input := range map[string]daIn{
		"late high low": {"limit": 1},
		"high late low": {"limit": 2, "sortField": "PRIORITY"},
		"low":           {"filter": daIn{"status": []any{daCanceled}}},
		"low high":      {"order": "ASC", "filter": daIn{"createdBefore": d.now.Format(time.RFC3339)}},
	} {
		if got := titles(input); got != want {
			t.Errorf("tasks %q, want %q", got, want)
		}
	}
	d.invalid("POST", backlog+"/tasks/list", daIn{"filter": daIn{"status": []any{daCanceled}, "priority": []any{"LOW"}}})

	// A full space gives the place of a canceled task to the next one.
	if _, err := d.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<997)
		INSERT INTO aws_catalog_resources SELECT service, region, kind, parent, 'k'||i, 'k'||i, arn||i, document, tags, 1000+i, 1 FROM aws_catalog_resources, n WHERE id=?`, late); err != nil {
		t.Fatal(err)
	}
	d.ok("POST", backlog+"/tasks", daIn{"taskType": "EVALUATION", "title": "next", "priority": "LOW"})
	d.refused(404, "ResourceNotFoundException", "GET", backlog+"/tasks/"+low, nil)
	d.refused(402, "ServiceQuotaExceededException", "POST", backlog+"/tasks", daIn{"taskType": "EVALUATION", "title": "next", "priority": "LOW"})

	if got := d.ok("POST", "/journal/agent-space/"+space+"/executions", daIn{"taskId": high})["executions"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	d.invalid("POST", "/v1/agentspaces/"+space+"/associations/list?nextToken=made-up", daIn{})
}
