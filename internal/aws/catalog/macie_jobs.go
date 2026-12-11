package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Amazon Macie classification jobs. A one-time job runs inside the request
// that creates it: the objects of the named local S3 buckets are read in the
// creating transaction, every custom data identifier of the job is applied to
// each classifiable object, and the job row, its findings and the status
// COMPLETE commit together. Nothing runs in the background.

// MacieObjects is trusted composition supplied by the AWS provider: read-only
// access to the native S3 store of one Region, inside the caller's transaction.
type MacieObjects struct {
	// Buckets lists the Region's buckets in name order.
	Buckets func(ctx context.Context, tx *sql.Tx, region string) ([]MacieBucket, error)
	// Objects lists the current objects of a same-Region bucket in key order,
	// or returns sql.ErrNoRows when the Region has no such bucket.
	Objects func(ctx context.Context, tx *sql.Tx, region, bucket string) ([]MacieObject, error)
	// Read returns a complete same-Region object of at most max bytes, or
	// sql.ErrNoRows.
	Read func(ctx context.Context, tx *sql.Tx, region, bucket, key string, max int) ([]byte, error)
}

// MacieBucket is the bucket metadata the native S3 store keeps.
type MacieBucket struct {
	Name    string
	Created time.Time
}

// MacieObject is the metadata of the current version of one object.
type MacieObject struct {
	Key      string
	ETag     string
	Size     int64
	Modified time.Time
}

const (
	macieSchema = `CREATE TABLE IF NOT EXISTS aws_macie_findings(
		n INTEGER PRIMARY KEY AUTOINCREMENT,
		region TEXT NOT NULL, id TEXT NOT NULL, job_id TEXT NOT NULL,
		bucket TEXT NOT NULL, object_key TEXT NOT NULL,
		severity INTEGER NOT NULL CHECK(severity BETWEEN 1 AND 3),
		created_ms INTEGER NOT NULL, document TEXT NOT NULL,
		UNIQUE(region, id));
	CREATE INDEX IF NOT EXISTS aws_macie_findings_region ON aws_macie_findings(region, created_ms)`

	// The user guide states that Macie stores findings for 90 days.
	macieRetention = 90 * 24 * time.Hour
	// Documented quotas: "S3 buckets per sensitive data discovery job: 1,000"
	// and "Custom data identifiers per sensitive data discovery job: 30".
	macieJobBuckets     = 1000
	macieJobIdentifiers = 30

	// Simulator limits, not AWS quotas.
	macieJobLimit    = 1000    // classification jobs kept per Region; Macie has no operation that deletes a job
	macieJobObjects  = 1000    // objects in the buckets of one job
	macieObjectBytes = 1 << 20 // a larger object is not analyzed
	macieJobBytes    = 4 << 20 // bytes one job analyzes
	// macieJobCost bounds bytes analyzed times the regex weight of the job's
	// identifiers. Go's matcher needs at most about 10 ns for each byte and
	// compiled instruction, so the bound keeps a job to a few seconds.
	macieJobCost       = 512 << 20
	macieMatchWeight   = 50    // weight of one identifier beside its instructions: matches, keywords, lines
	macieProgram       = 1000  // compiled instructions of one regex
	macieFindingLimit  = 10000 // retained findings per Region
	macieDefaultPage   = 50    // DescribeBuckets documents 50; the other lists state no default
	macieFindingType   = "SensitiveData:S3Object/CustomIdentifier"
	macieNoSource      = "This provider has no local S3 source for Amazon Macie."
	macieOnlyThisScope = "is not supported by the simulator"
)

var macieTagText = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)

func macieReserved(text string) bool {
	return len(text) >= 4 && strings.EqualFold(text[:4], "aws:")
}

