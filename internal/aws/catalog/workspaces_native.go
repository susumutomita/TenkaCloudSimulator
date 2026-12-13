package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Amazon WorkSpaces directories, images, bundles and WorkSpaces are native
// records with their own tables. No desktop, volume, network interface,
// directory service or client session exists: the records hold the documented
// control-plane state, and every asynchronous step completes on the engine
// clock when it is read. Nothing runs in the background.
const wspSchema = `
CREATE TABLE IF NOT EXISTS aws_wsp_directories(
 region TEXT NOT NULL, id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('REGISTERING','DEREGISTERING')),
 changed INTEGER NOT NULL, doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id));
CREATE TABLE IF NOT EXISTS aws_wsp_images(
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state='PENDING'),
 changed INTEGER NOT NULL, doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id), UNIQUE(region,name));
CREATE TABLE IF NOT EXISTS aws_wsp_bundles(
 region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL, image TEXT NOT NULL,
 doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id), UNIQUE(region,name),
 FOREIGN KEY(region,image) REFERENCES aws_wsp_images(region,id) ON DELETE RESTRICT);
CREATE TABLE IF NOT EXISTS aws_wsp_workspaces(
 region TEXT NOT NULL, id TEXT NOT NULL, directory TEXT NOT NULL, bundle TEXT NOT NULL,
 user TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('PENDING','STARTING','STOPPING','TERMINATING')),
 changed INTEGER NOT NULL, doc TEXT NOT NULL CHECK(json_valid(doc)),
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,directory) REFERENCES aws_wsp_directories(region,id) ON DELETE CASCADE,
 FOREIGN KEY(region,bundle) REFERENCES aws_wsp_bundles(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_wsp_workspaces_directory ON aws_wsp_workspaces(region,directory);
CREATE INDEX IF NOT EXISTS aws_wsp_workspaces_bundle ON aws_wsp_workspaces(region,bundle);
CREATE INDEX IF NOT EXISTS aws_wsp_bundles_image ON aws_wsp_bundles(region,image);`

const (
	// wspSettleInterval is how long one asynchronous step (registration,
	// import, creation, start, stop, termination, deregistration) takes on
	// the engine clock. AWS documents no duration; this is a simulator choice.
	wspSettleInterval = 2 * time.Second
	// wspPageSize is the page size when a request names none. The API
	// reference gives a maximum of 25 for Limit and MaxResults and documents
	// no default; 25 is the simulator's choice, also for bundles, which have
	// no page-size member.
	wspPageSize    = 25
	wspTokenPrefix = "wsp1."
)

// Documented default quotas per account and Region (Amazon WorkSpaces quotas,
// "Amazon WorkSpaces endpoints and quotas"): WorkSpaces 1, images 40, custom
// bundles 50, registered directories 50. Graphics.g4dn and GraphicsPro.g4dn
// WorkSpaces have a default quota of 0. Quota increases are not modelled.
const (
	wspQuotaWorkspaces  = 1
	wspQuotaImages      = 40
	wspQuotaBundles     = 50
	wspQuotaDirectories = 50
)

// wspZeroQuotaCompute are compute types whose documented default quota is 0.
var wspZeroQuotaCompute = []string{"GRAPHICS_G4DN", "GRAPHICSPRO_G4DN"}

// wspRetiredCompute are compute types AWS no longer offers: the Graphics
// bundle is not supported as of November 30, 2023 and the GraphicsPro bundle
// reached end of life on October 31, 2025 (Amazon WorkSpaces quotas).
var wspRetiredCompute = []string{"GRAPHICS", "GRAPHICSPRO"}

// WorkSpacesSubnet is one native EC2 subnet a directory registration names.
type WorkSpacesSubnet struct{ ID, VPCID, AvailabilityZone string }

// WorkSpacesNetwork is what the native EC2 and IAM stores hold for one
// directory registration: the ARN of the workspaces_DefaultRole role (empty
// when the role does not exist) and the subnets that exist in the Region.
type WorkSpacesNetwork struct {
	DefaultRoleARN string
	Subnets        []WorkSpacesSubnet
}

// WorkSpacesReferences reads the native IAM role and EC2 subnets of a
// directory registration inside the transaction that writes it.
type WorkSpacesReferences func(ctx context.Context, tx *sql.Tx, region string, subnetIDs []string) (WorkSpacesNetwork, error)

func (e *Engine) initWorkSpaces() error {
	_, err := e.store.db.Exec(wspSchema)
	return err
}

