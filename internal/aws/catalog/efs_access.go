package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// efsAP is the stored document of an access point. Its row's parent is the
// ID of the file system it belongs to.
type efsAP struct {
	AccessPointId  string         `json:"AccessPointId"`
	AccessPointArn string         `json:"AccessPointArn"`
	FileSystemId   string         `json:"FileSystemId"`
	OwnerId        string         `json:"OwnerId"`
	ClientToken    string         `json:"ClientToken"`
	PosixUser      map[string]any `json:"PosixUser,omitempty"`
	RootDirectory  map[string]any `json:"RootDirectory,omitempty"`
	CreationTime   string         `json:"CreationTime"`
}

func efsDecodeAP(r row) (efsAP, error) {
	var ap efsAP
	if err := decodeDoc(r.Document, &ap); err != nil || ap.AccessPointId != r.ID || ap.FileSystemId != r.Parent || ap.AccessPointArn != r.ARN {
		return ap, errors.New("stored Amazon EFS access point is invalid")
	}
	return ap, nil
}

// efsCheckPath restores the official RootDirectory Path pattern
// ^(\/|(\/(?!\.)+[^$#<>;`|&?{}^*/\n]+){1,4})$: "/" or one to four segments,
// none starting with a period, without the excluded characters. The model's
// length (1 to 100) is checked by the decoder.
func efsCheckPath(path string) error {
	if path == "/" {
		return nil
	}
	if err := efsText("RootDirectory.Path", path); err != nil {
		return err
	}
	segments := strings.Split(path, "/")
	if segments[0] != "" || len(segments) < 2 || len(segments) > 5 {
		return efsBad("RootDirectory.Path must be / or an absolute path of one to four directories.")
	}
	for _, segment := range segments[1:] {
		if !efsPathSegment.MatchString(segment) || strings.HasPrefix(segment, ".") {
			return efsBad("RootDirectory.Path directory %q is empty, starts with a period or contains a character that is not allowed.", segment)
		}
	}
	return nil
}

func (q *request) efsDescribeAP(r row, ap efsAP) map[string]any {
	out := map[string]any{
		"ClientToken": ap.ClientToken, "Tags": efsTagList(r.Tags), "AccessPointId": r.ID, "AccessPointArn": r.ARN,
		"FileSystemId": ap.FileSystemId, "OwnerId": ap.OwnerId, "LifeCycleState": "available",
	}
	if name, ok := r.Tags["Name"]; ok {
		out["Name"] = name
	}
	if ap.PosixUser != nil {
		out["PosixUser"] = ap.PosixUser
	}
	if ap.RootDirectory != nil {
		out["RootDirectory"] = ap.RootDirectory
	}
	return out
}

