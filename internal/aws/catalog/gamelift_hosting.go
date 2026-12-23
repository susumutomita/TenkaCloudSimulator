package catalog

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Amazon GameLift Servers builds, Anywhere fleets and registered computes.
// Builds and fleets are rows of aws_catalog_resources (kinds "build" and
// "fleet", which no generic operation serves), so the generic tag operations
// reach them by ARN. Computes are kept in their own table; they
// cannot be tagged (the service authorization reference lists no compute
// resource type for TagResource).

const (
	glModel = "gamelift"
	// Documented default quotas (AWS General Reference, "Amazon GameLift
	// Servers endpoints and quotas").
	glBuildLimit          = 1000 // Builds per region
	glAnywhereFleetLimit  = 30   // Anywhere fleets per region
	glComputeLimit        = 100  // Compute per Anywhere fleet
	glFleetLocationLimit  = 10   // Locations in a fleet per region
	glMaxSessionsCreator  = 10   // Maximum NewGameSessionsPerCreator per fleet configuration
	glMaxPolicyPeriod     = 60   // Maximum PolicyPeriodInMinutes per fleet configuration
	glDefaultPage         = 100  // simulator choice: the API reference states no default page size
	glDefaultSdkVersion   = "4.0.2"
	glAnywhereComputeType = "ANYWHERE"
	// The CLI example of RegisterCompute and the ComputeStatus documentation
	// ("such as "Active" for fleets which are not Container-based") give this value.
	glComputeActive = "Active"
)

const gameLiftComputeSchema = `CREATE TABLE IF NOT EXISTS aws_gamelift_computes(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, fleet_id TEXT NOT NULL, name TEXT NOT NULL,
 location TEXT NOT NULL, ip TEXT NOT NULL, dns TEXT NOT NULL, certificate TEXT NOT NULL,
 created_ms INTEGER NOT NULL,
 UNIQUE(region, fleet_id, name));`

// GameLiftBuildObjectRequest asks the trusted local S3 and IAM bridge whether
// Amazon GameLift Servers, acting with Role, can read the build zip file.
type GameLiftBuildObjectRequest struct {
	Region, Role, Bucket, Key, Version string
}

// GameLiftBuildObjectError is a refusal of the storage location (missing role,
// bucket, object or permission). Any other error is a fault of the store.
type GameLiftBuildObjectError struct{ Message string }

func (e *GameLiftBuildObjectError) Error() string { return e.Message }

// glText refuses control characters in stored text: SQLite length() stops at
// U+0000, and none of these members documents them.
func glText(member string, value any) error {
	text, _ := value.(string)
	for _, r := range text {
		if r < 0x20 || r == 0x7f {
			return Failure("InvalidRequestException", member+" must not contain control characters.")
		}
	}
	return nil
}

func glTexts(input map[string]any, members ...string) error {
	for _, member := range members {
		if err := glText(member, lookupPath(input, member)); err != nil {
			return err
		}
	}
	return nil
}

// glRefuse refuses members the bounded service would otherwise ignore.
func glRefuse(input map[string]any, reason string, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return Failure("InvalidRequestException", fmt.Sprintf("%s is not supported by the simulator: %s", member, reason))
		}
	}
	return nil
}

func glNotFound(what, id string) error {
	return &fault{kind: "notfound", code: "NotFoundException", message: fmt.Sprintf("%s %s does not exist.", what, id)}
}

// glARN is the ARN of a build or fleet of this account and Region.
func (q *request) glARN(kind, id string) string {
	return "arn:aws:gamelift:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

// glIdentity resolves a documented "ID or ARN" member to the resource ID and
// the ARN to authorize. An ARN of another Region, account or resource type
// names nothing here; it is authorized as given and then not found.
func (q *request) glIdentity(kind, value string) (id, arn string, ok bool) {
	if !strings.HasPrefix(value, "arn:") {
		return value, q.glARN(kind, value), true
	}
	prefix := q.glARN(kind, "")
	if id, found := strings.CutPrefix(value, prefix); found && id != "" && !strings.Contains(id, "/") {
		return id, value, true
	}
	return "", value, false
}

// glRow reads a build or fleet row of this Region by its ID.
func glRow(db querier, region, kind, id string) (row, error) {
	return findBy(db, glModel, region, kind, "", id, "id")
}

// glToken encodes a page position bound to the operation, Region and filter.
func glToken(op, region, filter string, seq int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(op + "\x00" + region + "\x00" + filter + "\x00" + strconv.FormatInt(seq, 10)))
}

