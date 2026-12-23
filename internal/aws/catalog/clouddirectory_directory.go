package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Cloud Directory directories: a directory is created from a published
// schema, which is copied into it as its applied schema, together with its
// root object. A directory is ENABLED, DISABLED or DELETED as the API
// reference describes; a deleted directory keeps its row (without objects,
// applied schema or tags) for GetDirectory and ListDirectories.

type cdDirectory struct {
	region, id, arn, name, state, applied, root string
	tags                                        map[string]string
	seq, created                                int64
}

const cdDirectoryColumns = "region, id, arn, name, state, applied_arn, root_id, tags, seq, created_ms"

func cdScanDirectory(s scanner) (cdDirectory, error) {
	var d cdDirectory
	var tags string
	if err := s.Scan(&d.region, &d.id, &d.arn, &d.name, &d.state, &d.applied, &d.root, &tags, &d.seq, &d.created); err != nil {
		return cdDirectory{}, err
	}
	if err := json.Unmarshal([]byte(tags), &d.tags); err != nil || d.tags == nil {
		return cdDirectory{}, fmt.Errorf("stored Cloud Directory tags of %s are damaged", d.arn)
	}
	return d, nil
}

// cdDirectoryByARN reads a directory of this Region by its ARN.
func (q *request) cdDirectoryByARN(db querier, arn string) (cdDirectory, error) {
	d, err := cdScanDirectory(db.QueryRow("SELECT "+cdDirectoryColumns+" FROM aws_cd_directories WHERE region=? AND arn=?", q.region, arn))
	if errors.Is(err, sql.ErrNoRows) {
		return cdDirectory{}, cdNotFound("Directory %s does not exist.", arn)
	}
	return d, err
}

func cdDirectoryOutput(d cdDirectory) map[string]any {
	return map[string]any{"Name": d.name, "DirectoryArn": d.arn, "State": d.state, "CreationDateTime": cdTime(d.created)}
}

// cdDirectoryARNInput authorizes the request on the DirectoryArn member and
// parses it.
func (q *request) cdDirectoryARNInput(member string) (string, error) {
	arn := cdText(q.input[member])
	if err := q.authorize(arn); err != nil {
		return "", err
	}
	_, err := q.cdParse(arn, "directory")
	return arn, err
}

func (q *request) cdCreateDirectory() (map[string]any, error) {
	schemaARN := cdText(q.input["SchemaArn"])
	if err := q.authorize(schemaARN); err != nil {
		return nil, err
	}
	ref, err := q.cdParse(schemaARN, "development", "published", "applied")
	if err != nil {
		return nil, err
	}
	if ref.kind != "published" {
		return nil, invalid("A directory is created from a published schema; %s is a %s schema.", schemaARN, ref.kind)
	}
	id, err := newID("alnum:26", "")
	if err != nil {
		return nil, err
	}
	root, err := cdNewObjectID()
	if err != nil {
		return nil, err
	}
	name := cdText(q.input["Name"])
	d := cdDirectory{region: q.region, id: id, arn: q.cdARN("directory/" + id), name: name, state: "ENABLED", root: root, tags: map[string]string{}, created: q.now().UnixMilli()}
	err = q.commit(func(tx *sql.Tx) error {
		var schemaName, version, facets string
		err := tx.QueryRow("SELECT name, version, facets FROM aws_cd_schemas WHERE arn=? AND region=? AND kind='published'", schemaARN, q.region).Scan(&schemaName, &version, &facets)
		if errors.Is(err, sql.ErrNoRows) {
			return cdNotFound("Published schema %s does not exist.", schemaARN)
		}
		if err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_cd_directories WHERE region=? AND name=? AND state<>'DELETED')", q.region, name).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return cdFault("conflict", "DirectoryAlreadyExistsException", "A directory named %s already exists.", name)
		}
		var live int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cd_directories WHERE region=? AND state<>'DELETED'", q.region).Scan(&live); err != nil {
			return err
		}
		if live >= cdDirectories {
			return cdFault("limit", "LimitExceededException", "A Region can have at most %d directories.", cdDirectories)
		}
		d.applied = q.cdARN("directory/" + id + "/schema/" + schemaName + "/" + version)
		if d.seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_cd_directories("+cdDirectoryColumns+") VALUES(?,?,?,?,?,?,?,?,?,?)",
			d.region, d.id, d.arn, d.name, d.state, d.applied, d.root, "{}", d.seq, d.created)); err != nil {
			return err
		}
		schemaSeq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_cd_schemas(arn, region, kind, name, version, directory_id, facets, seq, created_ms) VALUES(?,?,?,?,?,?,?,?,?)",
			d.applied, q.region, "applied", schemaName, version, id, facets, schemaSeq, d.created); err != nil {
			return err
		}
		objectSeq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO aws_cd_objects(region, directory_id, id, object_type, facets, seq, created_ms) VALUES(?,?,?,?,?,?,?)",
			q.region, id, root, "NODE", "[]", objectSeq, d.created)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"DirectoryArn": d.arn, "Name": d.name, "ObjectIdentifier": d.root, "AppliedSchemaArn": d.applied})
}

