package catalog

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// AWS Security Agent (securityagent): the configuration that an assessment would
// start from. Applications, agent spaces, memberships, packs of security
// requirements and artifacts are records. No agent runs here: nothing is
// tested, reviewed or modeled, so there is no job, threat or finding, and the
// operations about them answer UnknownOperationException with HTTP 501.
// docs/aws-security-agent.md lists the rules and where they come from.
const saModel = "securityagent"

// The content of an artifact goes with the row of the artifact.
const saSchema = `
CREATE TABLE IF NOT EXISTS aws_security_agent_artifacts(
 artifact TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 body BLOB NOT NULL);`

const (
	// The quotas of the user guide, and "up to 100 groups to an Agent Space".
	saSpaceLimit       = 100
	saPackLimit        = 20
	saRequirementLimit = 30
	saEnabledLimit     = 150
	saGroupLimit       = 100
	// The user guide limits the documents of a design review to 2 MB, and
	// Markdown and text files to 0.5 MB. AddArtifact documents no limit.
	saArtifactBytes = 2 << 20
	saTextBytes     = 1 << 19
	// Bounds of the simulator.
	saArtifactBody     = saArtifactBytes/3*4 + maxRequestBytes
	saApplicationLimit = 20
	saMemberLimit      = 1000
	saArtifactLimit    = 100
	saStoredBytes      = 64 << 20
	saNameLimit        = 256

	saApplicationKind = "application"
	saSpaceKind       = "agentSpace"
	saMemberKind      = "membership"
	saArtifactKind    = "artifact"
	saPackKind        = "securityRequirementPack"
	saRequirementKind = "securityRequirement"

	saARN      = "arn:{partition}:securityagent:{region}:{account}:"
	saSpaceARN = saARN + "agent-space/"
	saPackARN  = saARN + "security-requirement-pack/"
	saEnabled  = "ENABLED"
)

// saErrors are the exceptions of the operations whose model lists any. The
// operations on applications, agent spaces, memberships and tags list none.
var saErrors = []string{"ValidationException", "InternalServerException", "ResourceNotFoundException", "ConflictException", "AccessDeniedException", "ServiceQuotaExceededException"}

var saMember = regexp.MustCompile(`^[A-Za-z0-9._@+=,-]+$`)

