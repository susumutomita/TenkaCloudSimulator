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

// Lightsail keeps block storage disks and static IPs as service-owned rows.
// A disk is a record of a size and a location, a static IP a reserved
// documentation address: no virtual machine, volume or network exists.
const lightsailSchema = `
CREATE TABLE IF NOT EXISTS aws_lightsail_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('Disk','StaticIp')),
 name TEXT NOT NULL,
 id TEXT NOT NULL UNIQUE,
 document TEXT NOT NULL,
 tags TEXT NOT NULL,
 UNIQUE(region,name));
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

func (e *Engine) lightsailInit() error {
	_, err := e.store.db.Exec(lightsailSchema)
	return err
}

type lightsailReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type lightsailRow struct {
	seq      int64
	region   string
	kind     string
	name, id string
	doc      map[string]any
	tags     []any
}

func (q *request) lightsailARN(kind, id string) string {
	return "arn:aws:lightsail:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

func lightsailScan(s scanner) (lightsailRow, error) {
	var r lightsailRow
	var doc, tags string
	if err := s.Scan(&r.seq, &r.region, &r.kind, &r.name, &r.id, &doc, &tags); err != nil {
		return r, err
	}
	if err := json.Unmarshal([]byte(doc), &r.doc); err != nil || r.doc == nil {
		return r, errors.New("invalid stored Lightsail document")
	}
	if err := json.Unmarshal([]byte(tags), &r.tags); err != nil {
		return r, errors.New("invalid stored Lightsail tags")
	}
	return r, nil
}

const lightsailColumns = "seq,region,kind,name,id,document,tags"

// lightsailFind returns the row of a name in the request's Region, of any
// kind, or sql.ErrNoRows.
func (q *request) lightsailFind(db lightsailReader, name string) (lightsailRow, error) {
	return lightsailScan(db.QueryRowContext(q.ctx, "SELECT "+lightsailColumns+" FROM aws_lightsail_resources WHERE region=? AND name=?", q.region, name))
}

// view renders the stored row as the official resource shape.
func (r lightsailRow) view(q *request) map[string]any {
	out := make(map[string]any, len(r.doc)+4)
	for key, value := range r.doc {
		out[key] = value
	}
	out["name"] = r.name
	out["arn"] = q.lightsailARN(r.kind, r.id)
	out["resourceType"] = r.kind
	out["tags"] = r.tags
	return out
}

func (q *request) lightsailLocation(zone string) map[string]any {
	location := map[string]any{"regionName": q.region}
	if zone != "" {
		location["availabilityZone"] = zone
	}
	return location
}

// lightsailOperation reports a change that has already completed.
func (q *request) lightsailOperation(kind, name, operation, zone string) (map[string]any, error) {
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	now := q.now()
	return map[string]any{
		"id": id, "resourceName": name, "resourceType": kind, "createdAt": now, "statusChangedAt": now,
		"location": q.lightsailLocation(zone), "isTerminal": true, "operationType": operation, "status": "Succeeded",
	}, nil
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
	if kind == "StaticIp" {
		return "static IP"
	}
	return "disk"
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
	name := lightsailText(q.input["diskName"])
	zone := lightsailText(q.input["availabilityZone"])
	if len(zone) != len(q.region)+1 || !strings.HasPrefix(zone, q.region) || zone[len(zone)-1] < 'a' || zone[len(zone)-1] > 'z' {
		return nil, lightsailInvalid("availabilityZone must be an Availability Zone of %s such as %sa; Local Zones are not supported.", q.region, q.region)
	}
	size, _ := q.input["sizeInGb"].(int64)
	if size < lightsailMinDiskGB || size > lightsailMaxDiskGB {
		return nil, lightsailInvalid("sizeInGb must be between %d and %d.", lightsailMinDiskGB, lightsailMaxDiskGB)
	}
	if addOns, _ := q.input["addOns"].([]any); len(addOns) != 0 {
		return nil, lightsailInvalid("Disk add-ons (automatic snapshots) are not supported by this simulator.")
	}
	tags, err := lightsailTags(q.input["tags"], nil)
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	operation, err := q.lightsailOperation("Disk", name, "CreateDisk", zone)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{
		"createdAt": q.now(), "location": q.lightsailLocation(zone), "sizeInGb": size,
		"isSystemDisk": false, "isAttached": false, "state": "available", "addOns": []any{},
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.lightsailNameFree(tx, name); err != nil {
			return err
		}
		n, err := q.lightsailCount(tx, "Disk")
		if err != nil {
			return err
		}
		if n >= lightsailDiskLimit {
			return lightsailInvalid("The Region already holds %d disks, the local limit of this simulator.", lightsailDiskLimit)
		}
		return q.lightsailInsert(tx, "Disk", name, id, doc, tags)
	})
	if err != nil {
		return nil, err
	}
	return q.lightsailProject(map[string]any{"operations": []any{operation}})
}

func (q *request) lightsailInsert(tx *sql.Tx, kind, name, id string, doc map[string]any, tags []any) error {
	raw, err := json.Marshal(stored(doc))
	if err != nil {
		return err
	}
	tagRaw, err := json.Marshal(tags)
	if err != nil {
		return err
	}
	return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_lightsail_resources(region,kind,name,id,document,tags) VALUES(?,?,?,?,?,?)",
		q.region, kind, name, id, string(raw), string(tagRaw)))
}

func lightsailAllocateStaticIp(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	name := lightsailText(q.input["staticIpName"])
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	operation, err := q.lightsailOperation("StaticIp", name, "AllocateStaticIp", lightsailAllZones)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.lightsailNameFree(tx, name); err != nil {
			return err
		}
		n, err := q.lightsailCount(tx, "StaticIp")
		if err != nil {
			return err
		}
		if n >= lightsailStaticLimit {
			return lightsailInvalid("The Region already holds %d static IPs, the default quota.", lightsailStaticLimit)
		}
		// The lowest unused host of the documentation block, across Regions.
		rows, err := tx.QueryContext(q.ctx, "SELECT json_extract(document,'$.ipAddress') FROM aws_lightsail_resources WHERE kind='StaticIp'")
		if err != nil {
			return err
		}
		used := map[string]bool{}
		for rows.Next() {
			var address sql.NullString
			if err := rows.Scan(&address); err != nil {
				rows.Close()
				return err
			}
			used[address.String] = true
		}
		if err := rows.Close(); err != nil {
			return err
		}
		// At most lightsailStaticLimit addresses per configured Region are in
		// use, far fewer than the 254 hosts of the block, so a free one exists.
		host := 1
		for used[lightsailAddressPrefix+strconv.Itoa(host)] {
			host++
		}
		address := lightsailAddressPrefix + strconv.Itoa(host)
		doc := map[string]any{"createdAt": q.now(), "location": q.lightsailLocation(lightsailAllZones), "ipAddress": address, "isAttached": false}
		return q.lightsailInsert(tx, "StaticIp", name, id, doc, []any{})
	})
	if err != nil {
		return nil, err
	}
	return q.lightsailProject(map[string]any{"operations": []any{operation}})
}

func lightsailGet(kind, nameMember, member string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		name := lightsailText(q.input[nameMember])
		row, err := q.lightsailFind(q.e.store.db, name)
		if errors.Is(err, sql.ErrNoRows) || err == nil && row.kind != kind {
			return nil, lightsailMissing(kind, name)
		}
		if err != nil {
			return nil, err
		}
		return q.lightsailProject(map[string]any{member: row.view(q)})
	}
}

func lightsailDelete(kind, nameMember, operationType string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		name := lightsailText(q.input[nameMember])
		authorized, err := q.lightsailTarget(name, kind)
		if err != nil {
			return nil, err
		}
		zone := lightsailAllZones
		if kind == "Disk" {
			zone, _ = authorized.doc["location"].(map[string]any)["availabilityZone"].(string)
		}
		operation, err := q.lightsailOperation(kind, name, operationType, zone)
		if err != nil {
			return nil, err
		}
		err = q.commit(func(tx *sql.Tx) error {
			current, err := q.lightsailFind(tx, name)
			// A resource that replaced the authorized one under the same name is
			// a different resource: the caller was not authorized for it.
			if errors.Is(err, sql.ErrNoRows) || err == nil && (current.kind != kind || current.id != authorized.id) {
				return lightsailMissing(kind, name)
			}
			if err != nil {
				return err
			}
			return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_lightsail_resources WHERE seq=? AND region=?", current.seq, q.region))
		})
		if err != nil {
			return nil, err
		}
		return q.lightsailProject(map[string]any{"operations": []any{operation}})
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
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+lightsailColumns+" FROM aws_lightsail_resources WHERE region=? AND kind=? AND seq>? ORDER BY seq LIMIT ?",
			q.region, kind, after, lightsailPageSize+1)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		items := []any{}
		var last int64
		more := false
		for rows.Next() {
			row, err := lightsailScan(rows)
			if err != nil {
				return nil, err
			}
			if len(items) == lightsailPageSize {
				more = true
				break
			}
			items = append(items, row.view(q))
			last = row.seq
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		out := map[string]any{member: items}
		if more {
			out["nextPageToken"] = q.lightsailToken(kind, last)
		}
		return q.lightsailProject(out)
	}
}

// lightsailTagOp adds or removes tags on a disk or a static IP.
func lightsailTagOp(q *request) (map[string]any, error) {
	name := lightsailText(q.input["resourceName"])
	row, err := q.lightsailTarget(name, "Disk")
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
		current, err := q.lightsailFind(tx, name)
		if errors.Is(err, sql.ErrNoRows) || err == nil && current.id != row.id {
			return lightsailMissing(row.kind, name)
		}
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
