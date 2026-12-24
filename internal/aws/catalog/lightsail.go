package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Lightsail keeps block storage disks, static IPs and instances as
// service-owned rows. A disk is a record of a size and a location, a static IP
// a reserved documentation address, an instance a record of a blueprint and a
// bundle: no virtual machine, volume or network exists. The table therefore
// holds no instance in any state but pending and stopped, and an attachment is
// the host column alone: a disk or a static IP has at most one host, a host at
// most one static IP and one disk per path, and no host can be deleted while
// something is attached to it.
const lightsailSchema = `
CREATE TABLE IF NOT EXISTS aws_lightsail_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('Disk','StaticIp','Instance')),
 name TEXT NOT NULL,
 id TEXT NOT NULL UNIQUE,
 document TEXT NOT NULL,
 tags TEXT NOT NULL,
 state TEXT CHECK(state IN ('pending','stopped')),
 host INTEGER REFERENCES aws_lightsail_resources(seq),
 path TEXT,
 UNIQUE(region,name),
 UNIQUE(host,path),
 CHECK((state IS NOT NULL)=(kind='Instance')),
 CHECK(host IS NULL OR kind<>'Instance'),
 CHECK((path IS NOT NULL)=(kind='Disk' AND host IS NOT NULL)));
CREATE UNIQUE INDEX IF NOT EXISTS aws_lightsail_static_ip_host ON aws_lightsail_resources(host) WHERE kind='StaticIp';
`

const (
	lightsailDiskLimit   = 100 // simulator choice per Region
	lightsailStaticLimit = 5   // documented default quota per Region
	lightsailTagLimit    = 50  // documented quota per resource
	lightsailMinDiskGB   = 8   // documented minimum
	lightsailMaxDiskGB   = 16000
	lightsailPageSize    = 25 // simulator choice
	lightsailNameLimit   = 255
	// lightsailAddressPrefix is the RFC 5737 TEST-NET-3 documentation block.
	lightsailAddressPrefix = "203.0.113."
	// lightsailAllZones is the availabilityZone the AWS CLI examples show for a static IP.
	lightsailAllZones = "all"
)

var lightsailTagChars = regexp.MustCompile(`^[+\-=._:/@ ]$`)

func lightsailText(value any) string {
	text, _ := value.(string)
	return text
}

