package catalog

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestContinuumPackageIdentity(t *testing.T) {
	// https://semver.org/#spec-item-11
	ordered := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0", "1.9.0", "1.10.0"}
	for i := 1; i < len(ordered); i++ {
		if slices.Compare(continuumSemVer(ordered[i-1]), continuumSemVer(ordered[i])) >= 0 {
			t.Fatalf("%s must be earlier than %s", ordered[i-1], ordered[i])
		}
	}
	for _, c := range []struct {
		purl, ecosystem, name, version, versions string
		want                                     bool
	}{
		{"pkg:npm/lodash@4.17.21", "npm", "lodash", "", "", true},
		{"pkg:npm/lodash@4.17.21", "npm", "lodash", "4.17.20", "", false},
		{"pkg:npm/lodash@4.17.21", "npm", "lodash", "", ">=4.0, <4.17.21", false},
		{"pkg:npm/lodash@4.17.21", "npm", "lodash", "", ">4,<=4.17.21", true},
		{"pkg:npm/lodash@4.17.21", "cargo", "lodash", "", "", false},
		{"pkg:npm/JSONStream@1.3.5", "npm", "jsonstream", "", "", false},
		{"pkg:npm/%40angular/core@17.0.0?a=b#c", "npm", "@angular/core", "17.0.0", "", true},
		{"pkg:pypi/Typing_Extensions@4.0rc1", "pypi", "typing.extensions", "", "<4.0", true},
		{"pkg:golang/github.com/gin-gonic/gin@v1.9.1", "golang", "github.com/Gin-Gonic/gin", "", "=1.9.1", true},
		{"pkg:nuget/Newtonsoft.Json@13.0.0.1", "nuget", "newtonsoft.json", "", ">13", true},
		{"pkg:maven/org.apache/commons@1.0", "maven", "org.apache:commons", "1.0", "", true},
		{"pkg:gem/rails@7.1.0", "gem", "rails", "7.1", "", false},
		{"pkg:pypi/django@4.2", "pypi", "django", "4.2.0", "", true},
		{"pkg:golang/golang.org/x/net@v0.30.0", "golang", "golang.org/x/net", "0.30.0", "", true},
		{"pkg:npm/lodash@4.17.21+build", "npm", "lodash", "4.17.21", "", true},
		{"pkg:pypi/torch@2.0.0%2Bcpu", "pypi", "torch", "2.0.0", "", true},
		{"pkg:pypi/torch@2.0.0%2Bcpu", "pypi", "torch", "", "<=2.0.0", true},
		{"pkg:pypi/torch@2.0.0%2Bcpu", "pypi", "torch", "", ">2.0.0", false},
		{"pkg:pypi/torch@2.0.0%2Bcpu", "pypi", "torch", "2.0.0+cu118", "", false},
		{"pkg:pypi/torch@2.0.0%2Bcpu", "pypi", "torch", "", "=2.0.0+cu118", false},
		{"pkg:pypi/torch@2.0.0", "pypi", "torch", "2.0.0+cpu", "", false},
		{"pkg:pypi/torch@2.0.0%2Bcpu", "pypi", "torch", "", "=2.0.0+cpu", true},
	} {
		p, err := continuumPurl(c.purl)
		if err != nil {
			t.Fatal(c.purl, err)
		}
		id, err := continuumIdentify("package", map[string]any{"ecosystem": c.ecosystem, "name": c.name, "version": c.version, "versionRange": c.versions})
		if err != nil || id.covers(p) != c.want {
			t.Fatalf("%s covered by %+v: want %v, %v", c.purl, c, c.want, err)
		}
	}
	for _, purl := range []string{"pkg:deb/debian/curl@7.0", "pkg:npm/lodash", "pkg:npm/lodash@", "pkg:npm/lodash@latest", "pkg:npm/a/b@1.0.0", "pkg:maven/commons@1.0", "pkg:pypi/%zz@1.0", "pkg:cargo/a@1.0.0.0",
		"pkg:npm/lodash@4.17.20@4.17.21", "pkg:npm/lodash%20@4.17.21", "pkg:npm/lodash@1", "pkg:npm/lodash@01.2.3", "pkg:pypi/foo%2Fbar@1.0", "pkg:maven/a/b/c@1.0", "pkg:gem/rails@7 1"} {
		if p, err := continuumPurl(purl); err == nil {
			t.Fatalf("%s was read as %+v", purl, p)
		}
	}
	for _, bad := range []map[string]any{{"ecosystem": "deb", "name": "curl"}, {"ecosystem": "maven", "name": "commons"}, {"ecosystem": "gem", "name": "rails", "versionRange": ">1"},
		{"ecosystem": "npm", "name": "a", "versionRange": "^1.0"}, {"ecosystem": "npm", "name": "a", "versionRange": "1.0"}, {"ecosystem": "npm", "name": "a", "versionRange": ">1,"}, {"ecosystem": "npm", "name": "a", "version": "1.0.0", "versionRange": ">1"},
		{"ecosystem": "npm", "name": "a ", "version": "1.0.0"}, {"ecosystem": "npm", "name": "a", "version": "latest"}} {
		if _, err := continuumIdentify("package", bad); err == nil {
			t.Fatalf("%v was accepted", bad)
		}
	}
}