func efsCreateAccessPoint(q *request) (map[string]any, error) {
	token, _ := q.input["ClientToken"].(string)
	if err := efsText("ClientToken", token); err != nil {
		return nil, err
	}
	ap := efsAP{OwnerId: q.e.cfg.Account, ClientToken: token}
	ap.PosixUser, _ = q.input["PosixUser"].(map[string]any)
	if root, ok := q.input["RootDirectory"].(map[string]any); ok {
		if path, ok := root["Path"].(string); ok {
			if err := efsCheckPath(path); err != nil {
				return nil, err
			}
		}
		ap.RootDirectory = root
	}
	tags, err := efsTagsFrom(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	authorized, _, err := q.efsTarget("FileSystemId")
	if err != nil {
		return nil, err
	}
	id, err := newID("hex:17:fsap-", "")
	if err != nil {
		return nil, err
	}
	arn := q.efsARN("access-point", id)
	if res := q.b.spec.resource("accessPoint"); len(tags) > 0 && res.TagOnCreate != "" {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+res.TagOnCreate, arn); err != nil {
			return nil, err
		}
	}
	ap.AccessPointId, ap.AccessPointArn, ap.FileSystemId = id, arn, authorized.ID
	ap.CreationTime = q.now().Format(time.RFC3339Nano)
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.efsSame(tx, authorized, "FileSystemNotFound", "File system"); err != nil {
			return err
		}
		var existing string
		err := tx.QueryRow("SELECT id FROM aws_catalog_resources WHERE service='efs' AND region=? AND kind='accessPoint' AND json_extract(document,'$.ClientToken')=? LIMIT 1", q.region, token).Scan(&existing)
		if err == nil {
			return &fault{kind: "conflict", code: "AccessPointAlreadyExists", message: "An access point with this client token already exists.", fields: map[string]any{"AccessPointId": existing}}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := countKind(tx, efsModel, q.region, "accessPoint", authorized.ID)
		if err != nil {
			return err
		}
		if n >= efsMaxAccessPoints {
			return &fault{kind: "limit", code: "AccessPointLimitExceeded", message: fmt.Sprintf("A file system can have at most %d access points.", efsMaxAccessPoints)}
		}
		doc, _ := encodeDoc(ap)
		r := row{Service: efsModel, Region: q.region, Kind: "accessPoint", Parent: authorized.ID, ID: id, Name: id, ARN: arn, Document: doc, Tags: tags}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		out = q.efsDescribeAP(r, ap)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.efsProject(q.official.Output, out)
}

// efsAccessPointTarget resolves an access point by ID or ARN and authorizes
// the operation on its ARN before disclosing whether it exists.
func (q *request) efsAccessPointTarget(member string) (row, efsAP, error) {
	given, _ := q.input[member].(string)
	id, local := q.efsLocalID("access-point", given)
	target := given
	if !strings.HasPrefix(given, "arn:") {
		target = q.efsARN("access-point", id)
	}
	r, found, err := q.efsRow(q.e.store.db, "accessPoint", id)
	if err != nil {
		return row{}, efsAP{}, err
	}
	if err := q.authorize(target); err != nil {
		return row{}, efsAP{}, err
	}
	if !local {
		return row{}, efsAP{}, efsNotFound("AccessPointNotFound", "Access point", given)
	}
	if !found {
		return row{}, efsAP{}, efsNotFound("AccessPointNotFound", "Access point", id)
	}
	ap, err := efsDecodeAP(r)
	return r, ap, err
}

func efsDescribeAccessPoints(q *request) (map[string]any, error) {
	_, byPoint := q.input["AccessPointId"]
	fsGiven, byFS := q.input["FileSystemId"].(string)
	if byPoint && byFS {
		return nil, efsBad("Specify either AccessPointId or FileSystemId, not both.")
	}
	if _, continued := q.input["NextToken"]; byPoint && continued {
		return nil, efsBad("A single access point does not have a next page.")
	}
	limit, after, err := q.efsPage("MaxResults", "NextToken", efsAccessPointPage, efsAccessPointPage, fsGiven)
	if err != nil {
		return nil, err
	}
	var rows []row
	switch {
	case byPoint:
		r, _, err := q.efsAccessPointTarget("AccessPointId")
		if err != nil {
			return nil, err
		}
		rows = []row{r}
	case byFS:
		fsRow, _, err := q.efsTarget("FileSystemId")
		if err != nil {
			return nil, err
		}
		if rows, err = efsScanRows(q.e.store.db, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='efs' AND region=? AND kind='accessPoint' AND parent=? AND seq>? ORDER BY seq LIMIT ?", q.region, fsRow.ID, after, limit+1); err != nil {
			return nil, err
		}
	default:
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		if rows, err = efsScanRows(q.e.store.db, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='efs' AND region=? AND kind='accessPoint' AND seq>? ORDER BY seq LIMIT ?", q.region, after, limit+1); err != nil {
			return nil, err
		}
	}
	out := map[string]any{}
	if len(rows) > limit {
		rows = rows[:limit]
		out["NextToken"] = pageToken(q.op.Name, q.region, fsGiven, rows[len(rows)-1].Seq)
	}
	list := []any{}
	for _, r := range rows {
		ap, err := efsDecodeAP(r)
		if err != nil {
			return nil, err
		}
		list = append(list, q.efsDescribeAP(r, ap))
	}
	out["AccessPoints"] = list
	return q.efsProject(q.official.Output, out)
}

func efsDeleteAccessPoint(q *request) (map[string]any, error) {
	authorized, _, err := q.efsAccessPointTarget("AccessPointId")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.efsSame(tx, authorized, "AccessPointNotFound", "Access point")
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
	return map[string]any{}, err
}

// efsTagTarget resolves the ResourceId of a tagging operation: the ID or ARN
// of a file system or an access point.
func (q *request) efsTagTarget() (row, string, string, error) {
	given, _ := q.input["ResourceId"].(string)
	kind, arnKind, code, what := "fileSystem", "file-system", "FileSystemNotFound", "File system"
	if strings.HasPrefix(given, "fsap-") || strings.Contains(given, ":access-point/") {
		kind, arnKind, code, what = "accessPoint", "access-point", "AccessPointNotFound", "Access point"
	}
	id, local := q.efsLocalID(arnKind, given)
	target := given
	if !strings.HasPrefix(given, "arn:") {
		target = q.efsARN(arnKind, id)
	}
	r, found, err := q.efsRow(q.e.store.db, kind, id)
	if err != nil {
		return row{}, code, what, err
	}
	if err := q.authorize(target); err != nil {
		return row{}, code, what, err
	}
	if !local {
		return row{}, code, what, efsNotFound(code, what, given)
	}
	if !found {
		return row{}, code, what, efsNotFound(code, what, id)
	}
	return r, code, what, nil
}

func efsTagResource(q *request) (map[string]any, error) {
	add, err := efsTagsFrom(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	authorized, code, what, err := q.efsTagTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.efsSame(tx, authorized, code, what)
		if err != nil {
			return err
		}
		for k, v := range add {
			r.Tags[k] = v
		}
		if len(r.Tags) > efsMaxTags {
			return efsBad("A resource can have at most %d tags.", efsMaxTags)
		}
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

// efsUntagResource removes keys without applying the TagKey character rule,
// so a key stored by the previous release stays removable.
func efsUntagResource(q *request) (map[string]any, error) {
	keys, _ := q.input["TagKeys"].([]any)
	authorized, code, what, err := q.efsTagTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.efsSame(tx, authorized, code, what)
		if err != nil {
			return err
		}
		for _, k := range keys {
			delete(r.Tags, k.(string))
		}
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

func efsListTagsForResource(q *request) (map[string]any, error) {
	given, _ := q.input["ResourceId"].(string)
	limit, after, err := q.efsPage("MaxResults", "NextToken", efsTagPage, efsTagPage, given)
	if err != nil {
		return nil, err
	}
	r, _, _, err := q.efsTagTarget()
	if err != nil {
		return nil, err
	}
	all := efsTagList(r.Tags)
	if after > int64(len(all)) {
		return nil, efsBad("The NextToken does not belong to this request.")
	}
	page := all[after:]
	out := map[string]any{}
	if len(page) > limit {
		page = page[:limit]
		out["NextToken"] = pageToken(q.op.Name, q.region, given, after+int64(limit))
	}
	out["Tags"] = page
	return q.efsProject(q.official.Output, out)
}
