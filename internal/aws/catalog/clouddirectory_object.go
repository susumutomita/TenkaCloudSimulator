package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// Cloud Directory objects of a directory: facets from the directory's
// applied schema, typed attribute values, and named parent-child links. A
// NODE has at most one parent and may have children; a LEAF_NODE has no
// children and may have several parents. Every operation runs in one write
// transaction after authorization, so a reference resolved by path or by
// identifier cannot change between the check and the write.

type cdObject struct {
	id, objType string
	facets      []string
	seq         int64
}

func (o cdObject) isRoot(d cdDirectory) bool { return o.id == d.root }

func cdSelector(ref any) string {
	reference, _ := ref.(map[string]any)
	return cdText(reference["Selector"])
}

// cdLiveDirectory reads the directory of an object operation: a deleted
// directory is not found and a disabled one can be neither read nor written.
func (q *request) cdLiveDirectory(tx *sql.Tx, arn string) (cdDirectory, error) {
	d, err := q.cdDirectoryByARN(tx, arn)
	if err != nil {
		return cdDirectory{}, err
	}
	switch d.state {
	case "DELETED":
		return cdDirectory{}, cdNotFound("Directory %s has been deleted.", arn)
	case "DISABLED":
		return cdDirectory{}, cdFault("validation", "DirectoryNotEnabledException", "Directory %s is disabled.", arn)
	}
	return d, nil
}

func cdObjectByID(tx *sql.Tx, d cdDirectory, id string) (cdObject, error) {
	var o cdObject
	var facets string
	err := tx.QueryRow("SELECT id, object_type, facets, seq FROM aws_cd_objects WHERE region=? AND directory_id=? AND id=?", d.region, d.id, id).Scan(&o.id, &o.objType, &facets, &o.seq)
	if errors.Is(err, sql.ErrNoRows) {
		return cdObject{}, cdNotFound("Object %s does not exist in directory %s.", id, d.arn)
	}
	if err != nil {
		return cdObject{}, err
	}
	if err := json.Unmarshal([]byte(facets), &o.facets); err != nil {
		return cdObject{}, fmt.Errorf("stored Cloud Directory object facets are damaged: %w", err)
	}
	return o, nil
}

// cdResolve finds the object an ObjectReference names in this directory:
// "$" followed by an object identifier (optionally in double quotes), or a
// path of link names from the root starting with "/".
func cdResolve(tx *sql.Tx, d cdDirectory, ref any, member string) (cdObject, error) {
	reference, _ := ref.(map[string]any)
	selector, ok := reference["Selector"].(string)
	switch {
	case !ok || selector == "":
		return cdObject{}, invalid("%s needs a Selector.", member)
	case strings.HasPrefix(selector, "$"):
		id := selector[1:]
		if len(id) >= 2 && strings.HasPrefix(id, `"`) && strings.HasSuffix(id, `"`) {
			id = id[1 : len(id)-1]
		}
		return cdObjectByID(tx, d, id)
	case strings.HasPrefix(selector, "#"):
		return cdObject{}, invalid("%s: batch references are valid only inside BatchRead and BatchWrite, which the simulator does not implement.", member)
	case !strings.HasPrefix(selector, "/"):
		return cdObject{}, invalid("%s must start with $ (an object identifier) or / (a path).", member)
	}
	current := d.root
	if selector != "/" {
		for _, name := range strings.Split(selector[1:], "/") {
			if name == "" {
				return cdObject{}, invalid("%s has an empty link name.", member)
			}
			err := tx.QueryRow("SELECT child_id FROM aws_cd_links WHERE region=? AND directory_id=? AND parent_id=? AND link_name=?", d.region, d.id, current, name).Scan(&current)
			if errors.Is(err, sql.ErrNoRows) {
				return cdObject{}, cdNotFound("No object is found at path %s in directory %s.", selector, d.arn)
			}
			if err != nil {
				return cdObject{}, err
			}
		}
	}
	return cdObjectByID(tx, d, current)
}

