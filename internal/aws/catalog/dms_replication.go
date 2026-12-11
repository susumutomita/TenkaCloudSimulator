package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// AWS Database Migration Service: replication instances, Amazon S3 endpoints,
// replication tasks and DMS Serverless replication configurations, kept in the
// service's own tables. A task or a serverless replication runs one bounded
// full load from a local S3 source endpoint to a local S3 target endpoint
// through the trusted DMSBridge, inside the request transaction, and keeps a
// per-table checkpoint that a later resume-processing start honours.

// DMSProblem is an expected refusal of the trusted bridge (a missing role,
// bucket or object, a denied permission, a limit). Any other error from the
// bridge is an infrastructure failure.
type DMSProblem struct{ Message string }

func (p *DMSProblem) Error() string { return p.Message }

// DMSObject is one source object read by the bridge.
type DMSObject struct {
	Key  string
	Data []byte
}

// DMSRead lists the objects directly under Prefix of Bucket and reads them
// with the permissions of the service access role Role.
type DMSRead struct {
	Region, Role, Bucket, Prefix string
	MaxObjects, MaxBytes         int
}

// DMSWrite writes one object with the permissions of the service access role.
type DMSWrite struct {
	Region, Role, Bucket, Key string
	Data                      []byte
}

// DMSBridge is trusted composition supplied by the AWS provider. Both
// functions work in the caller's transaction; refusals are *DMSProblem.
type DMSBridge struct {
	Read  func(context.Context, *sql.Tx, DMSRead) ([]DMSObject, error)
	Write func(context.Context, *sql.Tx, DMSWrite) error
}

