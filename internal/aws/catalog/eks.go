package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Amazon EKS keeps clusters, managed node groups and access entries in the
// shared catalog table, so clusters stored by the earlier catalog-only
// release still load and the generic tag operations reach every resource.
// Access policy associations have their own table, removed with their entry.
const eksSchema = `
CREATE TABLE IF NOT EXISTS aws_eks_access_policies(
 entry TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 policy TEXT NOT NULL, scope TEXT NOT NULL,
 associated INTEGER NOT NULL, modified INTEGER NOT NULL,
 PRIMARY KEY(entry, policy));`

const (
	// eksSettle is how long creation and deletion take on the engine clock.
	// AWS documents no duration; five seconds is the simulator's choice.
	eksSettle = 5 * time.Second
	// Private document members. Outputs are projected through the official
	// shapes, which have neither member, so they never reach a client.
	eksReadyAt  = "simulatorReadyAt"
	eksDeleteAt = "simulatorDeleteAt"
	// Quotas from "Amazon Elastic Kubernetes Service endpoints and quotas".
	eksClusterQuota     = 100
	eksNodegroupQuota   = 30
	eksNodesQuota       = 450
	eksAccessEntryQuota = 3000
	eksPublicCIDRQuota  = 40
)

// eksVersion is one row of the Amazon EKS Kubernetes release calendar: the
// version can be created from its Amazon EKS release until the end of its
// extended support (both 00:00 UTC).
type eksVersion struct {
	version                         string
	release, endStandard, endExtend time.Time
}

func eksDay(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// eksVersions is the release calendar of "Understand the Kubernetes version
// lifecycle on EKS" as read on 2026-12-13.
var eksVersions = []eksVersion{
	{"1.37", eksDay(2026, 10, 1), eksDay(2027, 12, 1), eksDay(2028, 12, 1)},
	{"1.36", eksDay(2026, 6, 2), eksDay(2027, 8, 2), eksDay(2028, 8, 2)},
	{"1.35", eksDay(2026, 1, 27), eksDay(2027, 3, 27), eksDay(2028, 3, 27)},
	{"1.34", eksDay(2025, 10, 2), eksDay(2026, 12, 2), eksDay(2027, 12, 2)},
	{"1.33", eksDay(2025, 5, 29), eksDay(2026, 7, 29), eksDay(2027, 7, 29)},
	{"1.32", eksDay(2025, 1, 23), eksDay(2026, 3, 23), eksDay(2027, 3, 23)},
}

// eksAvailable reports whether a version can be created at now.
func eksAvailable(version string, now time.Time) bool {
	for _, v := range eksVersions {
		if v.version == version {
			return !now.Before(v.release) && now.Before(v.endExtend)
		}
	}
	return false
}

func eksAvailableList(now time.Time) string {
	var out []string
	for _, v := range eksVersions {
		if eksAvailable(v.version, now) {
			out = append(out, v.version)
		}
	}
	return strings.Join(out, ", ")
}

var (
	eksName      = regexp.MustCompile(`^[0-9A-Za-z][A-Za-z0-9\-_]*$`)
	eksRoleARN   = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):role/(?:[\x21-\x7E]+/)*([\w+=,.@-]{1,64})$`)
	eksPrincipal = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):(user|role)/(?:[\x21-\x7E]+/)*([\w+=,.@-]{1,64})$`)
)

// eksFault carries the members the official EKS error shapes add beside
// the message, such as clusterName and nodegroupName.
func eksFault(kind, code, cluster, nodegroup, format string, args ...any) *fault {
	f := &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...), fields: map[string]any{}}
	if cluster != "" {
		f.fields["clusterName"] = cluster
	}
	if nodegroup != "" {
		f.fields["nodegroupName"] = nodegroup
	}
	return f
}

func eksInvalid(cluster, format string, args ...any) *fault {
	return eksFault("validation", "InvalidParameterException", cluster, "", format, args...)
}

func eksState(cluster, format string, args ...any) *fault {
	return eksFault("validation", "InvalidRequestException", cluster, "", format, args...)
}

func eksInUse(cluster, nodegroup, format string, args ...any) *fault {
	return eksFault("conflict", "ResourceInUseException", cluster, nodegroup, format, args...)
}

func eksMissing(cluster, nodegroup, format string, args ...any) *fault {
	return eksFault("notfound", "ResourceNotFoundException", cluster, nodegroup, format, args...)
}

func eksLimit(cluster, format string, args ...any) *fault {
	return eksFault("limit", "ResourceLimitExceededException", cluster, "", format, args...)
}