var securityAgent = &Service{
	Model: saModel, Title: "AWS Security Agent", IAMPrefix: saModel, Issues: []int{191},
	Resources: []*Resource{
		{Kind: saApplicationKind, Shape: "GetApplicationResponse", Summary: "ApplicationSummary", ARN: saARN + "application/{id}", ID: "uuid", IDMember: "applicationId", NameMember: "applicationName",
			IdentityOnly: true, Limit: saApplicationLimit, TagOnCreate: "TagResource", Beside: []string{"idcInstanceArn"},
			Generate: map[string]any{"applicationName": "AWS Security Agent"}, InitDocument: saInitApplication, CheckCreate: saIdentityCenter},
		{Kind: saSpaceKind, Shape: "AgentSpace", Summary: "AgentSpaceSummary", ARN: saSpaceARN + "{id}", ID: "uuid:as-", IDMember: "agentSpaceId", NameMember: "name",
			IdentityOnly: true, Limit: saSpaceLimit, Cascade: true, TagOnCreate: "TagResource", Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now"}},
		// AWS gives a membership, an artifact and a requirement no ARN: these are
		// identities of the store only.
		{Kind: saMemberKind, Shape: "MembershipSummary", ARN: saSpaceARN + "{parent}/membership/{id}", ID: "name", IDMember: "membershipId", NameMember: "membershipId", Parent: saSpaceKind, ParentMember: "agentSpaceId",
			IdentityOnly: true, Unique: true, Limit: saMemberLimit, Generate: map[string]any{"agentSpaceId": "$parentId", "createdAt": "$now", "updatedAt": "$now"}, CheckCreate: saMemberFits},
		{Kind: saArtifactKind, Shape: "ArtifactMetadataItem", Summary: "ArtifactSummary", ARN: saSpaceARN + "{parent}/artifact/{id}", ID: "uuid", IDMember: "artifactId", Parent: saSpaceKind, ParentMember: "agentSpaceId",
			IdentityOnly: true, Limit: saArtifactLimit},
		{Kind: saPackKind, Shape: "GetSecurityRequirementPackOutput", Summary: "SecurityRequirementPackSummary", ARN: saPackARN + "{id}", ID: "uuid", IDMember: "packId", NameMember: "name",
			IdentityOnly: true, Unique: true, Limit: saPackLimit, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"status": saEnabled, "managementType": "CUSTOMER_MANAGED", "createdAt": "$now", "updatedAt": "$now"}},
		{Kind: saRequirementKind, Shape: "BatchGetSecurityRequirementResult", Summary: "SecurityRequirementSummary", ARN: saPackARN + "{parent}/requirement/{id}", ID: "uuid", NameMember: "name", Parent: saPackKind, ParentMember: "packId",
			Limit: saRequirementLimit},
	},
	Ops: []Op{
		{Name: "CreateApplication", Kind: Create, Resource: saApplicationKind, AuthorizeResource: saAnyResource, PassRoles: []string{"roleArn"}, Check: saCheckApplication},
		{Name: "GetApplication", Kind: Read, Resource: saApplicationKind, Lookup: "applicationId"},
		{Name: "ListApplications", Kind: List, Resource: saApplicationKind, ListRequiresWildcard: true},
		{Name: "UpdateApplication", Kind: Update, Resource: saApplicationKind, Lookup: "applicationId", Fields: []string{"roleArn"}, PassRoles: []string{"roleArn"}, Check: saCheckApplication},
		{Name: "DeleteApplication", Kind: Delete, Resource: saApplicationKind, Lookup: "applicationId", Record: saDeleteMembers},

		{Name: "CreateAgentSpace", Kind: Create, Resource: saSpaceKind, AuthorizeResource: saAnyResource, PassRoles: []string{"awsResources.iamRoles[]"}, Check: saCheckSpace},
		{Name: "BatchGetAgentSpaces", Kind: List, Resource: saSpaceKind, Names: "agentSpaceIds", Failures: "notFound", AuthorizeEach: saNamedSpaces, Check: saCheckNamedSpaces},
		{Name: "ListAgentSpaces", Kind: List, Resource: saSpaceKind, ListRequiresWildcard: true},
		{Name: "UpdateAgentSpace", Kind: Update, Resource: saSpaceKind, Lookup: "agentSpaceId", Fields: []string{"name", "description", "awsResources", "targetDomainIds", "codeReviewSettings"},
			PassRoles: []string{"awsResources.iamRoles[]"}, Check: saCheckSpace, Touch: []string{"updatedAt"}},
		{Name: "DeleteAgentSpace", Kind: Delete, Resource: saSpaceKind, Lookup: "agentSpaceId"},

		{Name: "CreateMembership", Kind: Create, Resource: saMemberKind, Parent: "agentSpaceId", AuthorizeParent: true, Check: saCheckMember, Record: saRecordCaller},
		{Name: "ListMemberships", Kind: List, Resource: saMemberKind, Parent: "agentSpaceId", Described: true, Handle: agentReads(saSpaceKind, "agentSpaceId", saListMembers)},
		{Name: "DeleteMembership", Kind: Delete, Resource: saMemberKind, Parent: "agentSpaceId", Lookup: "membershipId", AuthorizeParent: true, Match: []string{"applicationId", "memberType"},
			Accept: []string{"applicationId"}, Offer: []string{"applicationId"}},

		{Name: "CreateSecurityRequirementPack", Kind: Create, Resource: saPackKind, AuthorizeResource: saAnyResource, Check: saCheckPack},
		{Name: "GetSecurityRequirementPack", Kind: Read, Resource: saPackKind, Lookup: "packId"},
		{Name: "ListSecurityRequirementPacks", Kind: List, Resource: saPackKind, ListRequiresWildcard: true, Accept: []string{"filter"}, Keep: saPackListed},
		{Name: "UpdateSecurityRequirementPack", Kind: Update, Resource: saPackKind, Lookup: "packId", Fields: []string{"name", "description", "status"}, Touch: []string{"updatedAt"},
			Check: saCheckPack, CheckUpdate: func(tx querier, _, next row) error { return saWithinEnabled(tx, next) }},
		{Name: "DeleteSecurityRequirementPack", Kind: Delete, Resource: saPackKind, Lookup: "packId"},

		{Name: "BatchCreateSecurityRequirements", Kind: Native, Handle: saChanges("securityRequirements", "securityRequirements", saCreateRequirement)},
		{Name: "BatchGetSecurityRequirements", Kind: Native, Handle: agentReads(saPackKind, "packId", saBatch("securityRequirementNames", "securityRequirements", saGetRequirement))},
		{Name: "BatchUpdateSecurityRequirements", Kind: Native, Handle: saChanges("securityRequirements", "updatedSecurityRequirementNames", saUpdateRequirement)},
		{Name: "BatchDeleteSecurityRequirements", Kind: Native, Handle: saChanges("securityRequirementNames", "deletedSecurityRequirementNames", saDeleteRequirement)},
		{Name: "ListSecurityRequirements", Kind: List, Resource: saRequirementKind, Parent: "packId", AuthorizeParent: true},

		{Name: "AddArtifact", Kind: Native, BodyLimit: saArtifactBody, Check: saCheckArtifact, Handle: saWrites(saSpaceKind, "agentSpaceId", saAddArtifact)},
		{Name: "GetArtifact", Kind: Read, Resource: saArtifactKind, Parent: "agentSpaceId", Lookup: "artifactId", Described: true, Handle: agentReads(saSpaceKind, "agentSpaceId", saGetArtifact)},
		{Name: "ListArtifacts", Kind: List, Resource: saArtifactKind, Parent: "agentSpaceId", AuthorizeParent: true},
		{Name: "BatchGetArtifactMetadata", Kind: Native, Handle: agentReads(saSpaceKind, "agentSpaceId", saArtifactMetadata)},
		{Name: "DeleteArtifact", Kind: Delete, Resource: saArtifactKind, Parent: "agentSpaceId", Lookup: "artifactId", AuthorizeParent: true},

		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: agentTagged},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: agentTagged},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: agentTagged},
	},
	Bounds: []string{
		"Applications, agent spaces, memberships, security requirement packs and artifacts are records. No agent runs: nothing is tested, reviewed or modeled, and no requirement is evaluated. Penetration tests, code reviews, threat models, their jobs, threats and findings, target domains, integrations, private connections and the import of requirements are not served, so no assessment state or finding is ever reported.",
		"Only customer managed packs exist. The packs that AWS manages, and their requirements, are not here: a list with the filter AWS_MANAGED is empty.",
		"Refused: kmsKeyId and defaultKmsKeyId (nothing is encrypted with a customer key) and targetDomainIds (no target domain exists here). awsResources and codeReviewSettings are recorded only: the form of each ARN, or of the ID of a VPC, subnet or security group, is checked, but not that the resource exists. A roleArn is checked for its form only, not that the role exists; it and each entry of iamRoles need iam:PassRole.",
		"idcInstanceArn must be an IAM Identity Center instance of the simulator in the same Region when it is set; an application keeps the ARN if the instance is deleted later. No Identity Center application is made, nobody signs in, and a membership gives no access. A membership is not looked up in an identity store, so it has no metadata. A group takes no config.",
		"The name of an application is always AWS Security Agent, and its domain is a name under simulator.invalid that leads nowhere. Deleting an application deletes its memberships.",
		"In a batch of requirements, an entry that is not valid, that takes more than 64 KiB, that exists already or that does not exist is reported in errors, and the others are applied. A quota refuses the whole request. A batch has at most 30 entries.",
		"A requirement has a name of at most 80 characters, a description of at most 500, and a domain, evaluation and remediation of at most 10000 each. The name of a pack is unique in its Region.",
		"An artifact is kept as it was sent. Its content is never opened, run or written to a disk path. It has 1 to 2097152 bytes, or 524288 for TXT and MD; TXT, MD, JSON and YAML must be UTF-8. GetArtifact returns those four as text and every other type in base64, because AWS does not document the form of contents.",
		"A Region holds 20 applications, 100 agent spaces, 20 packs with 30 requirements each, and 150 requirements in enabled packs. An agent space holds 100 artifacts and 1000 memberships, of which 100 are groups; an application has 100 groups in all of its spaces. A membership ID is in a space once, for whichever application. The artifacts of all agent spaces together take at most 64 MiB.",
		"The model lists no errors for the operations on applications, agent spaces, memberships and tags. They answer with the exceptions of the other operations.",
		"IAM checks artifacts and memberships on the agent space, requirements on the pack, and creates and lists of applications, agent spaces and packs on *. A create with tags also needs securityagent:TagResource. IAM condition keys are not evaluated.",
		"The service is served in every Region that the simulator serves. The Regions of AWS Security Agent are not checked.",
	},
}