// macieJob refuses, from the request alone, every job setting the simulator
// would otherwise ignore.
func macieJob(input map[string]any) error {
	refuse := func(format string, args ...any) error {
		return Failure("ValidationException", fmt.Sprintf(format, args...))
	}
	if input["jobType"] != "ONE_TIME" {
		return refuse("Only ONE_TIME classification jobs are supported by the simulator; it runs no schedule.")
	}
	for _, member := range []string{"scheduleFrequency", "allowListIds", "managedDataIdentifierIds"} {
		if _, ok := input[member]; ok {
			return refuse("%s %s.", member, macieOnlyThisScope)
		}
	}
	if input["initialRun"] == true {
		return refuse("initialRun applies to recurring jobs, which the simulator does not run.")
	}
	if input["managedDataIdentifierSelector"] != "NONE" {
		return refuse("managedDataIdentifierSelector must be NONE: the simulator has no managed data identifiers, and omitting the selector selects the recommended set.")
	}
	if sampling, ok := Number(input["samplingPercentage"]); ok && sampling != 100 {
		return refuse("samplingPercentage must be 100 or omitted: the simulator analyzes every eligible object.")
	}
	if utf8.RuneCountInString(gitString(input["name"])) > 500 || gitString(input["name"]) == "" {
		return refuse("A job name contains 1-500 characters.")
	}
	if utf8.RuneCountInString(gitString(input["description"])) > 200 {
		return refuse("A job description can contain at most 200 characters.")
	}
	if strings.ContainsFunc(gitString(input["name"])+gitString(input["description"]), unicode.IsControl) {
		return refuse("A job name and description cannot contain control characters.")
	}
	// The model documents the tag lengths without constraining the shape; the
	// characters and the reserved aws: prefix are the AWS tagging rules.
	tags, _ := input["tags"].(map[string]any)
	for key, value := range tags {
		text := gitString(value)
		if n := utf8.RuneCountInString(key); n < 1 || n > 128 || utf8.RuneCountInString(text) > 256 {
			return refuse("A tag key contains 1-128 characters and a tag value at most 256.")
		}
		if !macieTagText.MatchString(key) || !macieTagText.MatchString(text) {
			return refuse("Tag keys and values can contain only letters, numbers, spaces and the characters _ . : / = + - @.")
		}
		if macieReserved(key) || macieReserved(text) {
			return refuse("Tag keys and values cannot begin with aws:, which is reserved.")
		}
	}
	identifiers, _ := input["customDataIdentifierIds"].([]any)
	if len(identifiers) == 0 || len(identifiers) > macieJobIdentifiers {
		return refuse("customDataIdentifierIds must list 1-%d custom data identifiers; they are the only detectors the simulator has.", macieJobIdentifiers)
	}
	seen := map[any]bool{}
	for _, id := range identifiers {
		if seen[id] {
			return refuse("customDataIdentifierIds lists %v more than once.", id)
		}
		seen[id] = true
	}
	definition, _ := input["s3JobDefinition"].(map[string]any)
	for _, member := range []string{"bucketCriteria", "scoping"} {
		if _, ok := definition[member]; ok {
			return refuse("s3JobDefinition.%s %s; name the buckets in bucketDefinitions.", member, macieOnlyThisScope)
		}
	}
	if len(macieJobBucketNames(input)) == 0 {
		return refuse("s3JobDefinition.bucketDefinitions must name at least one bucket.")
	}
	if len(macieJobBucketNames(input)) > macieJobBuckets {
		return refuse("A job can name at most %d buckets.", macieJobBuckets)
	}
	return nil
}