// continuumTeam is a harness with the shortest names for the requests here.
type continuumTeam struct {
	*harness
	tokens int
}

func (h *continuumTeam) ok(method, path string, input any) map[string]any {
	h.t.Helper()
	r := h.rest(continuumModel, method, "/supplychain/"+path, input)
	if r.status >= 300 {
		h.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r.body
}

func (h *continuumTeam) refused(method, path string, input any, status int, code string) string {
	h.t.Helper()
	r := h.rest(continuumModel, method, "/supplychain/"+path, input)
	expect(h.t, r, status, code)
	return r.raw
}

// west sends a request to the other Region that has the preview.
func (h *continuumTeam) west(method, path, body string) reply {
	h.engine.cfg.Regions = []string{"us-east-1", "ap-northeast-1", "us-west-2"}
	request := httptest.NewRequest(method, "/supplychain/"+path, strings.NewReader(body))
	sign(request, "continuum", "us-west-2")
	return h.do(request)
}

// want asks for a decision and compares "evaluated enforcement mode reason"
// and the kinds of the evidence. It returns the ID of the decision.
func (h *continuumTeam) want(purl, want string) string {
	h.t.Helper()
	h.tokens++
	d := h.ok("POST", "package-decisions", map[string]any{"purl": purl, "clientToken": fmt.Sprint("t", h.tokens)})
	id := str(d["decisionId"])
	got := strings.Join([]string{str(d["evaluatedAction"]), str(d["enforcementAction"]), str(d["enforcementMode"]), str(d["reason"])}, " ")
	for _, item := range h.ok("GET", "package-decisions/"+id+"/evidence", nil)["evidence"].([]any) {
		for kind := range item.(map[string]any) {
			got += " " + kind
		}
	}
	if got != want {
		h.t.Fatalf("%s: got %s, want %s", purl, got, want)
	}
	return id
}

func continuumTestRule(id, mode string, conditions ...any) map[string]any {
	return map[string]any{"ruleId": id, "enforcementMode": mode, "denyWhen": map[string]any{"allOf": conditions}}
}

func continuumWhen(signal, operator, member string, value any) map[string]any {
	c := map[string]any{"signal": signal, "operator": operator}
	if member != "" {
		c["value"] = map[string]any{member: value}
	}
	return c
}

func continuumNamed(name string) map[string]any {
	return map[string]any{"ecosystem": "npm", "name": name}
}

func newContinuumTeam(t *testing.T) *continuumTeam {
	h := &continuumTeam{harness: newHarness(t, continuum)}
	path := filepath.Join(t.TempDir(), "packages.json")
	load := func(content string) (*ContinuumPackages, error) {
		_ = os.WriteFile(path, []byte(content), 0o600)
		return LoadContinuumPackages(path)
	}
	affected := func(name string) string { return `"affected":[{"ecosystem":"npm","name":"` + name + `"}]}` }
	for _, bad := range []string{`{}`, `{"vulnerabilities":[{"id":"A"}]}`, `{"vulnerabilities":[{"id":"A","severity":"NONE",` + affected("a") + `]}`, `{"vulnerabilities":[{"id":"A","cvss":9,` + affected("a") + `]}`,
		`{"vulnerabilities":[{"id":"A",` + affected("a") + `,{"id":"A",` + affected("b") + `]}`, `{"vulnerabilities":[{"id":"A","affected":[{"ecosystem":"npm","name":"a","versionRange":"~1"}]}]}`} {
		if _, err := load(bad); err == nil {
			t.Fatalf("%s was accepted", bad)
		}
	}
	data, err := load(`{"vulnerabilities":[{"id":"MAL-1","malicious":true,` + affected("evil") + `,{"id":"CVE-1","severity":"HIGH","kev":true,"cwes":[79],` + affected("rated") + `,
		{"id":"CVE-2","severity":"LOW",` + affected("rated") + `,{"id":"CVE-3","severity":"UNTRIAGED",` + affected("fresh") + `,{"id":"CVE-4",` + affected("unrated") + `]}`)
	if err != nil {
		t.Fatal(err)
	}
	h.engine.cfg.ContinuumPackages = data
	return h
}

func TestContinuumDecisions(t *testing.T) {
	h := newContinuumTeam(t)
	const nothing, denied, malicious = "ALLOW ALLOW NONE NO_DENY_MATCH", "DENY DENY ENFORCE POLICY_RULE_MATCHED", "DENY DENY ENFORCE MALICIOUS_PACKAGE mandatoryBaseline"
	h.want("pkg:npm/unknown@1.0.0", nothing)
	h.want("pkg:npm/rated@1.0.0", nothing)
	first := h.want("pkg:npm/evil@1.0.0", malicious)

	high := continuumWhen("INSPECTOR_SEVERITY", "AT_LEAST", "severity", "HIGH")
	policy := map[string]any{"name": "p", "rules": []any{continuumTestRule("severe", "AUDIT", high)}}
	id := str(h.ok("POST", "policies", map[string]any{"policy": policy})["id"])
	h.want("pkg:npm/rated@1.0.0", "DENY ALLOW AUDIT POLICY_RULE_MATCHED policyRuleMatch")
	// The highest rating counts, no rating matches nothing.
	for _, c := range []struct {
		condition map[string]any
		matches   []string
	}{
		{continuumWhen("INSPECTOR_SEVERITY", "EQUALS", "severity", "LOW"), nil},
		{continuumWhen("INSPECTOR_SEVERITY", "NOT_EQUALS", "severity", "LOW"), []string{"rated", "fresh"}},
		{continuumWhen("INSPECTOR_SEVERITY", "AT_LEAST", "severity", "LOW"), []string{"rated"}},
		{continuumWhen("INSPECTOR_SEVERITY", "IN", "stringSet", []any{"UNTRIAGED", "LOW"}), []string{"fresh"}},
		{continuumWhen("KEV", "PRESENT", "", nil), []string{"rated"}},
		{continuumWhen("PACKAGE_IDENTITY", "MATCHES", "packageIdentity", continuumNamed("unrated")), []string{"unrated"}},
	} {
		h.ok("DELETE", "policies/"+id, nil)
		id = str(h.ok("POST", "policies", map[string]any{"policy": map[string]any{"name": "p", "rules": []any{continuumTestRule("one", "ENFORCE", c.condition)}}})["id"])
		for _, name := range []string{"rated", "fresh", "unrated"} {
			want := nothing
			if slices.Contains(c.matches, name) {
				want = denied + " policyRuleMatch"
			}
			h.want("pkg:npm/"+name+"@1.0.0", want)
		}
	}
	h.ok("DELETE", "policies/"+id, nil)
	kev := continuumWhen("KEV", "PRESENT", "", nil)
	policy["rules"] = []any{continuumTestRule("severe", "ENFORCE", high), continuumTestRule("exploited", "AUDIT", kev),
		// Every condition of a rule must hold.
		continuumTestRule("first", "ENFORCE", kev, continuumWhen("PACKAGE_IDENTITY", "MATCHES", "packageIdentity", continuumNamed("other"))),
		continuumTestRule("last", "ENFORCE", continuumWhen("PACKAGE_IDENTITY", "MATCHES", "packageIdentity", continuumNamed("other")), kev),
		// The team can give a rule the ID of the baseline's rule.
		continuumTestRule("malicious-package", "ENFORCE", continuumWhen("PACKAGE_IDENTITY", "MATCHES", "packageIdentity", continuumNamed("evil")))}
	arn := str(h.ok("POST", "policies", map[string]any{"policy": policy})["arn"])

	// An exception lifts only the rules and the package that it names.
	lift := func(policy, rule, name string) {
		t.Helper()
		h.ok("POST", "policy-exceptions", map[string]any{"exception": map[string]any{"name": "e", "policyArn": policy, "ruleIds": []any{rule}, "package": continuumNamed(name), "justification": "j", "expiresAt": h.now.Add(time.Hour)}})
	}
	lift(arn, "severe", "evil")
	h.want("pkg:npm/rated@1.0.0", denied+" policyRuleMatch policyRuleMatch")
	lift(arn, "severe", "rated")
	h.want("pkg:npm/rated@1.0.0", "DENY ALLOW AUDIT POLICY_RULE_MATCHED policyRuleMatch policyRuleMatch policyException")
	h.want("pkg:npm/evil@1.0.0", malicious+" policyRuleMatch")
	lift(arn, "malicious-package", "evil")
	h.want("pkg:npm/evil@1.0.0", malicious+" policyRuleMatch policyException")
	lift("arn:aws:continuum:us-east-1:000000000000:supply-chain-managed-policy/malicious", "malicious-package", "evil")
	h.want("pkg:npm/evil@1.0.0", nothing+" mandatoryBaseline policyRuleMatch policyException policyException")
	h.now = h.now.Add(time.Hour)
	last := h.want("pkg:npm/evil@1.0.0", malicious+" policyRuleMatch")

	// A decision keeps its result, is listed newest first and ends after 45 days.
	if got := h.ok("GET", "package-decisions/"+first, nil); got["reason"] != "MALICIOUS_PACKAGE" || got["completedAt"] != "2026-11-06T12:00:00.000Z" {
		t.Fatal(got)
	}
	page := h.ok("GET", "package-decisions?maxResults=1&completedAfter="+h.now.Format(time.RFC3339), nil)
	if listed := page["decisions"].([]any); len(listed) != 1 || listed[0].(map[string]any)["decisionId"] != last || page["nextToken"] != nil {
		t.Fatal(page)
	}
	seen, next, oldest := 0, "", ""
	for more := true; more; {
		page = h.ok("GET", "package-decisions?maxResults=7&completedBefore="+h.now.Format(time.RFC3339)+next, nil)
		for _, item := range page["decisions"].([]any) {
			seen, oldest = seen+1, str(item.(map[string]any)["canonicalPurl"])
		}
		next = "&nextToken=" + str(page["nextToken"])
		more = page["nextToken"] != nil
	}
	if seen != h.tokens-1 || oldest != "pkg:npm/unknown@1.0.0" {
		t.Fatalf("listed %d of %d decisions up to %s", seen, h.tokens-1, oldest)
	}
	// The number of records stays with the decision after the file is gone.
	for path, want := range map[string]string{first: "1", h.want("pkg:npm/unknown@1.0.0", nothing): "0"} {
		if got := h.rest(continuumModel, "GET", "/supplychain/package-decisions/"+path, nil).header.Get("X-Simulator-Package-Records"); got != want {
			t.Fatalf("%s records of the package, want %s", got, want)
		}
	}
	h.refused("GET", "package-decisions?nextToken=x", nil, 400, "ValidationException")
	h.now = h.now.Add(continuumRetention - time.Hour)
	h.refused("GET", "package-decisions/"+first, nil, 404, "ResourceNotFoundException")
	h.refused("GET", "package-decisions/"+first+"/evidence", nil, 404, "ResourceNotFoundException")
	h.ok("GET", "package-decisions/"+last, nil)
	h.want("pkg:npm/unknown@1.0.0", nothing)
	var kept int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_continuum_decisions").Scan(&kept); err != nil || kept != 3 {
		t.Fatalf("%d decisions are kept after 45 days: %v", kept, err)
	}

	if got := h.ok("GET", "vulnerabilities/CVE-1", nil); got["severity"] != "HIGH" || got["malicious"] != nil || fmt.Sprint(got["cwes"]) != "[79]" {
		t.Fatal(got)
	}
	if got := h.ok("GET", "vulnerabilities/CVE-3", nil); got["severity"] != "UNKNOWN" {
		t.Fatal(got)
	}
	known := map[string]any{"purl": "pkg:npm/unrated@1.0.0", "clientToken": "known"}
	h.ok("POST", "package-decisions", known)
	h.engine.cfg.ContinuumPackages = nil
	if again := h.rest(continuumModel, "POST", "/supplychain/package-decisions", known); again.header.Get("X-Simulator-Package-Records") != "1" {
		t.Fatal("a repeated client token lost the number of records", again.raw)
	}
	h.want("pkg:npm/evil@1.0.0", denied+" policyRuleMatch")
	h.want("pkg:npm/rated@1.0.0", nothing)
	h.refused("GET", "vulnerabilities/CVE-1", nil, 404, "ResourceNotFoundException")

	input := map[string]any{"purl": "pkg:npm/a@1.0.0"}
	h.refused("POST", "package-decisions", input, 400, "ValidationException")
	input["clientToken"] = "same"
	one := h.ok("POST", "package-decisions", input)
	if again := h.ok("POST", "package-decisions", input); again["decisionId"] != one["decisionId"] {
		t.Fatal("a retry made another decision")
	}
	h.refused("POST", "package-decisions", map[string]any{"purl": "pkg:npm/b@1.0.0", "clientToken": "same"}, 400, "ValidationException")
	h.now = h.now.Add(time.Hour)
	if later := h.ok("POST", "package-decisions", input); later["decisionId"] == one["decisionId"] {
		t.Fatal("the client token lived longer than one hour")
	}

	// Another Region has nothing of these, and old decisions make room for new ones.
	expect(t, h.west("GET", "policies/"+arn[strings.LastIndex(arn, "/")+1:], ""), 404, "ResourceNotFoundException")
	expect(t, h.west("GET", "package-decisions/"+str(one["decisionId"]), ""), 404, "ResourceNotFoundException")
	for _, c := range []struct{ rows, bytes, kept int }{{continuumKeptDecisions + 5, 1, continuumKeptDecisions}, {1, continuumDecisionBytes, 1}} {
		if _, err := h.db.Exec(`INSERT INTO aws_continuum_decisions(region,id,token,purl,mode,reason,evidence,records,bytes,completed_ms)
			WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) SELECT 'us-east-1', ?||'-'||i, '', '', 'NONE', 'NO_DENY_MATCH', 'null', 0, ?, ? FROM n`, c.rows, c.bytes, c.bytes, h.now.UnixMilli()); err != nil {
			t.Fatal(err)
		}
		h.want("pkg:npm/unknown@1.0.0", nothing)
		if err := h.db.QueryRow("SELECT count(*) FROM aws_continuum_decisions").Scan(&kept); err != nil || kept != c.kept {
			t.Fatalf("%d decisions are kept, want %d: %v", kept, c.kept, err)
		}
	}
}