func saAnyResource(*request, string) string { return "*" }

func saMissingFeature(member, why string) error {
	return invalid("%s is not supported: %s.", member, why)
}

const saNoKey = "the simulator does not encrypt with a customer key"

// saCheckName bounds a name before anything compares it.
func saCheckName(input map[string]any) error {
	if name, sent := input["name"].(string); sent && (name == "" || len(name) > 4*saNameLimit || utf8.RuneCountInString(name) > saNameLimit) {
		return invalid("name must have 1 to %d characters.", saNameLimit)
	}
	return nil
}

// saCheckARN checks the form of an ARN. resource is how its last part begins.
func saCheckARN(member, value, service, resource string) error {
	parts := strings.SplitN(value[:min(len(value), 2048)], ":", 6)
	if len(value) > 2048 || len(parts) != 6 || parts[0] != "arn" || parts[2] != service || !strings.HasPrefix(parts[5], resource) || parts[5] == resource {
		return invalid("%s must hold ARNs of the form arn:aws:%s:...:%s...", member, service, resource)
	}
	return nil
}

// ----- applications -----

func saCheckApplication(input map[string]any) error {
	if input["defaultKmsKeyId"] != nil {
		return saMissingFeature("defaultKmsKeyId", saNoKey)
	}
	for _, reference := range [][3]string{{"roleArn", "iam", "role/"}, {"idcInstanceArn", "sso", "instance/"}} {
		if value, sent := input[reference[0]].(string); sent {
			if err := saCheckARN(reference[0], value, reference[1], reference[2]); err != nil {
				return err
			}
		}
	}
	return nil
}