// eksPhase evaluates a stored cluster or node group at the engine clock. A
// row whose deletion has finished is gone: it is never returned and the next
// EKS write in its Region removes it.
func eksPhase(document map[string]any, now time.Time) (status string, gone bool) {
	if at, ok := eksTime(document[eksDeleteAt]); ok {
		if !now.Before(at.Add(eksSettle)) {
			return "", true
		}
		return "DELETING", false
	}
	if at, ok := eksTime(document[eksReadyAt]); ok {
		if now.Before(at) {
			return "CREATING", false
		}
		return "ACTIVE", false
	}
	// A cluster stored by the catalog-only release has no lifecycle marker.
	// It was never checked against the rules of this release, so it keeps
	// its stored status.
	status, _ = document["status"].(string)
	return status, false
}

func eksTime(value any) (time.Time, bool) {
	text, ok := value.(string)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	return t, err == nil
}

func eksStamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (q *request) eksClusterARN(name string) string {
	return fmt.Sprintf("arn:aws:eks:%s:%s:cluster/%s", q.region, q.e.cfg.Account, name)
}

// eksLive reads one resource of a kind by its documented name and answers
// sql.ErrNoRows when it is missing or its deletion has finished.
func (q *request) eksLive(db querier, kind, parent, name string) (row, error) {
	r, err := findBy(db, "eks", q.region, kind, parent, name, "name")
	if err != nil {
		return row{}, err
	}
	if _, gone := eksPhase(r.Document, q.now()); gone {
		return row{}, sql.ErrNoRows
	}
	return r, nil
}

// eksCluster reads a live cluster or answers ResourceNotFoundException.
func (q *request) eksCluster(db querier, name string) (row, error) {
	r, err := q.eksLive(db, "cluster", "", name)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, eksMissing(name, "", "No cluster found for name: %s.", name)
	}
	return r, err
}