func TestContinuumPoliciesAndExceptions(t *testing.T) {
	h := newContinuumTeam(t)
	named := continuumWhen("PACKAGE_IDENTITY", "MATCHES", "packageIdentity", continuumNamed("a"))
	r, s := continuumTestRule("r", "AUDIT", named), continuumTestRule("s", "AUDIT", named)
	enforced, added := continuumTestRule("r", "ENFORCE", named), continuumTestRule("t", "ENFORCE", named)
	policy := func(name string, rules ...any) map[string]any {
		return map[string]any{"policy": map[string]any{"name": name, "rules": rules}, "clientToken": "one"}
	}
	for _, bad := range []map[string]any{
		continuumWhen("MALICIOUS", "PRESENT", "", nil), continuumWhen("KEV", "EQUALS", "severity", "LOW"), continuumWhen("KEV", "PRESENT", "stringValue", "x"),
		continuumWhen("INSPECTOR_SEVERITY", "EQUALS", "stringValue", "LOW"), continuumWhen("INSPECTOR_SEVERITY", "AT_LEAST", "severity", "UNTRIAGED"),
		continuumWhen("INSPECTOR_SEVERITY", "IN", "stringSet", []any{"LOW", "LOW"}), continuumWhen("INSPECTOR_SEVERITY", "IN", "stringSet", []any{"NONE"}), continuumWhen("PACKAGE_IDENTITY", "MATCHES", "", nil),
	} {
		h.refused("POST", "policies", policy("p", continuumTestRule("r", "AUDIT", bad)), 400, "ValidationException")
	}
	h.refused("POST", "policies", policy("p", r, r), 400, "ValidationException")
	ranged := map[string]any{"ecosystem": "npm", "name": "a", "versionRange": "^1.0"}
	if raw := h.refused("POST", "policies", policy("p", continuumTestRule("r", "AUDIT", continuumWhen("PACKAGE_IDENTITY", "MATCHES", "packageIdentity", ranged))), 400, "ValidationException"); !strings.Contains(raw, "1 validation error detected. '^1.0' is not a valid npm package version range.") || !strings.Contains(raw, "/packageIdentity/versionRange") {
		t.Fatal(raw)
	}

	tagged := policy("p", r, s)
	tagged["tags"] = map[string]any{"team": "a"}
	h.policy.deny["continuum:TagResource"] = true
	h.refused("POST", "policies", tagged, 403, "AccessDeniedException")
	delete(h.policy.deny, "continuum:TagResource")
	created := h.ok("POST", "policies", tagged)
	id, arn := str(created["id"]), str(created["arn"])
	if again := h.ok("POST", "policies", policy("p", r, s)); again["id"] != id || lookupPath(again, "tags.team") != "a" {
		t.Fatal(again)
	}
	h.refused("POST", "policies", policy("q", r), 409, "ConflictException")
	second := policy("q", r)
	delete(second, "clientToken")
	h.refused("POST", "policies", second, 400, "ValidationException")
	if listed := h.ok("GET", "policies?maxResults=1", nil); listed["nextToken"] == nil || lookupPath(listed["policies"].([]any)[0].(map[string]any), "policy.id") != id {
		t.Fatal(listed)
	}
	// The console reads the policy inside each item of this list, which is a union.
	resources := h.engine.Describe()[0].Resources
	if list := resources[0].Ops["list"]; list.Items != "policies" || list.ItemMember != "policy" || list.ItemID != "id" || list.ItemName != "name" {
		t.Fatal(list)
	}
	if list := resources[1].Ops["list"]; list.Items != "exceptions" || list.ItemMember != "" || list.ItemID != "id" || list.ItemName != "name" {
		t.Fatal(list)
	}
	if listed := h.ok("GET", "policies?policyType=SERVICE_MANAGED", nil)["policies"].([]any); len(listed) != 1 || lookupPath(listed[0].(map[string]any), "managedPolicy.id") != "malicious" {
		t.Fatal(listed)
	}

	exception := func(name, policy string, rules ...any) map[string]any {
		return map[string]any{"exception": map[string]any{"name": name, "policyArn": policy, "ruleIds": rules, "package": continuumNamed("a"), "justification": "j", "expiresAt": h.now.Add(48 * time.Hour)}}
	}
	until := func(at time.Time) map[string]any {
		e := exception("e", arn, "r")
		e["exception"].(map[string]any)["expiresAt"] = at
		return e
	}
	h.refused("POST", "policy-exceptions", exception("e", arn, "none"), 400, "ValidationException")
	h.refused("POST", "policy-exceptions", exception("e", arn, "r", "r"), 400, "ValidationException")
	west := h.west("POST", "policies", `{"policy":{"name":"p","rules":[{"ruleId":"r","enforcementMode":"AUDIT","denyWhen":{"allOf":[{"signal":"KEV","operator":"PRESENT"}]}}]}}`)
	expect(t, west, 200, "")
	h.refused("POST", "policy-exceptions", exception("e", str(west.body["arn"]), "r"), 404, "ResourceNotFoundException")
	h.refused("POST", "policy-exceptions", until(h.now), 400, "ValidationException")
	h.refused("POST", "policy-exceptions", until(h.now.Add(continuumExceptionLife+time.Second)), 400, "ValidationException")
	first := ""
	for i := range continuumActiveExceptions {
		first = str(h.ok("POST", "policy-exceptions", exception(fmt.Sprint("e", i), arn, "r"))["id"])
	}
	h.refused("POST", "policy-exceptions", exception("e", arn, "r"), 400, "ValidationException")
	other := str(h.ok("POST", "policy-exceptions", exception("e", arn, "s"))["id"])
	h.refused("PATCH", "policy-exceptions/"+other, exception("e", arn, "s", "r"), 400, "ValidationException")
	h.refused("PATCH", "policy-exceptions/"+other, exception("f", arn, "s"), 400, "ValidationException")
	managed := str(h.ok("GET", "managed-policies/malicious", nil)["arn"])
	h.refused("PATCH", "policy-exceptions/"+other, exception("e", managed, "malicious-package"), 400, "ValidationException")
	h.ok("PATCH", "policy-exceptions/"+first, exception("e9", arn, "r"))

	// A rule stays while an active exception names it, and is never removed.
	h.refused("PATCH", "policies/"+id, map[string]any{"policy": policy("p", enforced, s)["policy"]}, 409, "ConflictException")
	h.refused("PATCH", "policies/"+id, map[string]any{"policy": policy("p", r)["policy"]}, 400, "ValidationException")
	h.refused("PATCH", "policies/"+id, map[string]any{"policy": policy("q", r, s)["policy"]}, 400, "ValidationException")
	h.ok("PATCH", "policies/"+id, map[string]any{"policy": policy("p", s, r, added)["policy"]})
	h.now = h.now.Add(48 * time.Hour)
	if got := h.ok("GET", "policy-exceptions/"+first, nil); got["status"] != "EXPIRED" {
		t.Fatal(got)
	}
	if raw := h.refused("PATCH", "policy-exceptions/"+first, exception("e9", arn, "r"), 409, "ConflictException"); !strings.Contains(raw, "Expired policy exception '"+first+"' cannot be updated. Create a new exception instead.") {
		t.Fatal(raw)
	}
	h.ok("PATCH", "policies/"+id, map[string]any{"policy": policy("p", enforced, s, added)["policy"]})
	again := str(h.ok("POST", "policy-exceptions", exception("again", arn, "r"))["arn"])

	// An expired exception stays readable for 45 days; the next create removes its row.
	h.now = h.now.Add(continuumRetention)
	h.refused("GET", "policy-exceptions/"+first, nil, 404, "ResourceNotFoundException")
	expect(t, h.rest(continuumModel, "GET", "/tags/"+strings.ReplaceAll(again, "/", "%2F"), nil), 200, "")
	if listed := h.ok("GET", "policy-exceptions", nil)["exceptions"].([]any); len(listed) != 1 || listed[0].(map[string]any)["name"] != "again" || listed[0].(map[string]any)["status"] != "EXPIRED" {
		t.Fatal(listed)
	}
	// Expired exceptions fill the store. A new one takes the place of the one that expired first.
	if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		SELECT service, region, kind, parent, 'old'||i, name, arn||i, json_set(document, '$.exception.expiresAt', ?), tags, seq+i, generation FROM aws_catalog_resources, n WHERE arn=?`,
		continuumKeptExceptions-1, h.now.Add(-time.Hour).Format(time.RFC3339), again); err != nil {
		t.Fatal(err)
	}
	h.ok("POST", "policy-exceptions", exception("full", arn, "t"))
	expect(t, h.rest(continuumModel, "GET", "/tags/"+strings.ReplaceAll(again, "/", "%2F"), nil), 404, "ResourceNotFoundException")
	kept := str(h.ok("POST", "policy-exceptions", exception("m", managed, "malicious-package"))["id"])
	h.ok("POST", "policy-exceptions", exception("n", arn, "t"))
	h.ok("DELETE", "policies/"+id, nil)
	h.ok("DELETE", "policies/"+id, nil)
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='continuum'").Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("%d rows remain: %v", rows, err)
	}
	h.refused("GET", "policies/"+id, nil, 404, "ResourceNotFoundException")
	h.refused("GET", "managed-policies/other", nil, 404, "ResourceNotFoundException")
	h.ok("DELETE", "policy-exceptions/"+kept, nil)

	request := httptest.NewRequest("GET", "/supplychain/policies", nil)
	sign(request, "continuum", "ap-northeast-1")
	expect(t, h.do(request), 400, "ValidationException")
}