func saInitApplication(document map[string]any) {
	document["domain"] = dataText(document["applicationId"]) + ".securityagent.simulator.invalid"
	if instance := document["idcInstanceArn"]; instance != nil {
		document["idcConfiguration"] = map[string]any{"idcInstanceArn": instance}
		delete(document, "idcInstanceArn")
	}
}

// saIdentityCenter finds the instance that a new application names: "IAM
// Identity Center must be enabled in the same Region".
func saIdentityCenter(tx querier, r row) error {
	arn := dataText(lookupPath(r.Document, "idcConfiguration.idcInstanceArn"))
	if arn == "" {
		return nil
	}
	refusal := invalid("idcInstanceArn names no IAM Identity Center instance in this Region.")
	instance, err := findARN(tx, ssoModel, arn)
	if err != nil {
		return missingAs(err, refusal)
	}
	if instance.Region != r.Region {
		return refusal
	}
	return nil
}

// ----- agent spaces -----

// saReferences are the members of awsResources, each with the service of its
// ARN, how the last part of the ARN begins and, for a member that takes an ID
// too, how the ID begins.
var saReferences = [][4]string{{"logGroups[]", "logs", "log-group:"}, {"s3Buckets[]", "s3"}, {"secretArns[]", "secretsmanager", "secret:"}, {"lambdaFunctionArns[]", "lambda", "function:"}, {"iamRoles[]", "iam", "role/"},
	{"vpcs[].vpcArn", "ec2", "vpc/", "vpc-"}, {"vpcs[].subnetArns[]", "ec2", "subnet/", "subnet-"}, {"vpcs[].securityGroupArns[]", "ec2", "security-group/", "sg-"}}

