package catalog

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// saTeam sends AWS Security Agent requests of one simulator.
type saTeam struct {
	*harness
	t *testing.T
}

func (s saTeam) ok(operation string, input daIn) daIn {
	s.t.Helper()
	r := s.rest(saModel, "POST", "/"+operation, input)
	if r.status/100 != 2 {
		s.t.Fatalf("%s: %d %s", operation, r.status, r.raw)
	}
	return r.body
}

func (s saTeam) refused(status int, code, operation string, input daIn) {
	s.t.Helper()
	expect(s.t, s.rest(saModel, "POST", "/"+operation, input), status, code)
}

func (s saTeam) invalid(operation string, input daIn) {
	s.t.Helper()
	s.refused(400, "ValidationException", operation, input)
}

func (s saTeam) count(kind string) (n int) {
	s.t.Helper()
	if err := s.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind=?", kind).Scan(&n); err != nil {
		s.t.Fatal(err)
	}
	return n
}

func saEntry(name string) daIn {
	return daIn{"name": name, "description": "d", "domain": "all", "evaluation": "e"}
}

func TestSecurityAgentRequirementsFailOneByOne(t *testing.T) {
	s := saTeam{newHarness(t, securityAgent), t}
	pack := func(name, status string) string {
		return str(s.ok("CreateSecurityRequirementPack", daIn{"name": name, "status": status})["packId"])
	}
	first := pack("first", "ENABLED")
	s.refused(409, "ConflictException", "CreateSecurityRequirementPack", daIn{"name": "first"})
	codes := func(out daIn) (text string) {
		for _, item := range out["errors"].([]any) {
			text += fmt.Sprint(item.(daIn)["securityRequirementName"], "=", item.(daIn)["code"], " ")
		}
		return text
	}
	long := strings.Repeat("ü", 81)
	made := s.ok("BatchCreateSecurityRequirements", daIn{"packId": first, "securityRequirements": []any{saEntry("a"), saEntry("a"), saEntry(long), saEntry("b"), saEntry(long[2:])}})
	if got := codes(made); got != "a=ConflictException "+long+"=ValidationException " || len(made["securityRequirements"].([]any)) != 3 {
		t.Fatal(got, made)
	}
	changed := s.ok("BatchUpdateSecurityRequirements", daIn{"packId": first, "securityRequirements": []any{daIn{"name": "c", "domain": "x"}, daIn{"name": "a", "remediation": "r"}, daIn{"name": "b", "domain": ""}}})
	if got := codes(changed); got != "c=ResourceNotFoundException b=ValidationException " || fmt.Sprint(changed["updatedSecurityRequirementNames"]) != "[a]" {
		t.Fatal(got, changed)
	}
	got := s.ok("BatchGetSecurityRequirements", daIn{"packId": first, "securityRequirementNames": []any{"a", "c"}})
	if a := got["securityRequirements"].([]any)[0].(daIn); a["remediation"] != "r" || a["domain"] != "all" || codes(got) != "c=ResourceNotFoundException " {
		t.Fatal(got)
	}
	// Texts of the allowed lengths can take more than a row holds.
	wide := strings.Repeat("あ", 10000)
	huge := saEntry("huge")
	huge["domain"], huge["evaluation"], huge["remediation"] = wide, wide, wide
	if got := codes(s.ok("BatchCreateSecurityRequirements", daIn{"packId": first, "securityRequirements": []any{huge, saEntry("wide")}})); got != "huge=ValidationException " {
		t.Fatal(got)
	}
	huge["name"] = "wide"
	if got := codes(s.ok("BatchUpdateSecurityRequirements", daIn{"packId": first, "securityRequirements": []any{huge, daIn{"name": "a", "domain": "all"}}})); got != "wide=ValidationException " {
		t.Fatal(got)
	}
	s.ok("BatchDeleteSecurityRequirements", daIn{"packId": first, "securityRequirementNames": []any{"wide"}})
	if gone := s.ok("BatchDeleteSecurityRequirements", daIn{"packId": first, "securityRequirementNames": []any{"b", "b", long[2:]}}); codes(gone) != "b=ResourceNotFoundException " || s.count(saRequirementKind) != 1 {
		t.Fatal(gone)
	}

	// fill gives a pack n more requirements, copies of the first one.
	fill := func(pack string, n int) {
		if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
			INSERT INTO aws_catalog_resources SELECT service, region, kind, ?, ?||i, 'k'||i, arn||?||i, document, tags, 1000+i, 1 FROM aws_catalog_resources, n WHERE kind=? AND name='a'`,
			n, pack, pack, pack, saRequirementKind); err != nil {
			t.Fatal(err)
		}
	}
	// A quota refuses all of the batch, not the entries that are over it.
	fill(first, 28)
	s.refused(402, "ServiceQuotaExceededException", "BatchCreateSecurityRequirements", daIn{"packId": first, "securityRequirements": []any{saEntry("y"), saEntry("z")}})
	s.ok("BatchCreateSecurityRequirements", daIn{"packId": first, "securityRequirements": []any{saEntry("z")}})
	for i := range 3 {
		fill(pack(fmt.Sprint("more", i), "ENABLED"), 30)
	}
	last, spare := pack("last", "ENABLED"), pack("spare", "DISABLED")
	fill(last, 29)
	s.ok("BatchCreateSecurityRequirements", daIn{"packId": spare, "securityRequirements": []any{saEntry("y"), saEntry("z")}})
	// 149 are enabled. The two of the spare pack are too many.
	s.invalid("UpdateSecurityRequirementPack", daIn{"packId": spare, "status": "ENABLED"})
	s.ok("BatchCreateSecurityRequirements", daIn{"packId": last, "securityRequirements": []any{saEntry("z")}})
	s.refused(402, "ServiceQuotaExceededException", "BatchCreateSecurityRequirements", daIn{"packId": pack("empty", "ENABLED"), "securityRequirements": []any{saEntry("y")}})
	s.ok("UpdateSecurityRequirementPack", daIn{"packId": first, "status": "DISABLED"})
	s.ok("UpdateSecurityRequirementPack", daIn{"packId": spare, "status": "ENABLED"})
	s.invalid("UpdateSecurityRequirementPack", daIn{"packId": first, "status": "ENABLED"})
	disabled := s.ok("ListSecurityRequirementPacks", daIn{"filter": daIn{"status": "DISABLED"}})["securityRequirementPackSummaries"].([]any)
	if managed := s.ok("ListSecurityRequirementPacks", daIn{"filter": daIn{"managementType": "AWS_MANAGED"}}); len(disabled) != 1 || len(managed["securityRequirementPackSummaries"].([]any)) != 0 {
		t.Fatal(disabled, managed)
	}
	s.ok("DeleteSecurityRequirementPack", daIn{"packId": last})
	if n := s.count(saRequirementKind); n != 122 {
		t.Fatalf("%d requirements after the deletion of a pack", n)
	}
	s.refused(404, "ResourceNotFoundException", "ListSecurityRequirements", daIn{"packId": last})
}

func TestSecurityAgentSpaceTakesItsContentAlong(t *testing.T) {
	s := saTeam{newHarness(t, securityAgent), t}
	space := str(s.ok("CreateAgentSpace", daIn{"name": "shop"})["agentSpaceId"])
	application, other := str(s.ok("CreateApplication", daIn{})["applicationId"]), str(s.ok("CreateApplication", daIn{})["applicationId"])
	file := func(kind, name string, content []byte) daIn {
		return daIn{"agentSpaceId": space, "artifactType": kind, "fileName": name, "artifactContent": base64.StdEncoding.EncodeToString(content)}
	}
	big := make([]byte, saArtifactBytes)
	picture := str(s.ok("AddArtifact", file("PNG", "x.png", big))["artifactId"])
	note := str(s.ok("AddArtifact", file("MD", "x.md", []byte("# ü")))["artifactId"])
	contents := func(id string) any {
		return lookupPath(s.ok("GetArtifact", daIn{"agentSpaceId": space, "artifactId": id}), "artifact.contents")
	}
	if contents(note) != "# ü" || contents(picture) != base64.StdEncoding.EncodeToString(big) {
		t.Fatal("the content of an artifact changed")
	}
	for name, input := range map[string]daIn{
		"large picture":  file("PNG", "x.png", append(big, 0)),
		"large text":     file("TXT", "x.txt", big[:saTextBytes+1]),
		"empty":          file("PDF", "x.pdf", nil),
		"no text":        file("JSON", "x.json", []byte{0xff}),
		"parent folder":  file("MD", "../x.md", []byte("x")),
		"parent":         file("MD", "..", []byte("x")),
		"windows folder": file("MD", `a\x.md`, []byte("x")),
	} {
		if r := s.rest(saModel, "POST", "/AddArtifact", input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %.200s", name, r.status, r.raw)
		}
	}
	if found := s.ok("BatchGetArtifactMetadata", daIn{"agentSpaceId": space, "artifactIds": []any{note, "unknown"}})["artifactMetadataList"].([]any); len(found) != 1 {
		t.Fatal(found)
	}

	member := func(application, id, kind string) daIn {
		return daIn{"applicationId": application, "agentSpaceId": space, "membershipId": id, "memberType": kind}
	}
	ana := member(application, "ana", "USER")
	ana["config"] = daIn{"user": daIn{"role": "MEMBER"}}
	s.ok("CreateMembership", ana)
	s.refused(409, "ConflictException", "CreateMembership", ana)
	s.ok("CreateMembership", member(other, "ops", "GROUP"))
	s.refused(404, "ResourceNotFoundException", "CreateMembership", member("unknown", "bob", "USER"))
	s.refused(404, "ResourceNotFoundException", "DeleteMembership", member(application, "ana", "GROUP"))
	s.refused(404, "ResourceNotFoundException", "ListMemberships", daIn{"applicationId": "unknown", "agentSpaceId": space})
	ana["memberType"], ana["membershipId"] = "GROUP", "admins"
	s.invalid("CreateMembership", ana)
	listed := func(application, kind string) int {
		return len(s.ok("ListMemberships", daIn{"applicationId": application, "agentSpaceId": space, "memberType": kind})["membershipSummaries"].([]any))
	}
	if a, b, c := listed(application, "ALL"), listed(application, "GROUP"), listed(other, "GROUP"); a != 1 || b != 0 || c != 1 {
		t.Fatal(a, b, c)
	}
	mine := s.ok("ListMemberships", daIn{"applicationId": application, "agentSpaceId": space})["membershipSummaries"].([]any)[0].(daIn)
	if mine["agentSpaceId"] != space || mine["createdBy"] == nil {
		t.Fatal(mine)
	}
	s.invalid("ListMemberships", daIn{"applicationId": application, "agentSpaceId": space, "maxResults": 0})
	stored := url.PathEscape("arn:aws:securityagent:us-east-1:000000000000:agent-space/" + space + "/membership/ana")
	expect(t, s.rest(saModel, "POST", "/tags/"+stored, daIn{"tags": daIn{"a": "b"}}), 400, "ValidationException")
	// An application has 100 groups in all of its spaces.
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<99)
		INSERT INTO aws_catalog_resources SELECT service, region, kind, 'elsewhere', id||i, name||i, arn||i, document, tags, 1000+i, 1 FROM aws_catalog_resources, n WHERE id='ops'`); err != nil {
		t.Fatal(err)
	}
	s.refused(402, "ServiceQuotaExceededException", "CreateMembership", member(other, "more", "GROUP"))
	s.ok("CreateMembership", member(application, "more", "GROUP"))
	s.ok("DeleteMembership", member(application, "more", "GROUP"))
	s.ok("DeleteApplication", daIn{"applicationId": other})
	if n := s.count(saMemberKind); n != 1 {
		t.Fatalf("%d memberships after the deletion of an application", n)
	}

	s.ok("DeleteAgentSpace", daIn{"agentSpaceId": space})
	var bodies int
	if err := s.db.QueryRow("SELECT count(*) FROM aws_security_agent_artifacts").Scan(&bodies); err != nil || bodies+s.count(saMemberKind)+s.count(saArtifactKind) != 0 {
		t.Fatal(bodies, err)
	}
	s.refused(404, "ResourceNotFoundException", "AddArtifact", file("MD", "x.md", []byte("x")))
}