// lightsailInit creates the table. A table of the first release, which knew
// disks and static IPs only, is copied into the present one with its rows.
func (e *Engine) lightsailInit() error {
	tx, err := e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var first sql.NullBool
	if err := tx.QueryRow(`SELECT count(*)>0 AND sum(name='host')=0 FROM pragma_table_info('aws_lightsail_resources')`).Scan(&first); err != nil {
		return err
	}
	statements := []string{lightsailSchema}
	if first.Bool {
		statements = []string{
			`ALTER TABLE aws_lightsail_resources RENAME TO aws_lightsail_resources_v1`,
			lightsailSchema,
			`INSERT INTO aws_lightsail_resources(seq,region,kind,name,id,document,tags) SELECT seq,region,kind,name,id,document,tags FROM aws_lightsail_resources_v1`,
			`DROP TABLE aws_lightsail_resources_v1`,
		}
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type lightsailReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type lightsailRow struct {
	seq      int64
	region   string
	kind     string
	name, id string
	doc      map[string]any
	tags     []any
	state    string // of an instance
	host     string // name of the instance a disk or static IP is attached to
	path     string // of an attached disk
}

// zone is the Availability Zone the operation records of the row name.
func (r lightsailRow) zone() string {
	if r.kind == "StaticIp" {
		return lightsailAllZones
	}
	location, _ := r.doc["location"].(map[string]any)
	return lightsailText(location["availabilityZone"])
}

func (q *request) lightsailARN(kind, id string) string {
	return "arn:aws:lightsail:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

func lightsailScan(s scanner) (lightsailRow, error) {
	var r lightsailRow
	var doc, tags string
	var state, host, path sql.NullString
	if err := s.Scan(&r.seq, &r.region, &r.kind, &r.name, &r.id, &doc, &tags, &state, &host, &path); err != nil {
		return r, err
	}
	r.state, r.host, r.path = state.String, host.String, path.String
	if err := json.Unmarshal([]byte(doc), &r.doc); err != nil || r.doc == nil {
		return r, errors.New("invalid stored Lightsail document")
	}
	if err := json.Unmarshal([]byte(tags), &r.tags); err != nil {
		return r, errors.New("invalid stored Lightsail tags")
	}
	return r, nil
}

const lightsailSelect = "SELECT r.seq,r.region,r.kind,r.name,r.id,r.document,r.tags,r.state,h.name,r.path FROM aws_lightsail_resources r LEFT JOIN aws_lightsail_resources h ON h.seq=r.host WHERE "

// lightsailFind returns the row of a name in the request's Region, of any
// kind, or sql.ErrNoRows.
func (q *request) lightsailFind(db lightsailReader, name string) (lightsailRow, error) {
	return lightsailScan(db.QueryRowContext(q.ctx, lightsailSelect+"r.region=? AND r.name=?", q.region, name))
}

// lightsailNamed is lightsailFind for a name that must hold a row of a kind.
func (q *request) lightsailNamed(db lightsailReader, kind, name string) (lightsailRow, error) {
	row, err := q.lightsailFind(db, name)
	if errors.Is(err, sql.ErrNoRows) || err == nil && row.kind != kind {
		return row, lightsailMissing(kind, name)
	}
	return row, err
}

// lightsailCurrent reads a resolved row again in the transaction that changes
// it. A resource that replaced the authorized one under the same name is a
// different resource: the caller was not authorized for it.
func (q *request) lightsailCurrent(tx *sql.Tx, resolved lightsailRow) (lightsailRow, error) {
	row, err := q.lightsailNamed(tx, resolved.kind, resolved.name)
	if err == nil && row.id != resolved.id {
		return row, lightsailMissing(resolved.kind, resolved.name)
	}
	return row, err
}

// lightsailRows reads the rows a condition selects, in creation order.
func (q *request) lightsailRows(db lightsailReader, condition string, args ...any) ([]lightsailRow, error) {
	rows, err := db.QueryContext(q.ctx, lightsailSelect+condition, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []lightsailRow
	for rows.Next() {
		row, err := lightsailScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// lightsailAttached returns the disks and the static IP attached to a row.
func (q *request) lightsailAttached(db lightsailReader, host lightsailRow) ([]lightsailRow, error) {
	return q.lightsailRows(db, "r.host=? ORDER BY r.seq", host.seq)
}

// lightsailView renders a stored row as the official resource shape.
func (q *request) lightsailView(r lightsailRow) (map[string]any, error) {
	out := r.view(q)
	if r.kind == "Instance" {
		attached, err := q.lightsailAttached(q.e.store.db, r)
		if err != nil {
			return nil, err
		}
		lightsailInstanceView(q, out, r, attached)
	}
	return out, nil
}

// view renders what a row says by itself.
func (r lightsailRow) view(q *request) map[string]any {
	out := make(map[string]any, len(r.doc)+4)
	for key, value := range r.doc {
		out[key] = value
	}
	out["name"] = r.name
	out["arn"] = q.lightsailARN(r.kind, r.id)
	out["resourceType"] = r.kind
	out["tags"] = r.tags
	if r.kind != "Instance" {
		out["isAttached"] = r.host != ""
	}
	if r.host != "" {
		out["attachedTo"] = r.host
	}
	if r.kind == "Disk" {
		out["state"] = "available"
		if r.host != "" {
			out["state"], out["path"] = "in-use", r.path
		}
	}
	return out
}

func (q *request) lightsailLocation(zone string) map[string]any {
	location := map[string]any{"regionName": q.region}
	if zone != "" {
		location["availabilityZone"] = zone
	}
	return location
}

// lightsailOperation reports a change of a row that has already completed.
// details names the other resource of an attachment, as the AWS CLI examples do.
func (q *request) lightsailOperation(r lightsailRow, operation, details string) (map[string]any, error) {
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	now := q.now()
	out := map[string]any{
		"id": id, "resourceName": r.name, "resourceType": r.kind, "createdAt": now, "statusChangedAt": now,
		"location": q.lightsailLocation(r.zone()), "isTerminal": true, "operationType": operation, "status": "Succeeded",
	}
	if details != "" {
		out["operationDetails"] = details
	}
	return out, nil
}

// lightsailChange commits a change and answers with its operation records.
func (q *request) lightsailChange(change func(tx *sql.Tx) ([]any, error)) (map[string]any, error) {
	var operations []any
	err := q.commit(func(tx *sql.Tx) (err error) {
		operations, err = change(tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.lightsailProject(map[string]any{"operations": operations})
}

func (q *request) lightsailProject(out map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(stored(out))
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Lightsail output")
	}
	return value.(map[string]any), nil
}

func lightsailMissing(kind, name string) error {
	return &fault{kind: "notfound", code: "NotFoundException", message: "The " + lightsailKindLabel(kind) + " " + name + " does not exist."}
}

func lightsailKindLabel(kind string) string {
	switch kind {
	case "StaticIp":
		return "static IP"
	case "Disk", "Instance":
		return strings.ToLower(kind)
	}
	return "resource"
}

func lightsailInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidInputException", message: fmt.Sprintf(format, args...)}
}

// lightsailTags validates and orders a tag list. A tag needs a key; keys are
// unique; the documented character set and lengths apply.
func lightsailTags(raw any, existing []any) ([]any, error) {
	items, _ := raw.([]any)
	out := append([]any{}, existing...)
	seen := map[string]bool{}
	for _, item := range items {
		tag, _ := item.(map[string]any)
		key, value := lightsailText(tag["key"]), lightsailText(tag["value"])
		if key == "" {
			return nil, lightsailInvalid("A tag needs a key.")
		}
		if seen[key] {
			return nil, lightsailInvalid("Tag keys must be unique per resource; %q is repeated.", key)
		}
		seen[key] = true
		if utf8.RuneCountInString(key) > 128 || utf8.RuneCountInString(value) > 256 {
			return nil, lightsailInvalid("Tag keys accept at most 128 characters and tag values at most 256.")
		}
		for _, r := range key + value {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !lightsailTagChars.MatchString(string(r)) {
				return nil, lightsailInvalid("Tags accept letters, numbers, spaces and + - = . _ : / @ only.")
			}
		}
		stored := map[string]any{"key": key}
		if _, sent := tag["value"]; sent {
			stored["value"] = value
		}
		replaced := false
		for i, current := range out {
			if lightsailText(current.(map[string]any)["key"]) == key {
				out[i], replaced = stored, true
			}
		}
		if !replaced {
			out = append(out, stored)
		}
	}
	if len(out) > lightsailTagLimit {
		return nil, lightsailInvalid("A resource has at most %d tags.", lightsailTagLimit)
	}
	return out, nil
}

// lightsailTarget authorizes the action against the resource a name
// identifies. A name that identifies nothing is authorized against the
// wildcard of the kind, so a caller who is denied learns nothing about
// existence.
func (q *request) lightsailTarget(name string, kinds ...string) (lightsailRow, error) {
	row, err := q.lightsailFind(q.e.store.db, name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return row, err
	}
	if err == nil && containsKind(kinds, row.kind) {
		return row, q.authorize(q.lightsailARN(row.kind, row.id))
	}
	if err := q.authorize(q.lightsailARN(kinds[0], "*")); err != nil {
		return row, err
	}
	if len(kinds) > 1 {
		return row, lightsailMissing("", name)
	}
	return row, lightsailMissing(kinds[0], name)
}

func containsKind(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

func (q *request) lightsailNameFree(tx *sql.Tx, name string) error {
	if utf8.RuneCountInString(name) > lightsailNameLimit {
		return lightsailInvalid("Names are at most %d characters in this simulator.", lightsailNameLimit)
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_lightsail_resources WHERE region=? AND name=?", q.region, name).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return lightsailInvalid("The name %s is already in use by another Lightsail resource in this Region.", name)
	}
	return nil
}

func (q *request) lightsailCount(tx *sql.Tx, kind string) (int, error) {
	var n int
	err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_lightsail_resources WHERE region=? AND kind=?", q.region, kind).Scan(&n)
	return n, err
}

func lightsailCreateDisk(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	row := lightsailRow{kind: "Disk", name: lightsailText(q.input["diskName"])}
	location, err := q.lightsailPlacement()
	if err != nil {
		return nil, err
	}
	size, _ := q.input["sizeInGb"].(int64)
	if size < lightsailMinDiskGB || size > lightsailMaxDiskGB {
		return nil, lightsailInvalid("sizeInGb must be between %d and %d.", lightsailMinDiskGB, lightsailMaxDiskGB)
	}
	if row.tags, err = lightsailTags(q.input["tags"], nil); err != nil {
		return nil, err
	}
	row.doc = map[string]any{"createdAt": q.now(), "location": location, "sizeInGb": size, "isSystemDisk": false, "addOns": []any{}}
	return q.lightsailChange(func(tx *sql.Tx) ([]any, error) {
		n, err := q.lightsailCount(tx, "Disk")
		if err != nil {
			return nil, err
		}
		if n >= lightsailDiskLimit {
			return nil, lightsailInvalid("The Region already holds %d disks, the local limit of this simulator.", lightsailDiskLimit)
		}
		operation, err := q.lightsailInsert(tx, row, "CreateDisk")
		return []any{operation}, err
	})
}

// lightsailPlacement checks the members CreateDisk and CreateInstances share
// and returns the location they name.
func (q *request) lightsailPlacement() (map[string]any, error) {
	zone := lightsailText(q.input["availabilityZone"])
	if len(zone) != len(q.region)+1 || !strings.HasPrefix(zone, q.region) || zone[len(zone)-1] < 'a' || zone[len(zone)-1] > 'z' {
		return nil, lightsailInvalid("availabilityZone must be an Availability Zone of %s such as %sa; Local Zones are not supported.", q.region, q.region)
	}
	if addOns, _ := q.input["addOns"].([]any); len(addOns) != 0 {
		return nil, lightsailInvalid("Add-ons (automatic snapshots, stop on idle) are not supported by this simulator.")
	}
	return q.lightsailLocation(zone), nil
}

// lightsailInsert stores a new row under a free name and reports its creation.
func (q *request) lightsailInsert(tx *sql.Tx, r lightsailRow, operation string) (map[string]any, error) {
	if err := q.lightsailNameFree(tx, r.name); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(stored(r.doc))
	if err != nil {
		return nil, err
	}
	tags, err := json.Marshal(r.tags)
	if err != nil {
		return nil, err
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_lightsail_resources(region,kind,name,id,document,tags,state) VALUES(?,?,?,?,?,?,nullif(?,''))",
		q.region, r.kind, r.name, id, string(raw), string(tags), r.state)); err != nil {
		return nil, err
	}
	return q.lightsailOperation(r, operation, "")
}

func lightsailAllocateStaticIp(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return q.lightsailChange(func(tx *sql.Tx) ([]any, error) {
		n, err := q.lightsailCount(tx, "StaticIp")
		if err != nil {
			return nil, err
		}
		if n >= lightsailStaticLimit {
			return nil, lightsailInvalid("The Region already holds %d static IPs, the default quota.", lightsailStaticLimit)
		}
		// The lowest unused host of the documentation block, across Regions.
		rows, err := tx.QueryContext(q.ctx, "SELECT json_extract(document,'$.ipAddress') FROM aws_lightsail_resources WHERE kind='StaticIp'")
		if err != nil {
			return nil, err
		}
		used := map[string]bool{}
		for rows.Next() {
			var address sql.NullString
			if err := rows.Scan(&address); err != nil {
				rows.Close()
				return nil, err
			}
			used[address.String] = true
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		// At most lightsailStaticLimit addresses per configured Region are in
		// use, far fewer than the 254 hosts of the block, so a free one exists.
		host := 1
		for used[lightsailAddressPrefix+strconv.Itoa(host)] {
			host++
		}
		row := lightsailRow{kind: "StaticIp", name: lightsailText(q.input["staticIpName"]), tags: []any{}}
		row.doc = map[string]any{"createdAt": q.now(), "location": q.lightsailLocation(lightsailAllZones), "ipAddress": lightsailAddressPrefix + strconv.Itoa(host)}
		operation, err := q.lightsailInsert(tx, row, "AllocateStaticIp")
		return []any{operation}, err
	})
}

func lightsailGet(kind, nameMember, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		row, err := q.lightsailNamed(q.e.store.db, kind, lightsailText(q.input[nameMember]))
		if err != nil {
			return nil, err
		}
		view, err := q.lightsailView(row)
		if err != nil {
			return nil, err
		}
		return q.lightsailProject(map[string]any{member: view})
	}
}

// lightsailDelete removes a disk that is not attached, a static IP or an
// instance. What is attached to an instance is detached first and stays, as
// the Lightsail user guide documents.
func lightsailDelete(kind, nameMember, operationType string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		authorized, err := q.lightsailTarget(lightsailText(q.input[nameMember]), kind)
		if err != nil {
			return nil, err
		}
		return q.lightsailChange(func(tx *sql.Tx) ([]any, error) {
			current, err := q.lightsailCurrent(tx, authorized)
			if err != nil {
				return nil, err
			}
			if kind == "Disk" && current.host != "" {
				return nil, lightsailFailed("The disk %s is attached to the instance %s; detach it first.", current.name, current.host)
			}
			attached, err := q.lightsailAttached(tx, current)
			if err != nil {
				return nil, err
			}
			operations := []any{}
			for _, row := range attached {
				detached, err := q.lightsailSetHost(tx, row, current, false)
				if err != nil {
					return nil, err
				}
				operations = append(operations, detached...)
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_lightsail_resources WHERE seq=? AND region=?", current.seq, q.region)); err != nil {
				return nil, err
			}
			operation, err := q.lightsailOperation(current, operationType, "")
			return append(operations, operation), err
		})
	}
}

// lightsailToken binds a page token to the listing it continues.
func (q *request) lightsailToken(kind string, last int64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("lightsail|%s|%s|%s|%s|%d", q.op.Name, kind, q.region, q.principal, last)))
	return strconv.FormatInt(last, 10) + "." + hex.EncodeToString(sum[:8])
}

func lightsailList(kind, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		after := int64(0)
		if token, sent := q.input["pageToken"].(string); sent {
			prefix, _, _ := strings.Cut(token, ".")
			n, err := strconv.ParseInt(prefix, 10, 64)
			if err != nil || n <= 0 || token != q.lightsailToken(kind, n) {
				return nil, lightsailInvalid("The page token does not belong to this request.")
			}
			after = n
		}
		rows, err := q.lightsailRows(q.e.store.db, "r.region=? AND r.kind=? AND r.seq>? ORDER BY r.seq LIMIT ?", q.region, kind, after, lightsailPageSize+1)
		if err != nil {
			return nil, err
		}
		out := map[string]any{}
		if len(rows) > lightsailPageSize {
			rows = rows[:lightsailPageSize]
			out["nextPageToken"] = q.lightsailToken(kind, rows[len(rows)-1].seq)
		}
		items := make([]any, len(rows))
		for i, row := range rows {
			if items[i], err = q.lightsailView(row); err != nil {
				return nil, err
			}
		}
		out[member] = items
		return q.lightsailProject(out)
	}
}

// lightsailTagOp adds or removes tags on a disk or an instance.
func lightsailTagOp(q *request) (map[string]any, error) {
	name := lightsailText(q.input["resourceName"])
	row, err := q.lightsailTarget(name, "Disk", "Instance")
	if err != nil {
		return nil, err
	}
	if arn, sent := q.input["resourceArn"].(string); sent && arn != q.lightsailARN(row.kind, row.id) {
		return nil, lightsailInvalid("resourceArn does not identify the resource named by resourceName.")
	}
	var keys []string
	var additions []any
	if q.op.Name == "UntagResource" {
		for _, key := range q.input["tagKeys"].([]any) {
			keys = append(keys, lightsailText(key))
		}
	} else {
		additions, _ = q.input["tags"].([]any)
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := q.lightsailCurrent(tx, row)
		if err != nil {
			return err
		}
		next := current.tags
		if q.op.Name == "UntagResource" {
			next = []any{}
			for _, tag := range current.tags {
				drop := false
				for _, key := range keys {
					drop = drop || lightsailText(tag.(map[string]any)["key"]) == key
				}
				if !drop {
					next = append(next, tag)
				}
			}
		} else if next, err = lightsailTags(additions, current.tags); err != nil {
			return err
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_lightsail_resources SET tags=? WHERE seq=?", string(raw), current.seq))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