var saNetworkID = regexp.MustCompile(`^[a-z]+-[0-9a-f]{8,17}$`)

func saCheckSpace(input map[string]any) error {
	if input["kmsKeyId"] != nil {
		return saMissingFeature("kmsKeyId", saNoKey)
	}
	if domains, _ := input["targetDomainIds"].([]any); len(domains) > 0 {
		return saMissingFeature("targetDomainIds", "the simulator has no target domains")
	}
	for _, reference := range saReferences {
		member := "awsResources." + reference[0]
		for _, value := range refValues(input, member) {
			if id := reference[3]; id != "" && len(value) <= 64 && strings.HasPrefix(value, id) && saNetworkID.MatchString(value) {
				continue
			}
			if err := saCheckARN(member, value, reference[1], reference[2]); err != nil {
				return err
			}
		}
	}
	return saCheckName(input)
}

func saCheckNamedSpaces(input map[string]any) error {
	if ids, _ := input["agentSpaceIds"].([]any); len(ids) == 0 || len(ids) > saSpaceLimit {
		return invalid("agentSpaceIds must have 1 to %d entries.", saSpaceLimit)
	}
	return nil
}

func saNamedSpaces(q *request) (arns []string) {
	for _, id := range refValues(q.input, "agentSpaceIds[]") {
		// A list also finds a resource by its ARN, which is then the one to check.
		if !strings.HasPrefix(id, "arn:") {
			id = q.formatARN(q.b.spec.resource(saSpaceKind), id, "", nil)
		}
		arns = append(arns, id)
	}
	return arns
}

// ----- memberships -----

func saCheckMember(input map[string]any) error {
	if id := dataText(input["membershipId"]); len(id) > 128 || !saMember.MatchString(id) {
		return invalid("membershipId must have 1 to 128 letters, digits and . _ @ + = , -")
	}
	if input["memberType"] == "GROUP" && input["config"] != nil {
		return invalid("config belongs to a member of type USER.")
	}
	return nil
}

func saMemberFits(tx querier, r row) error {
	if _, err := findBy(tx, saModel, r.Region, saApplicationKind, "", dataText(r.Document["applicationId"]), "id"); err != nil {
		return missingAs(err, agentMissing(saApplicationKind, dataText(r.Document["applicationId"])))
	}
	if r.Document["memberType"] != "GROUP" {
		return nil
	}
	var here, everywhere int
	err := tx.QueryRow(`SELECT count(*) FILTER(WHERE parent=?), count(*) FILTER(WHERE json_extract(document,'$.applicationId')=?)
		FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND json_extract(document,'$.memberType')='GROUP'`,
		r.Parent, r.Document["applicationId"], saModel, r.Region, saMemberKind).Scan(&here, &everywhere)
	if err == nil && max(here, everywhere) >= saGroupLimit {
		return &fault{kind: "limit", message: fmt.Sprintf("An agent space, and an application in all of its spaces, can have at most %d groups.", saGroupLimit)}
	}
	return err
}

func saRecordCaller(q *request, _ *sql.Tx, r *row) error {
	r.Document["createdBy"], r.Document["updatedBy"] = q.cpCaller(), q.cpCaller()
	return nil
}

func saListMembers(q *request, tx *sql.Tx, space row) (map[string]any, error) {
	application := dataText(q.input["applicationId"])
	if _, err := q.agentFind(tx, saApplicationKind, "", application); err != nil {
		return nil, err
	}
	members, err := list(tx, saModel, q.region, saMemberKind, space.ID)
	if err != nil {
		return nil, err
	}
	kind := q.input["memberType"]
	members = slices.DeleteFunc(members, func(r row) bool {
		return r.Document["applicationId"] != application || kind != nil && kind != "ALL" && r.Document["memberType"] != kind
	})
	return agentPage(q, "membershipSummaries", members, func(r row) int64 { return r.Seq }, false, func(r row) any { return r.Document })
}