// cdCheckLinkName applies the documented 64-byte limit and refuses control
// characters, which the official LinkName pattern (checked by the decoder)
// lets through.
func cdCheckLinkName(name string) error {
	if len(name) > cdLinkNameBytes {
		return invalid("LinkName is longer than %d UTF-8 bytes.", cdLinkNameBytes)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return invalid("LinkName cannot contain control characters.")
		}
	}
	return nil
}

func cdAppliedFacets(tx *sql.Tx, d cdDirectory) ([]cdFacet, error) {
	var text string
	if err := tx.QueryRow("SELECT facets FROM aws_cd_schemas WHERE arn=? AND kind='applied'", d.applied).Scan(&text); err != nil {
		return nil, err
	}
	return cdDecodeFacets(text)
}

// cdParentDepth counts the links above an object, following the single
// parent of each node.
func cdParentDepth(tx *sql.Tx, d cdDirectory, id string) (int, error) {
	depth := 0
	for depth <= cdPathDepth {
		err := tx.QueryRow("SELECT parent_id FROM aws_cd_links WHERE region=? AND directory_id=? AND child_id=? ORDER BY seq LIMIT 1", d.region, d.id, id).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return depth, nil
		}
		if err != nil {
			return 0, err
		}
		depth++
	}
	return depth, nil
}

// cdSubtreeHeight is the longest chain of links below an object.
func cdSubtreeHeight(tx *sql.Tx, d cdDirectory, id string) (int, error) {
	var height int
	err := tx.QueryRow(`WITH RECURSIVE below(id, depth) AS (SELECT ?, 0 UNION ALL
 SELECT l.child_id, below.depth+1 FROM aws_cd_links l JOIN below ON l.parent_id=below.id
 WHERE l.region=? AND l.directory_id=? AND below.depth<=?) SELECT max(depth) FROM below`, id, d.region, d.id, cdPathDepth).Scan(&height)
	return height, err
}

// cdIsAncestor reports whether node is the object or one of its ancestors.
func cdIsAncestor(tx *sql.Tx, d cdDirectory, node, of string) (bool, error) {
	for i := 0; i <= cdPathDepth+1; i++ {
		if of == node {
			return true, nil
		}
		err := tx.QueryRow("SELECT parent_id FROM aws_cd_links WHERE region=? AND directory_id=? AND child_id=? ORDER BY seq LIMIT 1", d.region, d.id, of).Scan(&of)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return false, nil
}

func cdHasParent(tx *sql.Tx, d cdDirectory, id string) (bool, error) {
	var found bool
	err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_cd_links WHERE region=? AND directory_id=? AND child_id=?)", d.region, d.id, id).Scan(&found)
	return found, err
}

// cdLink validates and writes one parent-child link inside the transaction.
func cdLink(tx *sql.Tx, d cdDirectory, parent, child cdObject, name, attachCode string) error {
	if parent.objType != "NODE" {
		return cdFault("validation", attachCode, "Only a node can have children; the parent object is a %s.", parent.objType)
	}
	if child.isRoot(d) {
		return cdFault("validation", attachCode, "The root object cannot be attached to a parent.")
	}
	if child.objType == "NODE" {
		attached, err := cdHasParent(tx, d, child.id)
		if err != nil {
			return err
		}
		if attached {
			return cdFault("validation", attachCode, "A node can have only one parent; object %s is already attached.", child.id)
		}
		cycle, err := cdIsAncestor(tx, d, child.id, parent.id)
		if err != nil {
			return err
		}
		if cycle {
			return cdFault("validation", attachCode, "Object %s cannot be attached below itself.", child.id)
		}
	}
	var taken bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_cd_links WHERE region=? AND directory_id=? AND parent_id=? AND link_name=?)", d.region, d.id, parent.id, name).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return cdFault("conflict", "LinkNameAlreadyInUseException", "Link name %s is already in use under this parent.", name)
	}
	above, err := cdParentDepth(tx, d, parent.id)
	if err != nil {
		return err
	}
	below, err := cdSubtreeHeight(tx, d, child.id)
	if err != nil {
		return err
	}
	if above+1+below > cdPathDepth {
		return cdFault("limit", "LimitExceededException", "The link would make a path deeper than %d links.", cdPathDepth)
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_cd_links(region, directory_id, parent_id, link_name, child_id, seq) VALUES(?,?,?,?,?,?)",
		d.region, d.id, parent.id, name, child.id, seq))
}