const (
	dmsMaxInstances        = 60   // documented quota: replication instances per Region
	dmsMaxEndpoints        = 1000 // documented quota: endpoints per Region
	dmsMaxTasks            = 600  // documented quota: tasks per Region
	dmsMaxTasksPerInstance = 200  // documented quota: tasks per replication instance
	dmsMaxConfigs          = 100  // documented quota: DMS Serverless replications
	dmsMaxStorage          = 30000
	dmsMaxTables           = 10      // the simulator's choice: tables in one external table definition
	dmsMaxColumns          = 100     // the simulator's choice: columns of one table
	dmsMaxObjects          = 16      // the simulator's choice: source objects of one table
	dmsMaxRunBytes         = 8 << 20 // the simulator's choice: source bytes read by one run
	dmsDefaultEngine       = "3.5.4"
	dmsIDAlphabet          = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

const dmsSchema = `
CREATE TABLE IF NOT EXISTS aws_dms_instances(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE, doc TEXT NOT NULL,
	UNIQUE(region, ident));
CREATE TABLE IF NOT EXISTS aws_dms_endpoints(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE, doc TEXT NOT NULL,
	UNIQUE(region, ident));
CREATE TABLE IF NOT EXISTS aws_dms_tasks(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
	instance INTEGER NOT NULL REFERENCES aws_dms_instances(seq),
	source INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	target INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	doc TEXT NOT NULL, tables TEXT NOT NULL DEFAULT '[]',
	UNIQUE(region, ident));
CREATE TABLE IF NOT EXISTS aws_dms_configs(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, ident TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
	source INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	target INTEGER NOT NULL REFERENCES aws_dms_endpoints(seq),
	doc TEXT NOT NULL, replication TEXT NOT NULL, tables TEXT NOT NULL DEFAULT '[]',
	UNIQUE(region, ident));`

var (
	// Endpoint and task identifiers: a letter first, letters, digits and
	// single hyphens, no trailing hyphen.
	dmsIdent     = regexp.MustCompile(`^[A-Za-z](?:[A-Za-z0-9]|-[A-Za-z0-9])*$`)
	dmsRoleARN   = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:role/[\w+=,.@-]{1,64}$`)
	dmsBucket    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	dmsClass     = regexp.MustCompile(`^dms\.[a-z0-9]+\.[a-z0-9]+$`)
	dmsVersions  = map[string]bool{"3.5.4": true, "3.6.1": true}
	dmsDCUs      = map[int64]bool{1: true, 2: true, 4: true, 8: true, 16: true, 32: true, 64: true, 128: true, 192: true, 256: true, 384: true}
	dmsNotLoaded = errors.New("dms: no row")
)

func dmsNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundFault", message: fmt.Sprintf(format, args...)}
}

func dmsState(format string, args ...any) error {
	return &fault{kind: "conflict", code: "InvalidResourceStateFault", message: fmt.Sprintf(format, args...)}
}

func dmsExists(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ResourceAlreadyExistsFault", message: fmt.Sprintf(format, args...)}
}

func dmsQuota(format string, args ...any) error {
	return &fault{kind: "limit", code: "ResourceQuotaExceededFault", message: fmt.Sprintf(format, args...)}
}

// dmsIdentifier applies the documented identifier rule.
func dmsIdentifier(member, value string, max int) error {
	if len(value) > max || !dmsIdent.MatchString(value) {
		return invalid("%s must be 1 to %d letters, digits or hyphens, begin with a letter, and must not end with a hyphen or contain two consecutive hyphens.", member, max)
	}
	return nil
}

// dmsText refuses control characters in stored text. JSON documents may hold
// tab, line feed and carriage return as whitespace.
func dmsText(member, value string, document bool) error {
	for _, r := range value {
		if unicode.IsControl(r) && !(document && (r == '\n' || r == '\r' || r == '\t')) {
			return invalid("%s must not contain control characters.", member)
		}
	}
	return nil
}

// dmsRefuse names the first supplied member the local service does not serve.
func dmsRefuse(input map[string]any, members ...string) error {
	for _, member := range members {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported by the local Database Migration Service.", member)
		}
	}
	return nil
}

func (q *request) dmsARN(kind, id string) string {
	return fmt.Sprintf("arn:aws:dms:%s:%s:%s:%s", q.region, q.e.cfg.Account, kind, id)
}

// dmsResourceID returns the ResourceIdentifier or a generated suffix.
func dmsResourceID(input map[string]any) (string, error) {
	if id, ok := input["ResourceIdentifier"].(string); ok {
		if err := dmsIdentifier("ResourceIdentifier", id, 31); err != nil {
			return "", err
		}
		return id, nil
	}
	buf := make([]byte, 26)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	for i := range buf {
		buf[i] = dmsIDAlphabet[int(buf[i])%len(dmsIDAlphabet)]
	}
	return string(buf), nil
}

func dmsTime(t time.Time) string { return t.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano) }

func (q *request) dmsOutput(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// Every handler passes a map, which the structure projection always accepts.
	raw, _ := enc.project(q.official.Output, out, 0)
	projected, _ := raw.(map[string]any)
	return projected, nil
}

// dmsRow is one stored record of the service's own tables.
type dmsRow struct {
	Seq                    int64
	Ident, ARN             string
	Instance, Source, Dest int64
	Doc                    map[string]any
	Tables                 []dmsTable
	Replication            map[string]any
}

func dmsDecode(text string, into any) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("stored Database Migration Service record is damaged: %w", err)
	}
	return nil
}

func dmsEncode(value any) string {
	// Stored values are maps, lists, strings, numbers and booleans only.
	data, _ := json.Marshal(stored(value))
	return string(data)
}

// dmsLoad reads one row of table by ARN in the request Region.
func (q *request) dmsLoad(db querier, table, arn string) (dmsRow, error) {
	var r dmsRow
	var doc, tables, replication string
	var err error
	switch table {
	case "aws_dms_tasks":
		err = db.QueryRow("SELECT seq,ident,arn,instance,source,target,doc,tables,'' FROM aws_dms_tasks WHERE region=? AND arn=?", q.region, arn).
			Scan(&r.Seq, &r.Ident, &r.ARN, &r.Instance, &r.Source, &r.Dest, &doc, &tables, &replication)
	case "aws_dms_configs":
		err = db.QueryRow("SELECT seq,ident,arn,0,source,target,doc,tables,replication FROM aws_dms_configs WHERE region=? AND arn=?", q.region, arn).
			Scan(&r.Seq, &r.Ident, &r.ARN, &r.Instance, &r.Source, &r.Dest, &doc, &tables, &replication)
	default:
		err = db.QueryRow("SELECT seq,ident,arn,doc FROM "+table+" WHERE region=? AND arn=?", q.region, arn).Scan(&r.Seq, &r.Ident, &r.ARN, &doc)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return r, dmsNotLoaded
	}
	if err != nil {
		return r, err
	}
	return r, dmsFill(&r, doc, tables, replication)
}

func dmsFill(r *dmsRow, doc, tables, replication string) error {
	if err := dmsDecode(doc, &r.Doc); err != nil {
		return err
	}
	if tables != "" {
		if err := dmsDecode(tables, &r.Tables); err != nil {
			return err
		}
	}
	if replication != "" {
		if err := dmsDecode(replication, &r.Replication); err != nil {
			return err
		}
	}
	if r.Doc == nil {
		return errors.New("stored Database Migration Service record is damaged: empty document")
	}
	return nil
}

func (q *request) dmsCount(tx *sql.Tx, query string, args ...any) (int, error) {
	var n int
	err := tx.QueryRowContext(q.ctx, query, args...).Scan(&n)
	return n, err
}

// dmsFilters returns the Filters member as name -> accepted values, refusing
// names the operation does not document.
func dmsFilters(input map[string]any, valid ...string) (map[string][]string, error) {
	out := map[string][]string{}
	items, _ := input["Filters"].([]any)
	for _, item := range items {
		f, _ := item.(map[string]any)
		name, _ := f["Name"].(string)
		found := false
		for _, v := range valid {
			found = found || v == name
		}
		if !found {
			return nil, invalid("Filter name %q is not supported; valid filter names: %s.", name, strings.Join(valid, " | "))
		}
		values, _ := f["Values"].([]any)
		for _, v := range values {
			if s, ok := v.(string); ok {
				out[name] = append(out[name], s)
			}
		}
		if len(values) == 0 {
			out[name] = append(out[name], "\x00none")
		}
	}
	return out, nil
}

// dmsMatch reports whether value satisfies the named filter (any of its values).
func dmsMatch(filters map[string][]string, name, value string) bool {
	values, ok := filters[name]
	if !ok {
		return true
	}
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// dmsPage parses Marker and MaxRecords. min and max bound MaxRecords as the
// operation documents; def is the documented default.
func (q *request) dmsPage(min, max, def int, epoch ...string) (after int64, limit int, scope string, err error) {
	limit = def
	if n, ok := q.input["MaxRecords"].(int64); ok {
		if n < int64(min) || n > int64(max) {
			return 0, 0, "", invalid("MaxRecords must be between %d and %d.", min, max)
		}
		limit = int(n)
	}
	scope = q.region + ":" + fingerprint(q.input, "Marker", "MaxRecords")[:16]
	for _, e := range epoch {
		// Bind the marker to the checkpoint it pages, so a later run invalidates it.
		scope += ":" + fingerprint(map[string]any{"epoch": e})[:16]
	}
	if marker, ok := q.input["Marker"].(string); ok {
		raw, decodeErr := base64.RawURLEncoding.DecodeString(marker)
		parts := strings.Split(string(raw), "|")
		if decodeErr != nil || len(parts) != 3 || parts[0] != "dms1" || parts[1] != scope {
			return 0, 0, "", invalid("Marker is not valid for this request.")
		}
		after, err = strconv.ParseInt(parts[2], 10, 64)
		if err != nil || after < 0 {
			return 0, 0, "", invalid("Marker is not valid for this request.")
		}
	}
	return after, limit, scope, nil
}

func dmsMarker(scope string, last int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte("dms1|" + scope + "|" + strconv.FormatInt(last, 10)))
}

// dmsList pages the rows of table in creation order. keep decides whether a
// row matches; view renders it. An empty first page is ResourceNotFoundFault,
// as the DMS waiters (EndpointDeleted, ReplicationTaskDeleted,
// ReplicationInstanceDeleted) expect from a Describe call that matches nothing.
func (q *request) dmsList(table, member, noun string, min, max, def int, keep func(dmsRow) bool, view func(dmsRow) map[string]any) (map[string]any, error) {
	after, limit, scope, err := q.dmsPage(min, max, def)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	columns := "seq,ident,arn,0,0,0,doc,'',''"
	switch table {
	case "aws_dms_tasks":
		columns = "seq,ident,arn,instance,source,target,doc,tables,''"
	case "aws_dms_configs":
		columns = "seq,ident,arn,0,source,target,doc,tables,replication"
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+columns+" FROM "+table+" WHERE region=? AND seq>? ORDER BY seq", q.region, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		var r dmsRow
		var doc, tables, replication string
		if err := rows.Scan(&r.Seq, &r.Ident, &r.ARN, &r.Instance, &r.Source, &r.Dest, &doc, &tables, &replication); err != nil {
			return nil, err
		}
		if err := dmsFill(&r, doc, tables, replication); err != nil {
			return nil, err
		}
		if !keep(r) {
			continue
		}
		if len(items) == limit {
			more = true
			break
		}
		items = append(items, view(r))
		last = r.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 && after == 0 {
		return nil, dmsNotFound("No %s found matching provided filters.", noun)
	}
	out := map[string]any{member: items}
	if more {
		out["Marker"] = dmsMarker(scope, last)
	}
	return q.dmsOutput(out)
}

// ---- Replication instances ----

func dmsCreateInstance(q *request) (map[string]any, error) {
	in := q.input
	if err := dmsRefuse(in, "Tags", "AvailabilityZone", "VpcSecurityGroupIds", "ReplicationSubnetGroupIdentifier", "PreferredMaintenanceWindow",
		"KmsKeyId", "DnsNameServers", "NetworkType", "KerberosAuthenticationSettings"); err != nil {
		return nil, err
	}
	ident, _ := in["ReplicationInstanceIdentifier"].(string)
	if err := dmsIdentifier("ReplicationInstanceIdentifier", ident, 63); err != nil {
		return nil, err
	}
	ident = strings.ToLower(ident)
	class, _ := in["ReplicationInstanceClass"].(string)
	if !dmsClass.MatchString(class) {
		return nil, invalid("ReplicationInstanceClass must look like dms.<family>.<size>, for example dms.t3.medium.")
	}
	if multi, _ := in["MultiAZ"].(bool); multi {
		return nil, invalid("MultiAZ true is not supported by the local Database Migration Service.")
	}
	version := dmsDefaultEngine
	if v, ok := in["EngineVersion"].(string); ok {
		if !dmsVersions[v] {
			return nil, invalid("EngineVersion %q cannot be used to create a replication instance; versions 3.5.4 and 3.6.1 can.", v)
		}
		version = v
	}
	doc := map[string]any{"ReplicationInstanceIdentifier": ident, "ReplicationInstanceClass": class, "ReplicationInstanceStatus": "available",
		"InstanceCreateTime": dmsTime(q.now()), "MultiAZ": false, "EngineVersion": version, "AutoMinorVersionUpgrade": true, "PubliclyAccessible": true}
	if n, ok := in["AllocatedStorage"].(int64); ok {
		if n < 1 || n > dmsMaxStorage {
			return nil, invalid("AllocatedStorage must be between 1 and %d gigabytes.", dmsMaxStorage)
		}
		doc["AllocatedStorage"] = n
	}
	for _, member := range []string{"AutoMinorVersionUpgrade", "PubliclyAccessible"} {
		if v, ok := in[member].(bool); ok {
			doc[member] = v
		}
	}
	id, err := dmsResourceID(in)
	if err != nil {
		return nil, err
	}
	arn := q.dmsARN("rep", id)
	doc["ReplicationInstanceArn"] = arn
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_instances WHERE region=? AND (ident=? OR arn=?)", q.region, ident, arn); err != nil || n > 0 {
			if err == nil {
				err = dmsExists("Replication instance %s already exists.", ident)
			}
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_instances WHERE region=?", q.region); err != nil || n >= dmsMaxInstances {
			if err == nil {
				err = dmsQuota("At most %d replication instances can exist in a Region.", dmsMaxInstances)
			}
			return err
		}
		_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_dms_instances(region,ident,arn,doc) VALUES(?,?,?,?)", q.region, ident, arn, dmsEncode(doc))
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"ReplicationInstance": doc})
}

func dmsDescribeInstances(q *request) (map[string]any, error) {
	filters, err := dmsFilters(q.input, "replication-instance-arn", "replication-instance-id", "replication-instance-class", "engine-version")
	if err != nil {
		return nil, err
	}
	return q.dmsList("aws_dms_instances", "ReplicationInstances", "replication instances", 20, 100, 100, func(r dmsRow) bool {
		class, _ := r.Doc["ReplicationInstanceClass"].(string)
		version, _ := r.Doc["EngineVersion"].(string)
		return dmsMatch(filters, "replication-instance-arn", r.ARN) && dmsMatch(filters, "replication-instance-id", r.Ident) &&
			dmsMatch(filters, "replication-instance-class", class) && dmsMatch(filters, "engine-version", version)
	}, func(r dmsRow) map[string]any { return r.Doc })
}

func dmsDeleteInstance(q *request) (map[string]any, error) {
	arn, _ := q.input["ReplicationInstanceArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var doc map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.dmsLoad(tx, "aws_dms_instances", arn)
		if errors.Is(err, dmsNotLoaded) {
			return dmsNotFound("Replication instance %s does not exist.", arn)
		}
		if err != nil {
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_tasks WHERE instance=?", r.Seq); err != nil || n > 0 {
			if err == nil {
				err = dmsState("Replication instance %s still has %d replication tasks; delete them first.", r.Ident, n)
			}
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_dms_instances WHERE seq=?", r.Seq); err != nil {
			return err
		}
		doc = r.Doc
		doc["ReplicationInstanceStatus"] = "deleting"
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"ReplicationInstance": doc})
}