// saDeleteMembers deletes the memberships of an application with it: its
// deletion takes "its associated configuration" along.
func saDeleteMembers(_ *request, tx *sql.Tx, r *row) error {
	_, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND json_extract(document,'$.applicationId')=?", saModel, r.Region, saMemberKind, r.ID)
	return err
}

// ----- packs and requirements -----

func saCheckPack(input map[string]any) error {
	if input["kmsKeyId"] != nil {
		return saMissingFeature("kmsKeyId", saNoKey)
	}
	return saCheckName(input)
}

func saPackListed(input, document map[string]any) bool {
	filter, _ := input["filter"].(map[string]any)
	for _, member := range []string{"managementType", "status"} {
		if want := filter[member]; want != nil && want != document[member] {
			return false
		}
	}
	return true
}

// saWithinEnabled checks the quota of requirements in enabled packs for a pack
// that is, or is about to be, enabled.
func saWithinEnabled(db querier, pack row) error {
	if pack.Document["status"] != saEnabled {
		return nil
	}
	var enabled int
	err := db.QueryRow(`SELECT count(*) FROM aws_catalog_resources r JOIN aws_catalog_resources p ON p.service=r.service AND p.region=r.region AND p.kind=? AND p.id=r.parent
		WHERE r.service=? AND r.region=? AND r.kind=? AND (p.id=? OR json_extract(p.document,'$.status')=?)`, saPackKind, saModel, pack.Region, saRequirementKind, pack.ID, saEnabled).Scan(&enabled)
	if err == nil && enabled > saEnabledLimit {
		return &fault{kind: "limit", message: fmt.Sprintf("At most %d security requirements can be enabled in a Region.", saEnabledLimit)}
	}
	return err
}

// saWrites makes the handler of an operation that changes what a resource holds.
func saWrites(kind, member string, step agentStep) func(*request) (map[string]any, error) {
	return func(q *request) (out map[string]any, err error) {
		if err := q.agentAuthorize(kind, member); err != nil {
			return nil, err
		}
		err = q.commit(func(tx *sql.Tx) error {
			holder, err := q.agentFind(tx, kind, "", dataText(q.input[member]))
			if err != nil {
				return err
			}
			if out, err = step(q, tx, holder); err != nil {
				return err
			}
			return withinBudget(tx)
		})
		return q.agentAnswer(out, err)
	}
}

func saChanges(member, done string, change saChange) func(*request) (map[string]any, error) {
	batch := saBatch(member, done, change)
	return saWrites(saPackKind, "packId", func(q *request, tx *sql.Tx, pack row) (map[string]any, error) {
		out, err := batch(q, tx, pack)
		if err != nil {
			return nil, err
		}
		held, err := countKind(tx, saModel, q.region, saRequirementKind, pack.ID)
		if err != nil {
			return nil, err
		}
		if held > saRequirementLimit {
			return nil, saTooMany()
		}
		return out, saWithinEnabled(tx, pack)
	})
}

func saTooMany() error {
	return &fault{kind: "limit", message: fmt.Sprintf("A security requirement pack holds, and a batch names, at most %d requirements.", saRequirementLimit)}
}

// saChange does the work of a batch for one requirement. It refuses before it
// writes anything.
type saChange func(q *request, tx *sql.Tx, pack row, name string, entry map[string]any) (any, error)

// saRefusals are the refusals that concern one entry of a batch. Every other
// error, a quota among them, ends the whole request.
var saRefusals = map[string]string{"validation": "ValidationException", "conflict": "ConflictException", "notfound": "ResourceNotFoundException"}