// cdAttributeBudget applies the simulator's bound on stored attribute values.
func cdAttributeBudget(tx *sql.Tx, region string) error {
	var total int64
	if err := tx.QueryRow("SELECT coalesce(sum(length(value)),0) FROM aws_cd_attributes WHERE region=?", region).Scan(&total); err != nil {
		return err
	}
	if total > cdAttributeBytesRegion {
		return cdFault("limit", "LimitExceededException", "The simulator stores at most %d bytes of attribute values per Region.", cdAttributeBytesRegion)
	}
	return nil
}

func cdPutAttribute(tx *sql.Tx, d cdDirectory, object, facet, name string, value map[string]any) error {
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO aws_cd_attributes(region, directory_id, object_id, facet, name, value, seq) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(region, directory_id, object_id, facet, name) DO UPDATE SET value=excluded.value`, d.region, d.id, object, facet, name, cdEncode(value), seq)
	return err
}

// cdKeyFacet checks an AttributeKey: the directory's applied schema and one
// of the object's facets.
func cdKeyFacet(d cdDirectory, facets []cdFacet, objectFacets []string, key map[string]any, at string) (map[string]any, map[string]any, error) {
	if cdText(key["SchemaArn"]) != d.applied {
		return nil, nil, cdFacetInvalid("%s.SchemaArn must be the applied schema %s of the directory.", at, d.applied)
	}
	facetName := cdText(key["FacetName"])
	if !slices.Contains(objectFacets, facetName) {
		return nil, nil, cdFacetInvalid("%s names facet %s, which the object does not have.", at, facetName)
	}
	facet, _ := cdFacetNamed(facets, facetName)
	attr := cdAttribute(facet, cdText(key["Name"]))
	if attr == nil {
		return nil, nil, cdFacetInvalid("%s: facet %s has no attribute %s.", at, facetName, key["Name"])
	}
	return facet, attr, nil
}

func (q *request) cdCreateObject() (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	_, hasParent := q.input["ParentReference"]
	linkName, hasLink := q.input["LinkName"].(string)
	if hasParent {
		// The service authorization reference lists AttachObject as a
		// dependent action of CreateObject; it is checked when the request
		// attaches the new object.
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":AttachObject", arn); err != nil {
			return nil, err
		}
	}
	if hasParent != hasLink {
		return nil, invalid("ParentReference and LinkName must be given together.")
	}
	if hasLink {
		if err := cdCheckLinkName(linkName); err != nil {
			return nil, err
		}
	}
	schemaFacets, _ := q.input["SchemaFacets"].([]any)
	if len(schemaFacets) == 0 {
		return nil, invalid("SchemaFacets needs at least one facet.")
	}
	if len(schemaFacets) > cdFacetsPerObject {
		return nil, cdFault("limit", "LimitExceededException", "An object can have at most %d facets.", cdFacetsPerObject)
	}
	id, err := cdNewObjectID()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		d, err := q.cdLiveDirectory(tx, arn)
		if err != nil {
			return err
		}
		facets, err := cdAppliedFacets(tx, d)
		if err != nil {
			return err
		}
		var names []string
		objType := ""
		for i, item := range schemaFacets {
			sf, _ := item.(map[string]any)
			at := fmt.Sprintf("SchemaFacets[%d]", i)
			schemaARN, facetName := cdText(sf["SchemaArn"]), cdText(sf["FacetName"])
			if schemaARN == "" || facetName == "" {
				return invalid("%s needs both SchemaArn and FacetName.", at)
			}
			if schemaARN != d.applied {
				return cdFacetInvalid("%s.SchemaArn must be the applied schema %s of the directory.", at, d.applied)
			}
			if slices.Contains(names, facetName) {
				return invalid("Facet %s is listed twice.", facetName)
			}
			facet, ok := cdFacetNamed(facets, facetName)
			if !ok {
				return cdFacetInvalid("Facet %s is not in the applied schema of the directory.", facetName)
			}
			if facet["FacetStyle"] == "DYNAMIC" {
				return invalid("Facet %s is DYNAMIC; the simulator creates objects from STATIC facets only.", facetName)
			}
			t := cdText(facet["ObjectType"])
			if t != "NODE" && t != "LEAF_NODE" {
				return invalid("Facet %s has object type %q; the simulator creates NODE and LEAF_NODE objects only (no policies or indexes).", facetName, t)
			}
			if objType != "" && objType != t {
				return invalid("The facets of one object must share an object type; %s is %s and another facet is %s.", facetName, t, objType)
			}
			objType = t
			names = append(names, facetName)
		}
		values := map[[2]string]map[string]any{}
		list, _ := q.input["ObjectAttributeList"].([]any)
		for i, item := range list {
			pair, _ := item.(map[string]any)
			at := fmt.Sprintf("ObjectAttributeList[%d]", i)
			key, _ := pair["Key"].(map[string]any)
			_, attr, err := cdKeyFacet(d, facets, names, key, at+".Key")
			if err != nil {
				return err
			}
			k := [2]string{cdText(key["FacetName"]), cdText(key["Name"])}
			if values[k] != nil {
				return invalid("%s sets attribute %s of facet %s a second time.", at, k[1], k[0])
			}
			value, err := cdTypedValue(pair["Value"], cdAttrType(attr), at+".Value")
			if err != nil {
				return err
			}
			values[k] = value
		}
		for _, name := range names {
			facet, _ := cdFacetNamed(facets, name)
			for _, attr := range cdAttributes(facet) {
				k := [2]string{name, cdText(attr["Name"])}
				if values[k] != nil {
					continue
				}
				def, _ := attr["AttributeDefinition"].(map[string]any)
				if dv, ok := def["DefaultValue"].(map[string]any); ok {
					values[k] = dv
				} else if attr["RequiredBehavior"] == "REQUIRED_ALWAYS" {
					return cdFacetInvalid("Required attribute %s of facet %s has no value.", k[1], k[0])
				}
			}
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_cd_objects WHERE region=? AND directory_id=?", d.region, d.id).Scan(&count); err != nil {
			return err
		}
		if count >= cdObjectsPerDirectory {
			return cdFault("limit", "LimitExceededException", "The simulator keeps at most %d objects per directory.", cdObjectsPerDirectory)
		}
		var parent cdObject
		if hasParent {
			if parent, err = cdResolve(tx, d, q.input["ParentReference"], "ParentReference"); err != nil {
				return err
			}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO aws_cd_objects(region, directory_id, id, object_type, facets, seq, created_ms) VALUES(?,?,?,?,?,?,?)",
			d.region, d.id, id, objType, cdEncode(names), seq, q.now().UnixMilli()); err != nil {
			return err
		}
		keys := make([][2]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b [2]string) int { return strings.Compare(a[0]+"\x00"+a[1], b[0]+"\x00"+b[1]) })
		for _, k := range keys {
			if err := cdPutAttribute(tx, d, id, k[0], k[1], values[k]); err != nil {
				return err
			}
		}
		if err := cdAttributeBudget(tx, d.region); err != nil {
			return err
		}
		if hasParent {
			// CreateObject models no InvalidAttachmentException, so a parent
			// that cannot take the new object answers ValidationException.
			return cdLink(tx, d, parent, cdObject{id: id, objType: objType}, linkName, "ValidationException")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"ObjectIdentifier": id})
}

func (q *request) cdAttachObject() (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	name := cdText(q.input["LinkName"])
	if err := cdCheckLinkName(name); err != nil {
		return nil, err
	}
	var child cdObject
	err = q.commit(func(tx *sql.Tx) error {
		d, err := q.cdLiveDirectory(tx, arn)
		if err != nil {
			return err
		}
		parent, err := cdResolve(tx, d, q.input["ParentReference"], "ParentReference")
		if err != nil {
			return err
		}
		if child, err = cdResolve(tx, d, q.input["ChildReference"], "ChildReference"); err != nil {
			return err
		}
		return cdLink(tx, d, parent, child, name, "InvalidAttachmentException")
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"AttachedObjectIdentifier": child.id})
}

func (q *request) cdDetachObject() (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	name := cdText(q.input["LinkName"])
	var detached string
	err = q.commit(func(tx *sql.Tx) error {
		d, err := q.cdLiveDirectory(tx, arn)
		if err != nil {
			return err
		}
		parent, err := cdResolve(tx, d, q.input["ParentReference"], "ParentReference")
		if err != nil {
			return err
		}
		if parent.objType != "NODE" {
			return cdFault("validation", "NotNodeException", "The parent object is a %s and has no children.", parent.objType)
		}
		err = tx.QueryRow("DELETE FROM aws_cd_links WHERE region=? AND directory_id=? AND parent_id=? AND link_name=? RETURNING child_id", d.region, d.id, parent.id, name).Scan(&detached)
		if errors.Is(err, sql.ErrNoRows) {
			return cdNotFound("The parent object has no link named %s.", name)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"DetachedObjectIdentifier": detached})
}

func (q *request) cdDeleteObject() (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		d, err := q.cdLiveDirectory(tx, arn)
		if err != nil {
			return err
		}
		o, err := cdResolve(tx, d, q.input["ObjectReference"], "ObjectReference")
		if err != nil {
			return err
		}
		if o.isRoot(d) {
			return invalid("The root object of a directory cannot be deleted.")
		}
		var linked bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_cd_links WHERE region=? AND directory_id=? AND (parent_id=? OR child_id=?))", d.region, d.id, o.id, o.id).Scan(&linked); err != nil {
			return err
		}
		if linked {
			return cdFault("validation", "ObjectNotDetachedException", "Object %s still has a parent or children; detach it first.", o.id)
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_cd_objects WHERE region=? AND directory_id=? AND id=?", d.region, d.id, o.id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// cdReadObject resolves the ObjectReference of a read inside a transaction.
func (q *request) cdReadObject(read func(tx *sql.Tx, d cdDirectory, o cdObject) error) error {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return err
	}
	return q.commit(func(tx *sql.Tx) error {
		d, err := q.cdLiveDirectory(tx, arn)
		if err != nil {
			return err
		}
		o, err := cdResolve(tx, d, q.input["ObjectReference"], "ObjectReference")
		if err != nil {
			return err
		}
		return read(tx, d, o)
	})
}

func (q *request) cdGetObjectInformation() (map[string]any, error) {
	out := map[string]any{}
	err := q.cdReadObject(func(_ *sql.Tx, d cdDirectory, o cdObject) error {
		facets := []any{}
		for _, name := range o.facets {
			facets = append(facets, map[string]any{"SchemaArn": d.applied, "FacetName": name})
		}
		out["SchemaFacets"], out["ObjectIdentifier"] = facets, o.id
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(out)
}

func cdAttributeOutput(d cdDirectory, facet, name, text string) (map[string]any, error) {
	value, err := cdDecodeValue(text)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Key": map[string]any{"SchemaArn": d.applied, "FacetName": facet, "Name": name}, "Value": cdWireValue(value)}, nil
}

func (q *request) cdGetObjectAttributes() (map[string]any, error) {
	sf, _ := q.input["SchemaFacet"].(map[string]any)
	facetName := cdText(sf["FacetName"])
	if cdText(sf["SchemaArn"]) == "" || facetName == "" {
		return nil, invalid("SchemaFacet needs both SchemaArn and FacetName.")
	}
	names, _ := q.input["AttributeNames"].([]any)
	if len(names) > cdNamedAttributesPerRead {
		return nil, cdFault("limit", "LimitExceededException", "At most %d attribute values can be read in one call.", cdNamedAttributesPerRead)
	}
	attrs := []any{}
	err := q.cdReadObject(func(tx *sql.Tx, d cdDirectory, o cdObject) error {
		facets, err := cdAppliedFacets(tx, d)
		if err != nil {
			return err
		}
		for i, name := range names {
			key := map[string]any{"SchemaArn": sf["SchemaArn"], "FacetName": facetName, "Name": name}
			if _, _, err := cdKeyFacet(d, facets, o.facets, key, fmt.Sprintf("AttributeNames[%d]", i)); err != nil {
				return err
			}
			var text string
			err := tx.QueryRow("SELECT value FROM aws_cd_attributes WHERE region=? AND directory_id=? AND object_id=? AND facet=? AND name=?", d.region, d.id, o.id, facetName, name).Scan(&text)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			item, err := cdAttributeOutput(d, facetName, cdText(name), text)
			if err != nil {
				return err
			}
			attrs = append(attrs, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"Attributes": attrs})
}

func (q *request) cdListObjectAttributes() (map[string]any, error) {
	filter, filtered := q.input["FacetFilter"].(map[string]any)
	facetName := cdText(filter["FacetName"])
	if filtered && (cdText(filter["SchemaArn"]) == "" || facetName == "") {
		return nil, invalid("FacetFilter needs both SchemaArn and FacetName.")
	}
	scope := cdText(q.input["DirectoryArn"]) + "\x00" + cdSelector(q.input["ObjectReference"]) + "\x00" + cdText(filter["SchemaArn"]) + "\x00" + facetName
	limit, after, err := q.cdPage(scope)
	if err != nil {
		return nil, err
	}
	attrs := []any{}
	out := map[string]any{}
	err = q.cdReadObject(func(tx *sql.Tx, d cdDirectory, o cdObject) error {
		if filtered && cdText(filter["SchemaArn"]) != d.applied {
			return cdFacetInvalid("FacetFilter.SchemaArn must be the applied schema %s of the directory.", d.applied)
		}
		rows, err := tx.Query("SELECT facet, name, value, seq FROM aws_cd_attributes WHERE region=? AND directory_id=? AND object_id=? AND (?='' OR facet=?) AND seq>? ORDER BY seq LIMIT ?",
			d.region, d.id, o.id, facetName, facetName, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last int64
		for rows.Next() {
			var facet, name, text string
			var seq int64
			if err := rows.Scan(&facet, &name, &text, &seq); err != nil {
				return err
			}
			if len(attrs) == limit {
				out["NextToken"] = q.cdToken(scope, last)
				break
			}
			item, err := cdAttributeOutput(d, facet, name, text)
			if err != nil {
				return err
			}
			attrs, last = append(attrs, item), seq
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out["Attributes"] = attrs
	return q.cdProject(out)
}

func (q *request) cdUpdateObjectAttributes() (map[string]any, error) {
	arn, err := q.cdDirectoryARNInput("DirectoryArn")
	if err != nil {
		return nil, err
	}
	updates, _ := q.input["AttributeUpdates"].([]any)
	var id string
	err = q.commit(func(tx *sql.Tx) error {
		d, err := q.cdLiveDirectory(tx, arn)
		if err != nil {
			return err
		}
		o, err := cdResolve(tx, d, q.input["ObjectReference"], "ObjectReference")
		if err != nil {
			return err
		}
		id = o.id
		facets, err := cdAppliedFacets(tx, d)
		if err != nil {
			return err
		}
		seen := map[[2]string]bool{}
		for i, item := range updates {
			update, _ := item.(map[string]any)
			at := fmt.Sprintf("AttributeUpdates[%d]", i)
			key, ok := update["ObjectAttributeKey"].(map[string]any)
			if !ok {
				return invalid("%s needs an ObjectAttributeKey.", at)
			}
			action, _ := update["ObjectAttributeAction"].(map[string]any)
			actionType, ok := action["ObjectAttributeActionType"].(string)
			if !ok {
				return invalid("%s needs an ObjectAttributeAction with ObjectAttributeActionType.", at)
			}
			_, attr, err := cdKeyFacet(d, facets, o.facets, key, at+".ObjectAttributeKey")
			if err != nil {
				return err
			}
			k := [2]string{cdText(key["FacetName"]), cdText(key["Name"])}
			if seen[k] {
				return invalid("%s updates attribute %s of facet %s a second time.", at, k[1], k[0])
			}
			seen[k] = true
			if def, _ := attr["AttributeDefinition"].(map[string]any); def["IsImmutable"] == true {
				return cdFacetInvalid("Attribute %s of facet %s is immutable.", k[1], k[0])
			}
			if actionType == "DELETE" {
				if attr["RequiredBehavior"] == "REQUIRED_ALWAYS" {
					return cdFacetInvalid("Required attribute %s of facet %s cannot be deleted.", k[1], k[0])
				}
				if _, err := tx.Exec("DELETE FROM aws_cd_attributes WHERE region=? AND directory_id=? AND object_id=? AND facet=? AND name=?", d.region, d.id, o.id, k[0], k[1]); err != nil {
					return err
				}
				continue
			}
			raw, ok := action["ObjectAttributeUpdateValue"]
			if !ok {
				return invalid("%s needs ObjectAttributeUpdateValue for CREATE_OR_UPDATE.", at)
			}
			value, err := cdTypedValue(raw, cdAttrType(attr), at+".ObjectAttributeAction.ObjectAttributeUpdateValue")
			if err != nil {
				return err
			}
			if err := cdPutAttribute(tx, d, o.id, k[0], k[1], value); err != nil {
				return err
			}
		}
		return cdAttributeBudget(tx, d.region)
	})
	if err != nil {
		return nil, err
	}
	return q.cdProject(map[string]any{"ObjectIdentifier": id})
}

func (q *request) cdListObjectChildren() (map[string]any, error) {
	scope := cdText(q.input["DirectoryArn"]) + "\x00" + cdSelector(q.input["ObjectReference"])
	limit, after, err := q.cdPage(scope)
	if err != nil {
		return nil, err
	}
	children := map[string]any{}
	out := map[string]any{}
	err = q.cdReadObject(func(tx *sql.Tx, d cdDirectory, o cdObject) error {
		if o.objType != "NODE" {
			return cdFault("validation", "NotNodeException", "Object %s is a %s and has no children.", o.id, o.objType)
		}
		rows, err := tx.Query("SELECT link_name, child_id, seq FROM aws_cd_links WHERE region=? AND directory_id=? AND parent_id=? AND seq>? ORDER BY seq LIMIT ?",
			d.region, d.id, o.id, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last int64
		for rows.Next() {
			var name, child string
			var seq int64
			if err := rows.Scan(&name, &child, &seq); err != nil {
				return err
			}
			if len(children) == limit {
				out["NextToken"] = q.cdToken(scope, last)
				break
			}
			children[name], last = child, seq
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out["Children"] = children
	return q.cdProject(out)
}

func (q *request) cdListObjectParents() (map[string]any, error) {
	all, _ := q.input["IncludeAllLinksToEachParent"].(bool)
	scope := cdText(q.input["DirectoryArn"]) + "\x00" + cdSelector(q.input["ObjectReference"]) + "\x00" + fmt.Sprint(all)
	limit, after, err := q.cdPage(scope)
	if err != nil {
		return nil, err
	}
	parents := map[string]any{}
	links := []any{}
	out := map[string]any{}
	err = q.cdReadObject(func(tx *sql.Tx, d cdDirectory, o cdObject) error {
		if o.isRoot(d) {
			return cdFault("validation", "CannotListParentOfRootException", "The root object has no parent.")
		}
		// Without IncludeAllLinksToEachParent each parent is listed once,
		// with its first link, before the page is cut.
		query := `SELECT parent_id, link_name, seq FROM aws_cd_links l WHERE region=? AND directory_id=? AND child_id=? AND seq>?
 AND (? OR seq=(SELECT min(seq) FROM aws_cd_links m WHERE m.region=l.region AND m.directory_id=l.directory_id AND m.child_id=l.child_id AND m.parent_id=l.parent_id))
 ORDER BY seq LIMIT ?`
		rows, err := tx.Query(query, d.region, d.id, o.id, after, all, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last int64
		count := 0
		for rows.Next() {
			var parent, name string
			var seq int64
			if err := rows.Scan(&parent, &name, &seq); err != nil {
				return err
			}
			if count == limit {
				out["NextToken"] = q.cdToken(scope, last)
				break
			}
			if all {
				links = append(links, map[string]any{"ObjectIdentifier": parent, "LinkName": name})
			} else {
				parents[parent] = name
			}
			count, last = count+1, seq
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if all {
		out["ParentLinks"] = links
	} else {
		out["Parents"] = parents
	}
	return q.cdProject(out)
}

// cdPathFrom walks the single parents of nodes from an object to the root.
// It reports false when the chain ends at an object that is not the root.
func cdPathFrom(tx *sql.Tx, d cdDirectory, id string) ([]string, []string, bool, error) {
	ids, names := []string{id}, []string{}
	for i := 0; i <= cdPathDepth; i++ {
		if id == d.root {
			slices.Reverse(ids)
			slices.Reverse(names)
			return ids, names, true, nil
		}
		var name string
		err := tx.QueryRow("SELECT parent_id, link_name FROM aws_cd_links WHERE region=? AND directory_id=? AND child_id=? ORDER BY seq LIMIT 1", d.region, d.id, id).Scan(&id, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, false, nil
		}
		if err != nil {
			return nil, nil, false, err
		}
		ids, names = append(ids, id), append(names, name)
	}
	return nil, nil, false, nil
}

func (q *request) cdListObjectParentPaths() (map[string]any, error) {
	scope := cdText(q.input["DirectoryArn"]) + "\x00" + cdSelector(q.input["ObjectReference"])
	limit, after, err := q.cdPage(scope)
	if err != nil {
		return nil, err
	}
	paths := []any{}
	out := map[string]any{}
	err = q.cdReadObject(func(tx *sql.Tx, d cdDirectory, o cdObject) error {
		if o.isRoot(d) {
			if after == 0 {
				paths = append(paths, map[string]any{"Path": "/", "ObjectIdentifiers": []any{o.id}})
			}
			return nil
		}
		// One path per link into the object, in link order; a link whose
		// parent chain does not reach the root gives no path.
		rows, err := tx.Query("SELECT parent_id, link_name, seq FROM aws_cd_links WHERE region=? AND directory_id=? AND child_id=? AND seq>? ORDER BY seq",
			d.region, d.id, o.id, after)
		if err != nil {
			return err
		}
		type link struct {
			parent, name string
			seq          int64
		}
		var incoming []link
		for rows.Next() {
			var l link
			if err := rows.Scan(&l.parent, &l.name, &l.seq); err != nil {
				rows.Close()
				return err
			}
			incoming = append(incoming, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var last int64
		for _, l := range incoming {
			ids, names, reached, err := cdPathFrom(tx, d, l.parent)
			if err != nil {
				return err
			}
			if !reached {
				continue
			}
			if len(paths) == limit {
				out["NextToken"] = q.cdToken(scope, last)
				break
			}
			identifiers := []any{}
			for _, id := range append(ids, o.id) {
				identifiers = append(identifiers, id)
			}
			paths = append(paths, map[string]any{"Path": "/" + strings.Join(append(names, l.name), "/"), "ObjectIdentifiers": identifiers})
			last = l.seq
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out["PathToObjectIdentifiersList"] = paths
	return q.cdProject(out)
}
