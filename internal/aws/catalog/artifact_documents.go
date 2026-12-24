package catalog

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// AWS Artifact reports are compliance documents that AWS publishes, and a
// customer agreement exists only after an account accepted an agreement. The
// pinned model has no operation that authors either, so the simulator has
// none of its own: both come only from a file the operator names at start-up,
// and every record in it is operator-supplied synthetic data, never an AWS
// compliance report or a real agreement with AWS.

const (
	// Local bounds of the operator file. They are the simulator's choice.
	artifactFileLimit     = 1 << 20
	artifactMaxReports    = 300
	artifactMaxAgreements = 300
	artifactMaxDepth      = 4
	// artifactDefaultPage is the page size when maxResults is omitted. The
	// model documents no default; this is the simulator's choice and equals
	// the model's maximum.
	artifactDefaultPage = 300
	// artifactReportRegion is the Region of every report ARN. The user guide
	// page "Example IAM policies for AWS Artifact in commercial AWS Regions" writes report
	// ARNs as arn:aws:artifact:us-east-1::report/<id>:<version>.
	artifactReportRegion    = "us-east-1"
	artifactAgreementPrefix = "arn:aws:artifact:::agreement/"
)

// ArtifactCatalog is the validated content of the operator file.
type ArtifactCatalog struct {
	reports    []map[string]any
	agreements []map[string]any
	// documents holds the term and the report document of each report ID, or none.
	documents map[string]map[string]artifactDocument
	digest    string
	// key signs the term tokens and document URLs of one engine: see initArtifact.
	key [32]byte
}

// Reports returns the number of operator-supplied reports.
func (c *ArtifactCatalog) Reports() int { return len(c.reports) }

// CustomerAgreements returns the number of operator-supplied customer agreements.
func (c *ArtifactCatalog) CustomerAgreements() int { return len(c.agreements) }

// LoadArtifactCatalog reads and validates the operator file. A file that is
// not a regular file, is too large or has any invalid content is refused
// whole: nothing is loaded from it.
func LoadArtifactCatalog(path string) (*ArtifactCatalog, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("Artifact documents file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Artifact documents file must be a regular file, not a link or device")
	}
	if info.Size() > artifactFileLimit {
		return nil, fmt.Errorf("Artifact documents file is larger than %d bytes", artifactFileLimit)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("Artifact documents file: %w", err)
	}
	return ParseArtifactCatalog(data)
}

// ParseArtifactCatalog validates the document of the operator file against
// the official ReportDetail and CustomerAgreementSummary shapes.
func ParseArtifactCatalog(data []byte) (*ArtifactCatalog, error) {
	if len(data) > artifactFileLimit {
		return nil, fmt.Errorf("Artifact documents file is larger than %d bytes", artifactFileLimit)
	}
	catalog, err := parseArtifactCatalog(data)
	if err != nil {
		return nil, fmt.Errorf("Artifact documents file is not valid: %w", err)
	}
	return catalog, nil
}

func parseArtifactCatalog(data []byte) (*ArtifactCatalog, error) {
	// encoding/json keeps the last of two equal keys, so walk the tokens
	// first: a key appears once per object and exactly one document follows.
	tokens := json.NewDecoder(bytes.NewReader(data))
	if err := artifactWalk(tokens, 0); err != nil {
		return nil, err
	}
	if _, err := tokens.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file must hold exactly one JSON document")
	}
	values := json.NewDecoder(bytes.NewReader(data))
	values.UseNumber()
	var document any
	if err := values.Decode(&document); err != nil {
		return nil, err
	}
	root, ok := document.(map[string]any)
	if !ok {
		return nil, errors.New("the document must be an object with reports and customerAgreements")
	}
	model, err := loadModel("artifact")
	if err != nil {
		return nil, err
	}
	catalog := &ArtifactCatalog{reports: []map[string]any{}, agreements: []map[string]any{}, documents: map[string]map[string]artifactDocument{}}
	for name, value := range root {
		items, isList := value.([]any)
		if name != "reports" && name != "customerAgreements" || !isList {
			return nil, fmt.Errorf("member %q is not a list named reports or customerAgreements (names are exact and case-sensitive)", name)
		}
		for i, item := range items {
			if name == "reports" {
				err = catalog.addReport(model, item, fmt.Sprintf("reports[%d]", i))
			} else {
				err = catalog.addAgreement(model, item, fmt.Sprintf("customerAgreements[%d]", i))
			}
			if err != nil {
				return nil, err
			}
		}
	}
	if len(catalog.reports) > artifactMaxReports || len(catalog.agreements) > artifactMaxAgreements {
		return nil, fmt.Errorf("at most %d reports and %d customer agreements are supported", artifactMaxReports, artifactMaxAgreements)
	}
	sum := sha256.Sum256(data)
	catalog.digest = hex.EncodeToString(sum[:8])
	return catalog, nil
}