func saBatch(member, done string, change saChange) agentStep {
	return func(q *request, tx *sql.Tx, pack row) (map[string]any, error) {
		entries, _ := q.input[member].([]any)
		if len(entries) > saRequirementLimit {
			return nil, saTooMany()
		}
		results, failures := []any{}, []any{}
		for _, item := range entries {
			name, _ := item.(string)
			entry, detailed := item.(map[string]any)
			if detailed {
				name = dataText(entry["name"])
			}
			err := saTexts.check(map[string]any{"name": name})
			var result any
			if err == nil {
				result, err = change(q, tx, pack, name, entry)
			}
			var refusal *fault
			if errors.As(err, &refusal) && saRefusals[refusal.kind] != "" {
				failures = append(failures, map[string]any{"securityRequirementName": name, "code": saRefusals[refusal.kind], "message": refusal.message})
				continue
			}
			if err != nil {
				return nil, err
			}
			results = append(results, result)
		}
		return map[string]any{done: results, "errors": failures}, nil
	}
}

// saLengths gives the members of a requirement in order, with the lengths of
// "Add a security requirement manually". The model has a domain and no
// applicability; the domain takes the length of the other texts.
type saLengths []struct {
	member string
	least  int
	most   int
}

var saTexts = saLengths{{"name", 1, 80}, {"description", 1, 500}, {"domain", 1, 10000}, {"evaluation", 1, 10000}, {"remediation", 0, 10000}}

func (l saLengths) check(entry map[string]any) error {
	for _, text := range l {
		value, sent := entry[text.member].(string)
		if n := utf8.RuneCountInString(value); sent && (n < text.least || n > text.most) {
			return invalid("%s must have %d to %d characters.", text.member, text.least, text.most)
		}
	}
	return nil
}

func (q *request) saRequirement(tx *sql.Tx, pack row, name string) (row, error) {
	r, err := findBy(tx, saModel, q.region, saRequirementKind, pack.ID, name, "name")
	if err != nil {
		return r, missingAs(err, agentMissing("security requirement", name))
	}
	return r, nil
}

// saFits refuses a requirement that no row can hold as the failure of its own
// entry: texts of the allowed lengths can take more bytes than a row has.
func saFits(r row) error {
	_, _, err := encodeRow(r)
	if refusal := (*fault)(nil); errors.As(err, &refusal) {
		return invalid("A security requirement must have at most %d bytes of JSON.", maxDocumentBytes)
	}
	return err
}

func saCreateRequirement(q *request, tx *sql.Tx, pack row, name string, entry map[string]any) (any, error) {
	if err := saTexts.check(entry); err != nil {
		return nil, err
	}
	taken, err := nameTaken(tx, saModel, q.region, saRequirementKind, pack.ID, name)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, &fault{kind: "conflict", message: "The pack already has a security requirement of this name."}
	}
	now := q.now().Format(time.RFC3339Nano)
	r := row{Service: saModel, Region: q.region, Kind: saRequirementKind, Parent: pack.ID, ID: newID("uuid", ""), Name: name, Tags: map[string]string{},
		Document: map[string]any{"packId": pack.ID, "createdAt": now, "updatedAt": now}}
	for member, value := range entry {
		r.Document[member] = value
	}
	r.ARN = q.formatARN(q.b.spec.resource(saRequirementKind), r.ID, name, &pack)
	if err := saFits(r); err != nil {
		return nil, err
	}
	if r.Seq, err = nextSeq(tx); err != nil {
		return nil, err
	}
	return r.Document, insertUnchecked(tx, r)
}

func saGetRequirement(q *request, tx *sql.Tx, pack row, name string, _ map[string]any) (any, error) {
	r, err := q.saRequirement(tx, pack, name)
	return r.Document, err
}

func saUpdateRequirement(q *request, tx *sql.Tx, pack row, name string, entry map[string]any) (any, error) {
	if err := saTexts.check(entry); err != nil {
		return nil, err
	}
	r, err := q.saRequirement(tx, pack, name)
	if err != nil {
		return nil, err
	}
	for member, value := range entry {
		r.Document[member] = value
	}
	r.Document["updatedAt"] = q.now().Format(time.RFC3339Nano)
	if err := saFits(r); err != nil {
		return nil, err
	}
	return name, updateUnchecked(tx, r)
}

func saDeleteRequirement(q *request, tx *sql.Tx, pack row, name string, _ map[string]any) (any, error) {
	r, err := q.saRequirement(tx, pack, name)
	if err != nil {
		return nil, err
	}
	return name, deleteRow(tx, r)
}