// macieJobBucketNames lists the distinct buckets of a job definition in the
// order they are first named.
func macieJobBucketNames(document map[string]any) []string {
	definition, _ := document["s3JobDefinition"].(map[string]any)
	definitions, _ := definition["bucketDefinitions"].([]any)
	var names []string
	seen := map[string]bool{}
	for _, item := range definitions {
		entry, _ := item.(map[string]any)
		buckets, _ := entry["buckets"].([]any)
		for _, bucket := range buckets {
			if name := gitString(bucket); !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

type macieTarget struct {
	bucket MacieBucket
	object MacieObject
}

type macieFound struct {
	target   macieTarget
	result   map[string]any
	severity int64
}

// maciePlan is a job analyzed outside the write transaction: what was read,
// so the commit can tell whether it is still current, and what was found.
type maciePlan struct {
	identifiers []row
	listings    map[string][]MacieObject
	findings    []macieFound
}

// macieAnalyze reads the job's identifiers and objects in one read
// transaction, releases the store and only then matches, so no other request
// waits for a regular expression. It returns nil for a client token that is
// already stored: the create transaction replays that job without analysis.
func (q *request) macieAnalyze(r *row, token string) (*maciePlan, error) {
	source := q.e.cfg.Macie
	if source.Buckets == nil || source.Objects == nil || source.Read == nil {
		return nil, invalid(macieNoSource)
	}
	definition, _ := r.Document["s3JobDefinition"].(map[string]any)
	definitions, _ := definition["bucketDefinitions"].([]any)
	for _, item := range definitions {
		entry, _ := item.(map[string]any)
		if entry["accountId"] != q.e.cfg.Account {
			return nil, invalid("bucketDefinitions can name only buckets of account %s: the simulator has no member accounts.", q.e.cfg.Account)
		}
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var replay int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		r.Service, r.Region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&replay); err != nil || replay > 0 {
		return nil, err
	}
	// The create transaction checks the job limit again; checking it here
	// first spares a request that will be refused the matching.
	if jobs, err := countKind(tx, r.Service, r.Region, r.Kind, r.Parent); err != nil {
		return nil, err
	} else if jobs >= macieJobLimit {
		return nil, &fault{kind: "limit", message: fmt.Sprintf("The simulator allows at most %d %s resources per scope.", macieJobLimit, r.Kind)}
	}
	plan := &maciePlan{listings: map[string][]MacieObject{}}
	ids, _ := r.Document["customDataIdentifierIds"].([]any)
	var identifiers []*macieCriteria
	var weight int64
	for _, id := range ids {
		stored, err := findBy(tx, r.Service, q.region, "customDataIdentifier", "", gitString(id), "id")
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &fault{kind: "notfound", message: fmt.Sprintf("The custom data identifier %s does not exist in this Region.", gitString(id))}
		}
		if err != nil {
			return nil, err
		}
		criteria, err := macieCriteriaFrom(stored.Document)
		if err != nil {
			return nil, invalid("The custom data identifier %s cannot be used by a job. %s", stored.ID, err)
		}
		criteria.id, criteria.arn, criteria.name = stored.ID, stored.ARN, stored.Name
		identifiers = append(identifiers, criteria)
		plan.identifiers = append(plan.identifiers, stored)
		weight += int64(criteria.instructions) + macieMatchWeight
	}
	created := map[string]time.Time{}
	buckets, err := source.Buckets(q.ctx, tx, q.region)
	if err != nil {
		return nil, err
	}
	for _, bucket := range buckets {
		created[bucket.Name] = bucket.Created
	}
	var targets []macieTarget
	var listed, bytes int64
	for _, name := range macieJobBucketNames(r.Document) {
		objects, err := source.Objects(q.ctx, tx, q.region, name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, invalid("The bucket %s does not exist in this Region.", name)
		}
		if err != nil {
			return nil, err
		}
		plan.listings[name] = objects
		if listed += int64(len(objects)); listed > macieJobObjects {
			return nil, invalid("The buckets of a job can hold at most %d objects in the simulator.", macieJobObjects)
		}
		for _, object := range objects {
			if !macieClassifiable(object.Key) || object.Size > macieObjectBytes {
				continue
			}
			if bytes += object.Size; bytes > macieJobBytes {
				return nil, invalid("A job can analyze at most %d bytes in the simulator.", macieJobBytes)
			}
			targets = append(targets, macieTarget{MacieBucket{name, created[name]}, object})
		}
	}
	// The matching time grows with the bytes analyzed times the size of the
	// compiled expressions, so that product is what the simulator bounds.
	if cost := bytes * weight; cost > macieJobCost {
		return nil, invalid("The job is too large for the simulator: %d bytes to analyze times a regex weight of %d (compiled instructions plus %d for each identifier) is %d, more than %d. Use fewer or smaller objects, fewer identifiers or simpler expressions.",
			bytes, weight, macieMatchWeight, cost, macieJobCost)
	}
	contents := make([][]byte, len(targets))
	for i, target := range targets {
		if contents[i], err = source.Read(q.ctx, tx, q.region, target.bucket.Name, target.object.Key, macieObjectBytes); err != nil {
			return nil, err
		}
	}
	// Nothing below needs the store.
	_ = tx.Rollback()
	if q.e.macieMatching != nil {
		q.e.macieMatching()
	}
	for i, target := range targets {
		if !utf8.Valid(contents[i]) {
			continue
		}
		result, severity, err := macieClassify(q.ctx, strings.TrimPrefix(string(contents[i]), "\ufeff"), identifiers)
		if err != nil {
			return nil, err
		}
		if result != nil {
			result["sizeClassified"] = target.object.Size
			plan.findings = append(plan.findings, macieFound{target, result, severity})
		}
	}
	return plan, nil
}

func macieChanged() error {
	return &fault{kind: "conflict", message: "The buckets, objects or custom data identifiers of the job changed while it was analyzed, or its client token expired; send the request again."}
}

// macieCommitJob stores an analyzed job in the transaction that creates it,
// after checking that what was analyzed is still what the store holds. Any
// refusal or failure leaves no job and no finding.
func (q *request) macieCommitJob(tx *sql.Tx, r *row, plan *maciePlan) error {
	if plan == nil {
		return macieChanged()
	}
	for _, analyzed := range plan.identifiers {
		current, err := findBy(tx, r.Service, q.region, "customDataIdentifier", "", analyzed.ID, "id")
		if errors.Is(err, sql.ErrNoRows) || err == nil && (current.ARN != analyzed.ARN || current.Generation != analyzed.Generation) {
			return macieChanged()
		}
		if err != nil {
			return err
		}
	}
	for name, analyzed := range plan.listings {
		current, err := q.e.cfg.Macie.Objects(q.ctx, tx, q.region, name)
		if errors.Is(err, sql.ErrNoRows) {
			return macieChanged()
		}
		if err != nil {
			return err
		}
		if !slices.EqualFunc(current, analyzed, func(a, b MacieObject) bool {
			return a.Key == b.Key && a.ETag == b.ETag && a.Size == b.Size && a.Modified.Equal(b.Modified)
		}) {
			return macieChanged()
		}
	}
	now := q.now()
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_macie_findings WHERE region=? AND created_ms<=?", q.region, now.Add(-macieRetention).UnixMilli()); err != nil {
		return err
	}
	var retained int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_macie_findings WHERE region=?", q.region).Scan(&retained); err != nil {
		return err
	}
	if retained+len(plan.findings) > macieFindingLimit {
		return &fault{kind: "limit", message: fmt.Sprintf("The job would exceed the simulator limit of %d retained findings in this Region.", macieFindingLimit)}
	}
	for _, found := range plan.findings {
		if err := q.macieStoreFinding(tx, r, found.target, found.result, found.severity, now); err != nil {
			return err
		}
	}
	stamp := now.Format(time.RFC3339Nano)
	r.Document["clientToken"] = q.input["clientToken"]
	r.Document["createdAt"], r.Document["lastRunTime"] = stamp, stamp
	r.Document["initialRun"] = false
	r.Document["jobStatus"] = "COMPLETE"
	r.Document["lastRunErrorStatus"] = map[string]any{"code": "NONE"}
	r.Document["statistics"] = map[string]any{"approximateNumberOfObjectsToProcess": int64(0), "numberOfRuns": int64(1)}
	return nil
}