func artifactWalk(decoder *json.Decoder, depth int) error {
	if depth > artifactMaxDepth {
		return errors.New("the document is nested too deeply")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if seen[name] {
				return fmt.Errorf("member %q appears twice in one object", name)
			}
			seen[name] = true
		}
		if err := artifactWalk(decoder, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

// artifactRecord decodes one record against its official shape. Timestamps
// are ISO 8601 text, the format the model gives them on the wire, and no
// finer than the millisecond the wire carries.
func artifactRecord(model *Model, shapeName string, raw any, at string, derived ...string) (map[string]any, error) {
	object, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object", at)
	}
	shape := model.shape(shapeName)
	for _, name := range derived {
		if _, present := object[name]; present {
			return nil, fmt.Errorf("%s.%s is set by the simulator and cannot be supplied", at, name)
		}
	}
	for name, value := range object {
		member, known := shape.Members[name]
		if !known {
			continue
		}
		switch model.shape(member.Shape).Type {
		case "timestamp":
			text, isText := value.(string)
			parsed, err := time.Parse(time.RFC3339Nano, text)
			if !isText || err != nil || parsed.Nanosecond()%int(time.Millisecond) != 0 {
				return nil, fmt.Errorf("%s.%s must be an ISO 8601 timestamp no finer than a millisecond", at, name)
			}
			// The wire carries UTC with a four-digit year; an offset can
			// move a parsed time outside it.
			if year := parsed.UTC().Year(); year < 1 || year > 9999 {
				return nil, fmt.Errorf("%s.%s must fall in the years 0001 to 9999 in UTC", at, name)
			}
		case "long":
			if _, isNumber := value.(json.Number); !isNumber {
				return nil, fmt.Errorf("%s.%s must be a JSON number", at, name)
			}
		}
	}
	decoded, err := (&decoder{model: model}).decode(shapeName, raw, at, 0)
	if err != nil {
		return nil, err
	}
	return decoded.(map[string]any), nil
}

func (c *ArtifactCatalog) addReport(model *Model, raw any, at string) error {
	documents, err := artifactTakeDocuments(raw, at)
	if err != nil {
		return err
	}
	report, err := artifactRecord(model, "ReportDetail", raw, at, "arn", "deletedAt")
	if err != nil {
		return err
	}
	id, _ := report["id"].(string)
	version, hasVersion := report["version"].(int64)
	if id == "" || !hasVersion {
		return fmt.Errorf("%s needs id and version", at)
	}
	if state, present := report["state"]; present && state != "PUBLISHED" {
		return fmt.Errorf("%s.state can only be PUBLISHED: how AWS lists an unpublished report is not documented", at)
	}
	for _, other := range c.reports {
		if other["id"] == id {
			return fmt.Errorf("%s: report %s is listed twice; the simulator holds one version of a report", at, id)
		}
	}
	report["arn"] = artifactReportARN(id, strconv.FormatInt(version, 10))
	c.reports = append(c.reports, report)
	c.documents[id] = documents
	return nil
}

func (c *ArtifactCatalog) addAgreement(model *Model, raw any, at string) error {
	agreement, err := artifactRecord(model, "CustomerAgreementSummary", raw, at, "awsAccountId", "effectiveEnd", "organizationArn")
	if err != nil {
		return err
	}
	id, _ := agreement["id"].(string)
	arn, _ := agreement["arn"].(string)
	if id == "" || arn == "" {
		return fmt.Errorf("%s needs id and arn", at)
	}
	if state, present := agreement["state"]; present && state != "ACTIVE" {
		return fmt.Errorf("%s.state can only be ACTIVE: ListCustomerAgreements lists active customer agreements", at)
	}
	if text, present := agreement["agreementArn"].(string); present && !strings.HasPrefix(text, artifactAgreementPrefix) {
		return fmt.Errorf("%s.agreementArn must begin with %s", at, artifactAgreementPrefix)
	}
	for _, other := range c.agreements {
		if other["id"] == id || other["arn"] == arn {
			return fmt.Errorf("%s: customer agreement %s is listed twice", at, id)
		}
	}
	agreement["state"] = "ACTIVE"
	c.agreements = append(c.agreements, agreement)
	return nil
}

func artifactReportARN(id, version string) string {
	return "arn:aws:artifact:" + artifactReportRegion + "::report/" + id + ":" + version
}

// initArtifact keeps the operator catalog for reads, or an empty one without a
// file, and checks the part of it that depends on the simulator account. Every
// engine makes its own signing key, with or without a file. It writes no row.
func (e *Engine) initArtifact() error {
	catalog := ArtifactCatalog{}
	if e.cfg.Artifact != nil {
		catalog = *e.cfg.Artifact
	}
	_, _ = rand.Read(catalog.key[:])
	prefix := "arn:aws:artifact::" + e.cfg.Account + ":customer-agreement/"
	for _, agreement := range catalog.agreements {
		if arn, _ := agreement["arn"].(string); len(arn) <= len(prefix) || !strings.HasPrefix(arn, prefix) {
			return fmt.Errorf("Artifact documents file: customer agreement %v needs an arn that begins with %s", agreement["id"], prefix)
		}
	}
	e.artifact = &catalog
	return nil
}

// artifactHandle serves the operations on reports and customer agreements and
// projects every answer onto the official output shape, so a summary carries
// summary members only and timestamps leave in the ISO 8601 format the model
// gives them. An operation on one report answers only after artifactReport has
// authorized the caller for it.
func artifactHandle(q *request) (map[string]any, error) {
	catalog := q.e.artifact
	var out map[string]any
	var err error
	switch q.op.Name {
	case "ListReports":
		out, err = q.artifactPage(catalog.reports, "reports", catalog.digest, nil)
	case "ListCustomerAgreements":
		out, err = q.artifactPage(catalog.agreements, "customerAgreements", catalog.digest, map[string]any{"awsAccountId": q.e.cfg.Account})
	default:
		var report map[string]any
		if report, err = q.artifactReport(catalog); err != nil {
			return nil, err
		}
		out = map[string]any{"reportDetails": report}
		if q.op.Name != "GetReportMetadata" {
			out, err = q.artifactDownload(catalog, report["id"].(string))
		}
	}
	if err != nil {
		return nil, err
	}
	projected, _ := (&encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}).project(q.official.Output, out, 0)
	return projected.(map[string]any), nil
}