// ----- artifacts -----

var saPlain = map[string]bool{"TXT": true, "MD": true, "JSON": true, "YAML": true}

// saCheckArtifact looks at the size, the declared type and the name. The
// content is not opened: it only has to be text if it is returned as text.
func saCheckArtifact(input map[string]any) error {
	content, _ := input["artifactContent"].([]byte)
	kind, most := dataText(input["artifactType"]), saArtifactBytes
	if kind == "TXT" || kind == "MD" {
		most = saTextBytes
	}
	if len(content) == 0 || len(content) > most {
		return invalid("artifactContent of type %s must have 1 to %d bytes.", kind, most)
	}
	if saPlain[kind] && !utf8.Valid(content) {
		return invalid("artifactContent of type %s must be UTF-8 text.", kind)
	}
	name := dataText(input["fileName"])
	if len(name) == 0 || len(name) > 255 || name == "." || name == ".." || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f || r == '/' || r == '\\' }) {
		return invalid("fileName must be the name of a file, without a path, of 1 to 255 bytes.")
	}
	return nil
}

func saAddArtifact(q *request, tx *sql.Tx, space row) (map[string]any, error) {
	r := row{Service: saModel, Region: q.region, Kind: saArtifactKind, Parent: space.ID, ID: newID("uuid", ""), Name: dataText(q.input["fileName"]), Tags: map[string]string{}}
	res := q.b.spec.resource(saArtifactKind)
	r.ARN = q.formatARN(res, r.ID, r.Name, &space)
	r.Document = map[string]any{"agentSpaceId": space.ID, "artifactId": r.ID, "fileName": r.Name, "artifactType": q.input["artifactType"], "updatedAt": q.now().Format(time.RFC3339Nano)}
	if err := admitNewResource(tx, res, &r, &space); err != nil {
		return nil, err
	}
	if err := insertUnchecked(tx, r); err != nil {
		return nil, err
	}
	if err := exactlyOne(tx.Exec("INSERT INTO aws_security_agent_artifacts VALUES(?,?)", r.ARN, q.input["artifactContent"])); err != nil {
		return nil, err
	}
	var held int64
	if err := tx.QueryRow("SELECT coalesce(sum(length(body)),0) FROM aws_security_agent_artifacts").Scan(&held); err != nil {
		return nil, err
	}
	if held > saStoredBytes {
		return nil, &fault{kind: "limit", message: fmt.Sprintf("The simulator keeps at most %d bytes of artifacts.", saStoredBytes)}
	}
	return map[string]any{"artifactId": r.ID}, nil
}

func saGetArtifact(q *request, tx *sql.Tx, space row) (map[string]any, error) {
	r, err := q.agentFind(tx, saArtifactKind, space.ID, dataText(q.input["artifactId"]))
	if err != nil {
		return nil, err
	}
	var body []byte
	if err := tx.QueryRow("SELECT body FROM aws_security_agent_artifacts WHERE artifact=?", r.ARN).Scan(&body); err != nil {
		return nil, err
	}
	kind, contents := dataText(r.Document["artifactType"]), string(body)
	if !saPlain[kind] {
		contents = base64.StdEncoding.EncodeToString(body)
	}
	r.Document["artifact"] = map[string]any{"type": kind, "contents": contents}
	return r.Document, nil
}

// saArtifactMetadata answers for "the artifacts that were found".
func saArtifactMetadata(q *request, tx *sql.Tx, space row) (map[string]any, error) {
	ids := refValues(q.input, "artifactIds[]")
	if len(ids) > saArtifactLimit {
		return nil, invalid("artifactIds must have at most %d entries.", saArtifactLimit)
	}
	held, err := list(tx, saModel, q.region, saArtifactKind, space.ID)
	if err != nil {
		return nil, err
	}
	found := []any{}
	for _, r := range held {
		if slices.Contains(ids, r.ID) {
			found = append(found, r.Document)
		}
	}
	return map[string]any{"artifactMetadataList": found}, nil
}