func (q *request) glAfter(filter string) (int64, error) {
	token, ok := q.input["NextToken"].(string)
	if !ok {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	parts := strings.Split(string(raw), "\x00")
	if err == nil && len(parts) == 4 && parts[0] == q.op.Name && parts[1] == q.region && parts[2] == filter {
		if seq, err := strconv.ParseInt(parts[3], 10, 64); err == nil && seq > 0 {
			return seq, nil
		}
	}
	return 0, Failure("InvalidRequestException", "NextToken is not a token of this request.")
}

func (q *request) glLimit() int {
	limit := glDefaultPage
	if q.op.DefaultPage > 0 {
		limit = q.op.DefaultPage
	}
	if n, ok := Number(q.input["Limit"]); ok && n < float64(limit) {
		return int(n)
	}
	return limit
}

// glPage pages rows already ordered by seq.
func (q *request) glPage(rows []row, filter string) ([]row, string, error) {
	after, err := q.glAfter(filter)
	if err != nil {
		return nil, "", err
	}
	limit := q.glLimit()
	page := []row{}
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(page) == limit {
			return page, glToken(q.op.Name, q.region, filter, page[len(page)-1].Seq), nil
		}
		page = append(page, r)
	}
	return page, "", nil
}

func (q *request) glOutput(value map[string]any) map[string]any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(q.official.Output, value, 0)
	projected, _ := out.(map[string]any)
	return projected
}

func (q *request) glTags() (map[string]string, error) {
	tags := map[string]string{}
	value, ok := q.input["Tags"]
	if !ok {
		return tags, nil
	}
	tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["Tags"].Shape, value)
	for key := range tags {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, &fault{kind: "tags", code: "TaggingFailedException", message: "Tag keys must not start with the reserved prefix aws:."}
		}
	}
	if len(tags) > maxTagsPerResource {
		return nil, &fault{kind: "tags", code: "TaggingFailedException", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	return tags, nil
}

// glAuthorizeTags checks gamelift:TagResource on the new resource when a
// create carries tags, as the service authorization reference lists it.
func (q *request) glAuthorizeTags(tags map[string]string, arn string) error {
	if len(tags) == 0 {
		return nil
	}
	return q.authorizeAction("gamelift:TagResource", arn)
}

// --- Builds -----------------------------------------------------------------

func gameLiftCreateBuild(q *request) (map[string]any, error) {
	if err := glTexts(q.input, "Name", "Version"); err != nil {
		return nil, err
	}
	os, _ := q.input["OperatingSystem"].(string)
	if os == "" {
		return nil, Failure("InvalidRequestException", "OperatingSystem is required: a build has no default operating system.")
	}
	location, ok := q.input["StorageLocation"].(map[string]any)
	if !ok {
		return nil, Failure("InvalidRequestException", "StorageLocation is required: the simulator issues no upload credentials for a GameLift-owned bucket.")
	}
	for _, member := range []string{"Bucket", "Key", "RoleArn"} {
		if text, _ := location[member].(string); text == "" {
			return nil, Failure("InvalidRequestException", "StorageLocation."+member+" is required.")
		}
	}
	if err := glTexts(location, "Bucket", "Key", "RoleArn", "ObjectVersion"); err != nil {
		return nil, err
	}
	bucket, key, role := location["Bucket"].(string), location["Key"].(string), location["RoleArn"].(string)
	version, _ := location["ObjectVersion"].(string)
	if strings.Contains(bucket, ".") {
		return nil, Failure("InvalidRequestException", "Amazon GameLift Servers doesn't support Amazon S3 buckets with names that contain a dot (.).")
	}
	tags, err := q.glTags()
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	id = "build-" + id
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// The service authorization reference lists iam:PassRole and
	// gamelift:TagResource as dependent actions of CreateBuild.
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	if err := q.glAuthorizeTags(tags, q.glARN("build", id)); err != nil {
		return nil, err
	}
	sdk, _ := q.input["ServerSdkVersion"].(string)
	if sdk == "" {
		sdk = glDefaultSdkVersion
	}
	document := map[string]any{"BuildId": id, "BuildArn": q.glARN("build", id), "Status": "READY", "SizeOnDisk": int64(0),
		"OperatingSystem": os, "CreationTime": q.now().Format(time.RFC3339Nano), "ServerSdkVersion": sdk}
	for _, member := range []string{"Name", "Version"} {
		if value, ok := q.input[member].(string); ok {
			document[member] = value
		}
	}
	name, _ := document["Name"].(string)
	r := row{Service: glModel, Region: q.region, Kind: "build", ID: id, Name: name, ARN: q.glARN("build", id), Document: document, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		n, err := countKind(tx, glModel, q.region, "build", "")
		if err != nil {
			return err
		}
		if n >= glBuildLimit {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("A Region holds at most %d builds.", glBuildLimit)}
		}
		if err := q.glBuildObject(tx, GameLiftBuildObjectRequest{Region: q.region, Role: role, Bucket: bucket, Key: key, Version: version}); err != nil {
			return err
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"Build": document, "StorageLocation": location}), nil
}