func (q *request) macieStoreFinding(tx *sql.Tx, job *row, target macieTarget, result map[string]any, severity int64, now time.Time) error {
	id, err := newID("hex:32", "")
	if err != nil {
		return err
	}
	stamp := now.Format(time.RFC3339Nano)
	bucketARN := "arn:aws:s3:::" + target.bucket.Name
	finding := map[string]any{
		"accountId": q.e.cfg.Account, "archived": false, "category": "CLASSIFICATION",
		"classificationDetails": map[string]any{"jobArn": job.ARN, "jobId": job.ID, "originType": "SENSITIVE_DATA_DISCOVERY_JOB", "result": result},
		"count":                 int64(1), "createdAt": stamp, "updatedAt": stamp, "id": id,
		"partition": "aws", "region": q.region, "sample": false,
		"resourcesAffected": map[string]any{
			"s3Bucket": map[string]any{"arn": bucketARN, "name": target.bucket.Name, "createdAt": target.bucket.Created.UTC().Format(time.RFC3339Nano)},
			"s3Object": map[string]any{
				"bucketArn": bucketARN, "key": target.object.Key, "path": target.bucket.Name + "/" + target.object.Key,
				"eTag": strings.Trim(target.object.ETag, `"`), "extension": macieExtension(target.object.Key),
				"lastModified": target.object.Modified.UTC().Format(time.RFC3339Nano), "size": target.object.Size,
			},
		},
		"severity": map[string]any{"description": macieSeverities[severity], "score": severity},
		"type":     macieFindingType,
	}
	document, _, err := encodeRow(row{Document: finding})
	if err != nil {
		return err
	}
	return exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_macie_findings(region,id,job_id,bucket,object_key,severity,created_ms,document)
		VALUES(?,?,?,?,?,?,?,?)`, q.region, id, job.ID, target.bucket.Name, target.object.Key, severity, now.UnixMilli(), document))
}

// macieProject encodes a native answer through the operation's official output shape.
func (q *request) macieProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, _ := enc.project(q.official.Output, out, 0)
	projected, _ := value.(map[string]any)
	return projected, nil
}

// maciePage reads maxResults and nextToken. scope binds a token to the
// filters and the order it was issued for.
func (q *request) maciePage(scope string, total int) (from, to int, err error) {
	size := macieDefaultPage
	if value, ok := Number(q.input["maxResults"]); ok {
		if value < 1 || value > maxListLimit {
			return 0, 0, invalid("maxResults must be 1-%d in the simulator.", maxListLimit)
		}
		size = int(value)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid || after > math.MaxInt32 || after > int64(total) {
			return 0, 0, invalid("The nextToken is not valid for this request.")
		}
		from = int(after)
	}
	return from, min(from+size, total), nil
}

func (q *request) macieNext(out map[string]any, scope string, to, total int) {
	if to < total {
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, int64(to))
	}
}

// macieOrder reads sortCriteria. An attribute outside allowed is refused.
func macieOrder(input map[string]any, allowed ...string) (attribute string, descending bool, err error) {
	criteria, _ := input["sortCriteria"].(map[string]any)
	attribute, _ = criteria["attributeName"].(string)
	if attribute != "" && !slices.Contains(allowed, attribute) {
		return "", false, invalid("Sorting by %s %s; use one of %s.", attribute, macieOnlyThisScope, strings.Join(allowed, ", "))
	}
	return attribute, criteria["orderBy"] == "DESC", nil
}

// macieListJobs answers ListClassificationJobs.
func macieListJobs(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	attribute, descending, err := macieOrder(q.input, "createdAt", "jobStatus", "jobType", "name")
	if err != nil {
		return nil, err
	}
	criteria, _ := q.input["filterCriteria"].(map[string]any)
	type term struct {
		key     string
		values  []any
		exclude bool
	}
	var terms []term
	for _, side := range []string{"includes", "excludes"} {
		items, _ := criteria[side].([]any)
		for _, item := range items {
			t, _ := item.(map[string]any)
			key, comparator := gitString(t["key"]), gitString(t["comparator"])
			values, _ := t["values"].([]any)
			if key != "jobType" && key != "jobStatus" && key != "name" || comparator != "EQ" && comparator != "NE" || len(values) == 0 {
				return nil, invalid("A job filter term needs key jobType, jobStatus or name, comparator EQ or NE and at least one value; %s %s %s.", key, comparator, macieOnlyThisScope)
			}
			// A term keeps a job when its EQ or NE condition holds; an
			// excludes term drops the jobs it would keep.
			terms = append(terms, term{key, values, (comparator == "NE") != (side == "excludes")})
		}
	}
	rows, err := list(q.e.store.db, q.b.spec.Model, q.region, "classificationJob", "")
	if err != nil {
		return nil, err
	}
	var jobs []row
	for _, job := range rows {
		keep := true
		for _, t := range terms {
			matched := false
			for _, value := range t.values {
				matched = matched || job.Document[t.key] == value
			}
			keep = keep && matched != t.exclude
		}
		if keep {
			jobs = append(jobs, job)
		}
	}
	if attribute != "" {
		sort.SliceStable(jobs, func(i, j int) bool {
			a, b := gitString(jobs[i].Document[attribute]), gitString(jobs[j].Document[attribute])
			if descending {
				return a > b
			}
			return a < b
		})
	}
	scope := fingerprint(map[string]any{"filter": q.input["filterCriteria"], "sort": q.input["sortCriteria"]})
	from, to, err := q.maciePage(scope, len(jobs))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, to-from)
	for _, job := range jobs[from:to] {
		summary := map[string]any{}
		for _, member := range []string{"createdAt", "jobId", "jobStatus", "jobType", "lastRunErrorStatus", "name"} {
			summary[member] = job.Document[member]
		}
		definition, _ := job.Document["s3JobDefinition"].(map[string]any)
		summary["bucketDefinitions"] = definition["bucketDefinitions"]
		items = append(items, summary)
	}
	out := map[string]any{"items": items}
	q.macieNext(out, scope, to, len(jobs))
	return q.macieProject(out)
}

// macieDescribeBuckets answers DescribeBuckets from the native S3 store as it
// is at the request, with the simulator's own notion of a classifiable object.
func macieDescribeBuckets(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	sortable := []string{"accountId", "bucketName", "classifiableObjectCount", "classifiableSizeInBytes", "objectCount", "sizeInBytes"}
	attribute, descending, err := macieOrder(q.input, sortable...)
	if err != nil {
		return nil, err
	}
	criteria, _ := q.input["criteria"].(map[string]any)
	for property, value := range criteria {
		condition, _ := value.(map[string]any)
		for operator := range condition {
			if property != "bucketName" || operator != "eq" && operator != "neq" && operator != "prefix" {
				return nil, invalid("The bucket criterion %s.%s %s; filter bucketName with eq, neq or prefix.", property, operator, macieOnlyThisScope)
			}
		}
	}
	name, _ := criteria["bucketName"].(map[string]any)
	source := q.e.cfg.Macie
	if source.Buckets == nil || source.Objects == nil {
		return nil, invalid(macieNoSource)
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	buckets, err := source.Buckets(q.ctx, tx, q.region)
	if err != nil {
		return nil, err
	}
	jobs, err := list(tx, q.b.spec.Model, q.region, "classificationJob", "")
	if err != nil {
		return nil, err
	}
	last := map[string]row{}
	for _, job := range jobs {
		for _, bucket := range macieJobBucketNames(job.Document) {
			last[bucket] = job
		}
	}
	now := q.now().Format(time.RFC3339Nano)
	var found []map[string]any
	for _, bucket := range buckets {
		if eq, ok := name["eq"].([]any); ok && !macieHas(eq, bucket.Name) {
			continue
		}
		if neq, ok := name["neq"].([]any); ok && macieHas(neq, bucket.Name) {
			continue
		}
		if prefix, ok := name["prefix"].(string); ok && !strings.HasPrefix(bucket.Name, prefix) {
			continue
		}
		objects, err := source.Objects(q.ctx, tx, q.region, bucket.Name)
		if err != nil {
			return nil, err
		}
		var size, classifiable, classifiableSize int64
		for _, object := range objects {
			size += object.Size
			if macieClassifiable(object.Key) {
				classifiable++
				classifiableSize += object.Size
			}
		}
		count := int64(len(objects))
		details := map[string]any{"isDefinedInJob": "FALSE", "isMonitoredByJob": "FALSE"}
		if job, ok := last[bucket.Name]; ok {
			details["isDefinedInJob"], details["lastJobId"], details["lastJobRunTime"] = "TRUE", job.ID, job.Document["lastRunTime"]
		}
		found = append(found, map[string]any{
			"accountId": q.e.cfg.Account, "bucketArn": "arn:aws:s3:::" + bucket.Name,
			"bucketName": bucket.Name, "bucketCreatedAt": bucket.Created.UTC().Format(time.RFC3339Nano),
			"region": q.region, "lastUpdated": now, "objectCount": count, "sizeInBytes": size,
			"classifiableObjectCount": classifiable, "classifiableSizeInBytes": classifiableSize,
			"unclassifiableObjectCount":       map[string]any{"fileType": count - classifiable, "storageClass": int64(0), "total": count - classifiable},
			"unclassifiableObjectSizeInBytes": map[string]any{"fileType": size - classifiableSize, "storageClass": int64(0), "total": size - classifiableSize},
			"jobDetails":                      details,
		})
	}
	if attribute != "" && attribute != "bucketName" && attribute != "accountId" || descending {
		sort.SliceStable(found, func(i, j int) bool {
			a, b := found[i][attribute], found[j][attribute]
			if x, numeric := a.(int64); numeric {
				if descending {
					return x > b.(int64)
				}
				return x < b.(int64)
			}
			// accountId is the same for every bucket, so names decide.
			return descending && found[i]["bucketName"].(string) > found[j]["bucketName"].(string)
		})
	}
	scope := fingerprint(map[string]any{"criteria": q.input["criteria"], "sort": q.input["sortCriteria"]})
	from, to, err := q.maciePage(scope, len(found))
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, to-from)
	for _, bucket := range found[from:to] {
		items = append(items, bucket)
	}
	out := map[string]any{"buckets": items}
	q.macieNext(out, scope, to, len(found))
	return q.macieProject(out)
}

func macieHas(values []any, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}