func wspFault(kind, code, format string, args ...any) *fault {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func wspInvalid(format string, args ...any) error {
	return wspFault("validation", "InvalidParameterValuesException", format, args...)
}

func wspMissing(id, format string, args ...any) error {
	f := wspFault("notfound", "ResourceNotFoundException", format, args...)
	f.fields = map[string]any{"ResourceId": id}
	return f
}

func wspBadState(format string, args ...any) error {
	return wspFault("conflict", "InvalidResourceStateException", format, args...)
}

func wspNotSupported(format string, args ...any) error {
	return wspFault("unsupported", "OperationNotSupportedException", format, args...)
}

func wspLimit(format string, args ...any) error {
	return wspFault("limit", "ResourceLimitExceededException", format, args...)
}

func wspExists(format string, args ...any) error {
	return wspFault("conflict", "ResourceAlreadyExistsException", format, args...)
}

func wspAssociated(format string, args ...any) error {
	return wspFault("dependents", "ResourceAssociatedException", format, args...)
}

func wspUnavailable(id, format string, args ...any) error {
	f := wspFault("conflict", "ResourceUnavailableException", format, args...)
	f.fields = map[string]any{"ResourceId": id}
	return f
}

// wspHandle serves every native WorkSpaces operation and projects its result
// through the official output shape.
func wspHandle(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "RegisterWorkspaceDirectory":
		out, err = q.wspRegisterDirectory()
	case "DescribeWorkspaceDirectories":
		out, err = q.wspDescribeDirectories()
	case "DeregisterWorkspaceDirectory":
		out, err = q.wspDeregisterDirectory()
	case "ImportWorkspaceImage":
		out, err = q.wspImportImage()
	case "DescribeWorkspaceImages":
		out, err = q.wspDescribeImages()
	case "DeleteWorkspaceImage":
		out, err = q.wspDeleteImage()
	case "CreateWorkspaceBundle":
		out, err = q.wspCreateBundle()
	case "DescribeWorkspaceBundles":
		out, err = q.wspDescribeBundles()
	case "DeleteWorkspaceBundle":
		out, err = q.wspDeleteBundle()
	case "CreateWorkspaces":
		out, err = q.wspCreateWorkspaces()
	case "DescribeWorkspaces":
		out, err = q.wspDescribeWorkspaces()
	case "StartWorkspaces", "StopWorkspaces", "TerminateWorkspaces":
		out, err = q.wspChangeWorkspaces()
	default:
		return nil, fmt.Errorf("unbound WorkSpaces operation %s", q.op.Name)
	}
	if err != nil {
		return nil, err
	}
	return q.wspProject(out)
}

func (q *request) wspProject(out map[string]any) (map[string]any, error) {
	// Every bound operation has an output shape, and out is never nil.
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, _ := enc.project(q.official.Output, out, 0)
	return value.(map[string]any), nil
}

func (q *request) wspARN(kind, id string) string {
	return "arn:aws:workspaces:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

// wspSettled is the state a record with the stored transitional state base,
// entered at changed (Unix milliseconds), has at now, and whether the record
// has ended and is no longer described. TERMINATED and DEREGISTERED are
// returned for one more interval, as AWS documents them as brief.
func wspSettled(base string, changed int64, now time.Time) (string, bool) {
	elapsed := now.UnixMilli() - changed
	step := wspSettleInterval.Milliseconds()
	if elapsed < step {
		return base, false
	}
	switch base {
	case "PENDING", "STARTING":
		return "AVAILABLE", false
	case "STOPPING":
		return "STOPPED", false
	case "REGISTERING":
		return "REGISTERED", false
	case "TERMINATING":
		return "TERMINATED", elapsed >= 2*step
	case "DEREGISTERING":
		return "DEREGISTERED", elapsed >= 2*step
	}
	return base, false
}

// wspPurge removes the records of this Region that have ended at now, in the
// writing transaction. Reads hide them without writing.
func (q *request) wspPurge(tx *sql.Tx) error {
	cutoff := q.now().UnixMilli() - 2*wspSettleInterval.Milliseconds()
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_wsp_workspaces WHERE region=? AND state='TERMINATING' AND changed<=?", q.region, cutoff); err != nil {
		return err
	}
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_wsp_directories WHERE region=? AND state='DEREGISTERING' AND changed<=?", q.region, cutoff)
	return err
}

// wspText refuses control characters in a stored text member. Several
// official patterns use \s, which admits them, and SQLite text functions stop
// at U+0000.
func wspText(member, value string) error {
	if strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return wspInvalid("%s must not contain control characters.", member)
	}
	return nil
}

// wspNoTags refuses tags: the WorkSpaces tag operations (CreateTags,
// DescribeTags, DeleteTags) are not implemented, so stored tags could not be
// read back.
func wspNoTags(input map[string]any) error {
	if tags, _ := input["Tags"].([]any); len(tags) > 0 {
		return wspInvalid("The simulator does not implement the WorkSpaces tag APIs, so tags cannot be stored.")
	}
	return nil
}

var wspTokenID = regexp.MustCompile(`^(ws|wsb|wsi|wsd)-[0-9a-z]{8,63}$`)

// wspPageInput reads the page size member and the token. The token is the
// identifier of the last record of the previous page; records are ordered by
// identifier, so a page continues correctly after records were removed.
func (q *request) wspPageInput(member string) (int, string, error) {
	size := wspPageSize
	if n, ok := q.input[member].(int64); ok {
		size = int(n)
	}
	after := ""
	if token, ok := q.input["NextToken"].(string); ok {
		id, found := strings.CutPrefix(token, wspTokenPrefix)
		if !found || !wspTokenID.MatchString(id) {
			return 0, "", wspInvalid("The NextToken was not returned by this operation.")
		}
		after = id
	}
	return size, after, nil
}

// wspPage cuts one page out of records ordered by identifier.
func wspPage(items []map[string]any, idMember string, size int, after string, out map[string]any, member string) {
	start := 0
	if after != "" {
		start = len(items)
		for i, item := range items {
			if item[idMember].(string) > after {
				start = i
				break
			}
		}
	}
	end := min(start+size, len(items))
	page := make([]any, 0, end-start)
	for _, item := range items[start:end] {
		page = append(page, item)
	}
	out[member] = page
	if end < len(items) {
		out["NextToken"] = wspTokenPrefix + items[end-1][idMember].(string)
	}
}

func wspDecode(raw string) (map[string]any, error) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func wspEncode(doc map[string]any) (string, error) {
	raw, err := json.Marshal(doc)
	return string(raw), err
}

func wspStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// wspQuery runs a read in one transaction, so records joined from two tables
// are seen consistently.
func (q *request) wspRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}