func (q *request) glBuildObject(tx *sql.Tx, req GameLiftBuildObjectRequest) error {
	hook := q.e.cfg.GameLiftBuildObject
	if hook == nil {
		return Failure("InvalidRequestException", "This simulator has no local S3 store attached, so no build file can be read.")
	}
	err := hook(q.ctx, tx, req)
	var refused *GameLiftBuildObjectError
	if errors.As(err, &refused) {
		return Failure("InvalidRequestException", "Amazon GameLift Servers cannot read the build file: "+refused.Message)
	}
	return err
}

// glAuthorized authorizes the resource a documented "ID or ARN" member names
// and returns its ID. Nothing is read before the decision.
func (q *request) glAuthorized(kind, member, what string) (string, error) {
	value, _ := q.input[member].(string)
	id, arn, ok := q.glIdentity(kind, value)
	if err := q.authorize(arn); err != nil {
		return "", err
	}
	if !ok {
		return "", glNotFound(what, value)
	}
	return id, nil
}

// glRead reads an authorized build or fleet of this Region.
func (q *request) glRead(db querier, kind, id, what string) (row, error) {
	r, err := glRow(db, q.region, kind, id)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, glNotFound(what, id)
	}
	return r, err
}

// glBuildTarget authorizes the identified build and reads it.
func (q *request) glBuildTarget() (row, error) {
	id, err := q.glAuthorized("build", "BuildId", "Build")
	if err != nil {
		return row{}, err
	}
	return q.glRead(q.e.store.db, "build", id, "Build")
}

func gameLiftDescribeBuild(q *request) (map[string]any, error) {
	r, err := q.glBuildTarget()
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"Build": r.Document}), nil
}

func gameLiftListBuilds(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	status, _ := q.input["Status"].(string)
	rows, err := list(q.e.store.db, glModel, q.region, "build", "")
	if err != nil {
		return nil, err
	}
	matched := []row{}
	for _, r := range rows {
		if status == "" || r.Document["Status"] == status {
			matched = append(matched, r)
		}
	}
	page, next, err := q.glPage(matched, status)
	if err != nil {
		return nil, err
	}
	builds := make([]any, 0, len(page))
	for _, r := range page {
		builds = append(builds, r.Document)
	}
	out := map[string]any{"Builds": builds}
	if next != "" {
		out["NextToken"] = next
	}
	return q.glOutput(out), nil
}

func gameLiftUpdateBuild(q *request) (map[string]any, error) {
	if err := glTexts(q.input, "Name", "Version"); err != nil {
		return nil, err
	}
	id, err := q.glAuthorized("build", "BuildId", "Build")
	if err != nil {
		return nil, err
	}
	var updated row
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.glRead(tx, "build", id, "Build")
		if err != nil {
			return err
		}
		for _, member := range []string{"Name", "Version"} {
			if value, ok := q.input[member].(string); ok {
				r.Document[member] = value
			}
		}
		if name, ok := q.input["Name"].(string); ok {
			if _, err := tx.Exec("UPDATE aws_catalog_resources SET name=? WHERE service=? AND arn=?", name, glModel, r.ARN); err != nil {
				return err
			}
		}
		updated = r
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.glOutput(map[string]any{"Build": updated.Document}), nil
}

func gameLiftDeleteBuild(q *request) (map[string]any, error) {
	id, err := q.glAuthorized("build", "BuildId", "Build")
	if err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := q.glRead(tx, "build", id, "Build")
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

// glLocationUsed refuses deleting a custom location that a fleet uses.
func glLocationUsed(q *request, db querier, location row) error {
	fleets, err := list(db, glModel, location.Region, "fleet", "")
	if err != nil {
		return err
	}
	for _, fleet := range fleets {
		for _, name := range glFleetLocations(fleet) {
			if name == location.Name {
				return Failure("InvalidRequestException", fmt.Sprintf("Custom location %s is used by fleet %s; delete the fleet first.", location.Name, fleet.ID))
			}
		}
	}
	return nil
}

func glFleetLocations(fleet row) []string {
	var out []string
	items, _ := fleet.Document["Locations"].([]any)
	for _, item := range items {
		if name, ok := item.(string); ok {
			out = append(out, name)
		}
	}
	return out
}