func (q *request) cdGetDirectory() (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	d, err := q.cdDirectoryByARN(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"Directory": cdDirectoryOutput(d)})
}

func (q *request) cdListDirectories() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	state := cdText(q.input["state"])
	limit, after, err := q.cdPage(state)
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+cdDirectoryColumns+" FROM aws_cd_directories WHERE region=? AND (?='' OR state=?) AND seq>? ORDER BY seq LIMIT ?",
		q.region, state, state, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []any{}
	out := map[string]any{}
	var last int64
	for rows.Next() {
		d, err := cdScanDirectory(rows)
		if err != nil {
			return nil, err
		}
		if len(list) == limit {
			out["NextToken"] = q.cdToken(state, last)
			break
		}
		list, last = append(list, cdDirectoryOutput(d)), d.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["Directories"] = list
	return q.cdProject(out)
}

// cdSetState moves a directory between the documented states.
func (q *request) cdSetState(target string) (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		d, err := q.cdDirectoryByARN(tx, arn)
		if err != nil {
			return err
		}
		switch {
		case d.state == "DELETED":
			return cdFault("validation", "DirectoryDeletedException", "Directory %s has been deleted.", arn)
		case target == "DELETED" && d.state != "DISABLED":
			return cdFault("validation", "DirectoryNotDisabledException", "Only a disabled directory can be deleted; %s is %s.", arn, d.state)
		case target == d.state:
			return nil
		case target != "DELETED":
			return exactlyOne(tx.Exec("UPDATE aws_cd_directories SET state=? WHERE region=? AND id=? AND state=?", target, q.region, d.id, d.state))
		}
		// Deleting removes the objects, attributes and links (by cascade) and
		// the applied schema; the row stays as DELETED without tags.
		if _, err := tx.Exec("DELETE FROM aws_cd_objects WHERE region=? AND directory_id=?", q.region, d.id); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_cd_schemas WHERE region=? AND kind='applied' AND directory_id=?", q.region, d.id); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_cd_directories SET state='DELETED', tags='{}', deleted_ms=? WHERE region=? AND id=? AND state='DISABLED'", q.now().UnixMilli(), q.region, d.id)); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM aws_cd_directories WHERE region=? AND state='DELETED' AND seq NOT IN
 (SELECT seq FROM aws_cd_directories WHERE region=? AND state='DELETED' ORDER BY deleted_ms DESC, seq DESC LIMIT ?)`, q.region, q.region, cdDeletedDirectoriesKept)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"DirectoryArn": arn})
}

func (q *request) cdEnableDirectory() (map[string]any, error)  { return q.cdSetState("ENABLED") }
func (q *request) cdDisableDirectory() (map[string]any, error) { return q.cdSetState("DISABLED") }
func (q *request) cdDeleteDirectory() (map[string]any, error)  { return q.cdSetState("DELETED") }

func (q *request) cdListAppliedSchemaArns() (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	filter, filtered := q.input["SchemaArn"].(string)
	if filtered {
		if _, err := q.cdParse(filter, "development", "published", "applied"); err != nil {
			return nil, err
		}
	}
	// One applied schema fits any page, so no NextToken is ever issued and
	// a NextToken sent here is refused.
	if _, _, err := q.cdPage(arn + "\x00" + filter); err != nil {
		return nil, err
	}
	d, err := q.cdDirectoryByARN(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	arns := []any{}
	// A directory has one applied schema; a SchemaArn filter keeps it when
	// it names that applied schema or the published schema it came from.
	if d.state != "DELETED" {
		published := q.cdARN("schema/published/" + strings.Join(strings.Split(d.applied, "/")[3:], "/"))
		if !filtered || filter == d.applied || filter == published {
			arns = append(arns, d.applied)
		}
	}
	return q.cdProject(map[string]any{"SchemaArns": arns})
}

// ----- tags (directories only, as the API reference states) -----

// cdTaggedDirectory authorizes the ResourceArn and reads the live directory.
func (q *request) cdTaggedDirectory() (string, error) {
	arn := cdText(q.input["ResourceArn"])
	if err := q.authorize(arn); err != nil {
		return "", err
	}
	ref, err := q.cdParse(arn, "directory", "development", "published", "applied")
	if err != nil {
		return "", err
	}
	if ref.kind != "directory" {
		return "", cdFault("validation", "InvalidTaggingRequestException", "Tagging is only supported for directories; %s is not a directory.", arn)
	}
	return arn, nil
}

func (q *request) cdTagResource() (map[string]any, error) {
	arn, err := q.cdTaggedDirectory()
	if err != nil {
		return nil, err
	}
	add := map[string]string{}
	var remove []string
	if q.op.Name == "TagResource" {
		list, _ := q.input["Tags"].([]any)
		for _, item := range list {
			tag, _ := item.(map[string]any)
			key, ok := tag["Key"].(string)
			if !ok || key == "" {
				return nil, cdFault("validation", "InvalidTaggingRequestException", "Every tag needs a non-empty Key.")
			}
			value := cdText(tag["Value"])
			if strings.ContainsRune(key, 0) || strings.ContainsRune(value, 0) {
				return nil, cdFault("validation", "InvalidTaggingRequestException", "Tag keys and values cannot contain the NUL character.")
			}
			add[key] = value
		}
	} else {
		keys, _ := q.input["TagKeys"].([]any)
		for _, key := range keys {
			remove = append(remove, cdText(key))
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		d, err := q.cdDirectoryByARN(tx, arn)
		if err != nil {
			return err
		}
		if d.state == "DELETED" {
			return cdNotFound("Directory %s has been deleted.", arn)
		}
		for k, v := range add {
			d.tags[k] = v
		}
		for _, k := range remove {
			delete(d.tags, k)
		}
		if len(d.tags) > cdTagsPerDirectory {
			return cdFault("limit", "LimitExceededException", "A directory can have at most %d tags.", cdTagsPerDirectory)
		}
		return exactlyOne(tx.Exec("UPDATE aws_cd_directories SET tags=? WHERE region=? AND id=? AND state<>'DELETED'", cdEncode(d.tags), q.region, d.id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) cdListTags() (map[string]any, error) {
	arn, err := q.cdTaggedDirectory()
	if err != nil {
		return nil, err
	}
	if _, ok := q.input["NextToken"]; ok {
		return nil, cdFault("validation", "InvalidTaggingRequestException", "ListTagsForResource returns every tag in one page; no NextToken is issued.")
	}
	d, err := q.cdDirectoryByARN(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	if d.state == "DELETED" {
		return nil, cdNotFound("Directory %s has been deleted.", arn)
	}
	keys := make([]string, 0, len(d.tags))
	for k := range d.tags {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	tags := make([]any, 0, len(keys))
	for _, k := range keys {
		tags = append(tags, map[string]any{"Key": k, "Value": d.tags[k]})
	}
	return q.cdProject(map[string]any{"Tags": tags})
}