func TestSecurityAgentReferences(t *testing.T) {
	s := saTeam{newHarness(t, securityAgent), t}
	const role, instance = "arn:aws:iam::000000000000:role/web", "arn:aws:sso:::instance/ssoins-0123456789abcdef"
	s.refused(400, "ValidationException", "CreateApplication", daIn{"idcInstanceArn": instance})
	for i, region := range []string{"us-west-2", "us-east-1"} {
		if _, err := s.db.Exec(`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation) VALUES('sso-admin',?,'instance','','i','i',?,'{}','{}',?,1)`, region, fmt.Sprint(instance, i), 900+i); err != nil {
			t.Fatal(err)
		}
	}
	s.invalid("CreateApplication", daIn{"idcInstanceArn": instance + "0"})
	application := str(s.ok("CreateApplication", daIn{"idcInstanceArn": instance + "1", "roleArn": role})["applicationId"])
	got := s.ok("GetApplication", daIn{"applicationId": application})
	if lookupPath(got, "idcConfiguration.idcInstanceArn") != instance+"1" || !strings.HasSuffix(str(got["domain"]), ".invalid") {
		t.Fatal(got)
	}
	resources := func(member, arn string) daIn {
		return daIn{"name": "shop", "awsResources": daIn{member: []any{arn}}}
	}
	for name, input := range map[string]daIn{
		"key":         {"name": "shop", "kmsKeyId": "alias/a"},
		"domain":      {"name": "shop", "targetDomainIds": []any{"d"}},
		"no name":     {"name": ""},
		"role":        resources("iamRoles", "web"),
		"wrong kind":  resources("lambdaFunctionArns", role),
		"no resource": resources("s3Buckets", "arn:aws:s3:::"),
		"subnet":      {"name": "shop", "awsResources": daIn{"vpcs": []any{daIn{"vpcArn": "subnet-0123456789abcdef0"}}}},
	} {
		if r := s.rest(saModel, "POST", "/CreateAgentSpace", input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	network := daIn{"vpcArn": "vpc-0123456789abcdef0", "subnetArns": []any{"arn:aws:ec2:us-east-1:000000000000:subnet/subnet-0123456789abcdef0"}}
	s.ok("CreateAgentSpace", daIn{"name": "network", "awsResources": daIn{"vpcs": []any{network}}})
	space := str(s.ok("CreateAgentSpace", resources("iamRoles", role))["agentSpaceId"])
	arn := "arn:aws:securityagent:us-east-1:000000000000:agent-space/" + space
	if got := s.ok("BatchGetAgentSpaces", daIn{"agentSpaceIds": []any{"unknown", space}}); fmt.Sprint(got["notFound"]) != "[unknown]" || len(got["agentSpaces"].([]any)) != 1 {
		t.Fatal(got)
	}
	for _, call := range []struct {
		denied, operation string
		input             daIn
	}{
		{"iam:PassRole " + role, "UpdateAgentSpace", daIn{"agentSpaceId": space, "awsResources": daIn{"iamRoles": []any{role}}}},
		{"iam:PassRole " + role, "UpdateApplication", daIn{"applicationId": application, "roleArn": role}},
		{"securityagent:BatchGetAgentSpaces " + arn, "BatchGetAgentSpaces", daIn{"agentSpaceIds": []any{arn}}},
		{"securityagent:ListArtifacts " + arn, "ListArtifacts", daIn{"agentSpaceId": space}},
		{"securityagent:TagResource", "CreateAgentSpace", daIn{"name": "tagged", "tags": daIn{"a": "b"}}},
	} {
		s.policy.deny = map[string]bool{call.denied: true}
		s.refused(403, "AccessDeniedException", call.operation, call.input)
	}
	s.policy.deny = nil
	s.refused(501, "UnknownOperationException", "StartPentestJob", daIn{"agentSpaceId": space, "pentestId": "p"})
}