// eksPurge removes rows of the request's Region whose deletion has finished.
// It runs inside an EKS write transaction and changes nothing a client sees.
func (q *request) eksPurge(tx *sql.Tx) error {
	for _, kind := range []string{"nodegroup", "cluster"} {
		rows, err := eksRegionKind(tx, q.region, kind)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if _, gone := eksPhase(r.Document, q.now()); gone {
				if err := deleteRow(tx, r); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func eksRegionKind(db querier, region, kind string) ([]row, error) {
	rows, err := db.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service='eks' AND region=? AND kind=? ORDER BY seq", region, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// eksLiveCount counts the live rows of a kind under a parent at the engine
// clock, inside the caller's write transaction.
func (q *request) eksLiveCount(tx *sql.Tx, kind, parent string) (int, error) {
	rows, err := list(tx, "eks", q.region, kind, parent)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rows {
		if _, gone := eksPhase(r.Document, q.now()); !gone {
			n++
		}
	}
	return n, nil
}

// eksTokenReplay answers a client token used before in this Region for the
// same operation: the same request returns the resource it created, another
// request is refused. It runs inside the write transaction.
func (q *request) eksTokenReplay(tx *sql.Tx, cluster string) (row, bool, error) {
	token, _ := q.input["clientRequestToken"].(string)
	if token == "" {
		return row{}, false, nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service='eks' AND region=? AND operation=? AND token=? AND created>?",
		q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	if previous != fingerprint(q.input, "clientRequestToken") {
		return row{}, false, eksInvalid(cluster, "The clientRequestToken was already used with different parameters.")
	}
	r, err := findARN(tx, "eks", arn)
	if err == nil {
		if _, gone := eksPhase(r.Document, q.now()); !gone {
			return r, true, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return row{}, false, err
	}
	return row{}, false, eksInvalid(cluster, "The resource created with this clientRequestToken no longer exists.")
}

// eksRecordToken stores the client token of a successful write. An expired
// receipt with the same key is replaced, so lookup and storage agree on one
// lifetime.
func (q *request) eksRecordToken(tx *sql.Tx, arn string) error {
	token, _ := q.input["clientRequestToken"].(string)
	if token == "" {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE service='eks' AND created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE service='eks'").Scan(&n); err != nil {
		return err
	}
	if n >= maxIdempotencyRows {
		return eksLimit("", "The simulator keeps at most %d EKS client tokens; retry without clientRequestToken or after older tokens expire.", maxIdempotencyRows)
	}
	_, err := tx.Exec(`INSERT INTO aws_catalog_idempotency(service,region,operation,token,fingerprint,arn,created) VALUES('eks',?,?,?,?,?,?)
		ON CONFLICT(service,region,operation,token) DO UPDATE SET fingerprint=excluded.fingerprint, arn=excluded.arn, created=excluded.created`,
		q.region, q.op.Name, token, fingerprint(q.input, "clientRequestToken"), arn, q.now().Unix())
	return err
}

// eksPage pages rows already ordered by sequence. The token binds the
// operation, Region and scope and names the last sequence returned.
func (q *request) eksPage(seqs []int64, scope string) (from, to int, next string, err error) {
	limit := 100
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			if !slices.Contains(q.official.Errors, "InvalidParameterException") && !slices.Contains(q.official.Errors, "InvalidRequestException") {
				// ListAccessPolicies models no client error; the common
				// ValidationError (HTTP 400) answers.
				return 0, 0, "", &fault{kind: "missing", code: "ValidationError", message: "The nextToken is not valid for this request."}
			}
			return 0, 0, "", eksInvalid("", "The nextToken is not valid for this request.")
		}
		for from < len(seqs) && seqs[from] <= after {
			from++
		}
	}
	to = min(from+limit, len(seqs))
	if to < len(seqs) {
		next = pageToken(q.op.Name, q.region, scope, seqs[to-1])
	}
	return from, to, next, nil
}

// eksText refuses text members that hold control characters, which no EKS
// name, label or Kubernetes identity can carry.
func eksText(cluster, member, value string) error {
	if strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return eksInvalid(cluster, "%s must not contain control characters.", member)
	}
	return nil
}

func eksCIDR(value string, ipv6 bool) bool {
	ip, network, err := net.ParseCIDR(value)
	if err != nil || network.String() != value {
		return false
	}
	return ipv6 || ip.To4() != nil
}

func eksStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

func eksAnyStrings(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// eksOutput projects one stored resource through an official member shape,
// with its status evaluated at the engine clock and its tags.
func (q *request) eksOutput(member string, r row) map[string]any {
	document := map[string]any{}
	for key, value := range r.Document {
		document[key] = value
	}
	if status, _ := eksPhase(r.Document, q.now()); status != "" && r.Kind != "accessEntry" {
		document["status"] = status
	}
	if len(r.Tags) > 0 {
		tags := map[string]any{}
		for k, v := range r.Tags {
			tags[k] = v
		}
		document["tags"] = tags
	}
	shape := q.b.model.shape(q.official.Output)
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, _ := enc.project(shape.Members[member].Shape, document, 0)
	return map[string]any{member: value}
}

// eksTagsOnCreate checks eks:TagResource on a new resource that carries tags,
// as the service authorization reference lists it for the create operation.
func (q *request) eksTagsOnCreate(arn string) (map[string]string, error) {
	tags := map[string]string{}
	given, _ := q.input["tags"].(map[string]any)
	for k, v := range given {
		text, _ := v.(string)
		tags[k] = text
	}
	if len(tags) == 0 {
		return tags, nil
	}
	return tags, q.authorizeAction("eks:TagResource", arn)
}

// eksReservedTags refuses tag keys and values that start with aws: in any
// letter case, which the TagMap documentation reserves for AWS use.
func eksReservedTags(cluster string, input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	for k, v := range tags {
		value, _ := v.(string)
		for _, text := range []string{k, value} {
			if len(text) >= 4 && strings.EqualFold(text[:4], "aws:") {
				return eksInvalid(cluster, "Tag keys and values can't start with aws: in any letter case; the prefix is reserved for AWS use.")
			}
		}
	}
	return nil
}

// eksTagged lets the generic tag operations reach only live rows.
func eksTagged(q *request) (map[string]any, error) {
	if err := eksReservedTags("", q.input); err != nil {
		return nil, err
	}
	arn, _ := q.input["resourceArn"].(string)
	if r, err := findARN(q.e.store.db, "eks", arn); err == nil {
		if _, gone := eksPhase(r.Document, q.now()); gone && r.Kind != "accessEntry" {
			if err := q.authorize(arn); err != nil {
				return nil, err
			}
			return nil, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if q.op.Kind == ListTags {
		return q.listTags()
	}
	return q.tag()
}

// eksOneOf refuses a value outside the listed ones.
func eksOneOf(cluster, member, value string, allowed ...string) error {
	if !slices.Contains(allowed, value) {
		return eksInvalid(cluster, "%s must be one of %s.", member, strings.Join(allowed, ", "))
	}
	return nil
}