// artifactReport returns the held report that the request names, when the
// caller may use the operation on it. It answers a caller who may not the same
// way whether or not the report is held.
//
// With reportVersion the ARN of that version is evaluated, held or not. A
// read without reportVersion is granted only by a policy that allows the ARN
// of the held version. A caller without that grant, and every caller of a
// report that is not held, is answered from the ARN with "*" as the version,
// which does not depend on what is held: ResourceNotFoundException when the
// policy allows it, AccessDeniedException otherwise.
func (q *request) artifactReport(catalog *ArtifactCatalog) (map[string]any, error) {
	id, _ := q.input["reportId"].(string)
	requested, versioned := q.input["reportVersion"].(int64)
	var found map[string]any
	for _, report := range catalog.reports {
		if report["id"] == id {
			found = report
		}
	}
	missing := &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The simulator holds no report " + id + " at that version."}
	action := q.b.spec.IAMPrefix + ":" + q.op.action()
	if versioned {
		if err := q.authorizeAction(action, artifactReportARN(id, strconv.FormatInt(requested, 10))); err != nil {
			return nil, err
		}
		if found == nil || found["version"] != requested {
			return nil, missing
		}
		return found, nil
	}
	if found != nil {
		decision, err := q.e.cfg.Authorize(q.ctx, q.principal, action, artifactReportARN(id, strconv.FormatInt(found["version"].(int64), 10)))
		if err != nil {
			return nil, err
		}
		if decision == "allowed" {
			return found, q.checkDecision(decision)
		}
	}
	if err := q.authorizeAction(action, artifactReportARN(id, "*")); err != nil {
		return nil, err
	}
	return nil, missing
}

// artifactPage returns one page in file order. A token is bound to the
// operation and to the content of the operator file.
func (q *request) artifactPage(records []map[string]any, member, digest string, derived map[string]any) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// Positions stay 64-bit: maxResults is at most 300 by the model and a
	// token position is below the record count, so nothing is narrowed.
	total := int64(len(records))
	limit := int64(artifactDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	start := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, "", digest)
		if !valid || after < 1 || after >= total {
			return nil, &fault{kind: "validation", code: "ValidationException", message: "The next token does not match this request."}
		}
		start = after
	}
	end := min(start+limit, total)
	page := make([]any, 0, end-start)
	for _, record := range records[start:end] {
		item := map[string]any{}
		for name, value := range record {
			item[name] = value
		}
		for name, value := range derived {
			item[name] = value
		}
		page = append(page, item)
	}
	out := map[string]any{member: page}
	if end < total {
		out["nextToken"] = pageToken(q.op.Name, "", digest, end)
	}
	return out, nil
}
