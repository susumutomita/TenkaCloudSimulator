package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Amazon MemoryDB control plane: clusters and access control lists (ACLs)
// beside the stored parameter groups, subnet groups and users. Clusters and
// ACLs are rows of aws_catalog_resources (kinds "cluster" and "acl"), so the
// shared tag operations, Region isolation and restarts need no other table.
// Their lifecycle is evaluated against the engine clock on every read; no
// timer writes a row. Redis clients use the clusters over local ports (redis.go).

// Simulator choices, reported in Bounds.
const (
	memDBTransitionMS = 2000 // creating, updating and modifying last this long
	memDBMaxACLs      = 100  // ACLs per Region; the quota page states none
	memDBMaxPage      = 100  // the catalog's page size; the API states none
	memDBNameMax      = 40   // documented naming constraint
)

// Documented quotas ("Amazon MemoryDB endpoints and quotas").
const (
	memDBRegionNodes  = 300 // Nodes per Region
	memDBClusterNodes = 90  // Nodes per cluster per instance type
	memDBMaxReplicas  = 5   // Nodes per shard 6: one primary and up to five replicas
	memDBMaxSubnets   = 20  // Subnets per subnet group
)

// The account's built-in default user and open-access ACL ("Authenticating
// users with Access Control Lists"). They are served from code and never
// stored, so a fresh store holds no MemoryDB row.
const (
	memDBOpenAccess    = "open-access"
	memDBDefaultUser   = "default"
	memDBDefaultAccess = "on ~* &* +@all"
)

// memDBName is the documented naming constraint of clusters, users and ACLs:
// letters, digits and hyphens, starting with a letter, without two
// consecutive hyphens or a trailing hyphen; the length is checked apart.
var memDBName = regexp.MustCompile(`^[A-Za-z](-?[A-Za-z0-9])*$`)

var memDBBuiltinARN = regexp.MustCompile(`^arn:[a-z-]+:memorydb:[a-z0-9-]*:[0-9]{12}:(acl/open-access|user/default)$`)

func memDBValidName(what, name string) error {
	if len(name) < 1 || len(name) > memDBNameMax || !memDBName.MatchString(name) {
		return &fault{kind: "validation", code: "InvalidParameterValueException",
			message: what + " must be 1 to 40 letters, digits or hyphens, begin with a letter, and neither contain two consecutive hyphens nor end with a hyphen."}
	}
	return nil
}

func memDBFault(kind, code, format string, args ...any) error {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func memDBInvalid(format string, args ...any) error {
	return memDBFault("validation", "InvalidParameterValueException", format, args...)
}

func memDBCombination(format string, args ...any) error {
	return memDBFault("validation", "InvalidParameterCombinationException", format, args...)
}

func memDBUnsupported(member string) error {
	return &fault{kind: "unsupported", code: "InvalidParameterValueException", message: member + " is not supported by the simulator."}
}

func (q *request) memDBARN(kind, name string) string {
	return "arn:aws:memorydb:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + name
}

func (q *request) memDBProject(shape string, value map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// Every value built here has the official output shape, so the projection
	// keeps it; a member outside the shape would only be dropped.
	out, _ := enc.project(shape, normalized, 0)
	projected, _ := out.(map[string]any)
	return projected, nil
}

// memDBRow reads one resource of the Region by its exact stored name.
func (q *request) memDBRow(db querier, kind, name string) (row, bool, error) {
	r, err := findBy(db, "memorydb", q.region, kind, "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

// memDBPage reads MaxResults and NextToken of a Describe request. MaxResults
// must be positive and is capped at the catalog's page size of 100.
func (q *request) memDBPage(scope string) (int, int64, bool, error) {
	limit := memDBMaxPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		if n < 1 {
			return 0, 0, false, memDBInvalid("MaxResults must be at least 1.")
		}
		if n < int64(limit) {
			limit = int(n)
		}
	}
	token, ok := q.input["NextToken"].(string)
	if !ok {
		return limit, 0, false, nil
	}
	after, valid := pageAfter(token, q.op.Name, q.region, scope)
	if !valid {
		return 0, 0, false, memDBInvalid("The NextToken does not belong to this request.")
	}
	return limit, after, true, nil
}

func memDBStrings(value any) []string {
	list, _ := value.([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}

func (q *request) memDBTags() (map[string]string, error) {
	if err := memDBTagRule(q.input); err != nil {
		return nil, err
	}
	tags := map[string]string{}
	if value, ok := q.input["Tags"]; ok {
		tags = q.tagsFrom("TagList", value)
	}
	if len(tags) > maxTagsPerResource {
		return nil, memDBFault("tags", "TagQuotaPerResourceExceeded", "At most %d tags are supported per resource.", maxTagsPerResource)
	}
	return tags, nil
}

// memDBTagRule refuses a tag key with the aws: prefix, which the developer
// guide page "Tagging your MemoryDB resources" reserves for AWS use, and, as
// the simulator's choice, a control character in a key or a value.
func memDBTagRule(input map[string]any) error {
	tags, _ := input["Tags"].([]any)
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		key, _ := tag["Key"].(string)
		value, _ := tag["Value"].(string)
		if strings.HasPrefix(key, "aws:") {
			return memDBInvalid("Tag keys must not use the reserved aws: prefix.")
		}
		if strings.ContainsFunc(key+value, unicode.IsControl) {
			return memDBInvalid("Tag keys and values must not contain control characters.")
		}
	}
	return nil
}

// memDBTagOnCreate authorizes memorydb:TagResource on a new resource that is
// created with tags, as the service authorization reference lists it.
func (q *request) memDBTagOnCreate(arn string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	return q.authorizeAction("memorydb:TagResource", arn)
}

// memDBPhase is the clock-evaluated status of a cluster or ACL.
type memDBPhase struct {
	Phase string `json:"Phase"`
	Since int64  `json:"Since"`
}

func (p memDBPhase) status(now time.Time, settled string) string {
	if p.Phase != settled && now.UnixMilli()-p.Since < memDBTransitionMS {
		return p.Phase
	}
	return settled
}

// memDBACL is the stored document of an ACL row.
type memDBACL struct {
	UserNames []string `json:"UserNames"`
	memDBPhase
}

func memDBACLOf(r row) (memDBACL, error) {
	var a memDBACL
	if err := decodeDoc(r.Document, &a); err != nil || a.Phase == "" || a.UserNames == nil {
		return a, errors.New("stored Amazon MemoryDB ACL is invalid")
	}
	return a, nil
}

// memDBUserACLs reads the ACLNames list of a stored user row. Users stored
// before ACLs existed carry an empty list.
func memDBUserACLs(r row) []string {
	return memDBStrings(r.Document["ACLNames"])
}

// memDBClusterACLs maps every ACL name of the Region to the clusters that use it.
func (q *request) memDBClusterACLs(db querier) (map[string][]string, error) {
	rows, err := list(db, "memorydb", q.region, "cluster", "")
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, r := range rows {
		c, err := memDBClusterOf(r)
		if err != nil {
			return nil, err
		}
		out[c.ACLName] = append(out[c.ACLName], r.Name)
	}
	return out, nil
}

func (q *request) memDBACLView(name, arn, status string, users, clusters []string) map[string]any {
	if clusters == nil {
		clusters = []string{}
	}
	return map[string]any{"Name": name, "ARN": arn, "Status": status, "UserNames": users, "Clusters": clusters}
}

func (q *request) memDBOpenAccessView(clusters map[string][]string) map[string]any {
	return q.memDBACLView(memDBOpenAccess, q.memDBARN("acl", memDBOpenAccess), "active", []string{memDBDefaultUser}, clusters[memDBOpenAccess])
}

func (q *request) memDBStoredACLView(r row, clusters map[string][]string) (map[string]any, error) {
	a, err := memDBACLOf(r)
	if err != nil {
		return nil, err
	}
	return q.memDBACLView(r.Name, r.ARN, a.status(q.now(), "active"), a.UserNames, clusters[r.Name]), nil
}

// memDBUsersOf checks the user names of an ACL request: no duplicates, and the
// default user belongs only to the open-access ACL.
func memDBUsersOf(value any, member string) ([]string, error) {
	names := memDBStrings(value)
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			return nil, memDBFault("conflict", "DuplicateUserNameFault", "User %s is listed twice in %s.", n, member)
		}
		seen[n] = true
		if n == memDBDefaultUser {
			return nil, memDBInvalid("The default user can only be a member of the open-access ACL.")
		}
	}
	return names, nil
}

// memDBSetUserACL adds or removes one ACL name on a stored user row.
func memDBSetUserACL(tx *sql.Tx, user row, acl string, member bool) error {
	names := slices.DeleteFunc(memDBUserACLs(user), func(n string) bool { return n == acl })
	if member {
		names = append(names, acl)
	}
	user.Document["ACLNames"] = names
	return updateRow(tx, user)
}

func memDBCreateACL(q *request) (map[string]any, error) {
	name, _ := q.input["ACLName"].(string)
	if err := memDBValidName("ACLName", name); err != nil {
		return nil, err
	}
	users, err := memDBUsersOf(q.input["UserNames"], "UserNames")
	if err != nil {
		return nil, err
	}
	tags, err := q.memDBTags()
	if err != nil {
		return nil, err
	}
	// The service authorization reference gives CreateAcl the user resource
	// type only: each named user is a target, and an ACL without users is
	// authorized against "*".
	targets := []string{"*"}
	if len(users) > 0 {
		targets = targets[:0]
		for _, u := range users {
			targets = append(targets, q.memDBARN("user", u))
		}
	}
	for _, target := range targets {
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	arn := q.memDBARN("acl", name)
	if err := q.memDBTagOnCreate(arn, tags); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	a := memDBACL{UserNames: users, memDBPhase: memDBPhase{Phase: "creating", Since: now}}
	err = q.commit(func(tx *sql.Tx) error {
		if name == memDBOpenAccess {
			return memDBFault("conflict", "ACLAlreadyExistsFault", "ACL %s already exists.", name)
		}
		if taken, err := nameTaken(tx, "memorydb", q.region, "acl", "", name); err != nil || taken {
			if err == nil {
				err = memDBFault("conflict", "ACLAlreadyExistsFault", "ACL %s already exists.", name)
			}
			return err
		}
		count, err := countKind(tx, "memorydb", q.region, "acl", "")
		if err != nil {
			return err
		}
		if count >= memDBMaxACLs {
			return memDBFault("limit", "ACLQuotaExceededFault", "The simulator supports at most %d ACLs per Region.", memDBMaxACLs)
		}
		for _, u := range users {
			user, found, err := q.memDBRow(tx, "user", u)
			if err != nil {
				return err
			}
			if !found {
				return memDBFault("notfound", "UserNotFoundFault", "User %s was not found.", u)
			}
			if err := memDBSetUserACL(tx, user, name, true); err != nil {
				return err
			}
		}
		doc, _ := encodeDoc(a)
		r := row{Service: "memorydb", Region: q.region, Kind: "acl", ID: name, Name: name, ARN: arn, Document: doc, Tags: tags}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.memDBProject(q.official.Output, map[string]any{"ACL": q.memDBACLView(name, arn, "creating", users, nil)})
}

func memDBDescribeACLs(q *request) (map[string]any, error) {
	name, named := q.input["ACLName"].(string)
	limit, after, continued, err := q.memDBPage("acl")
	if err != nil {
		return nil, err
	}
	target := q.memDBARN("acl", "*")
	if named {
		target = q.memDBARN("acl", name)
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	db := q.readStore()
	clusters, err := q.memDBClusterACLs(db)
	if err != nil {
		return nil, err
	}
	if named {
		if name == memDBOpenAccess {
			return q.memDBProject(q.official.Output, map[string]any{"ACLs": []any{q.memDBOpenAccessView(clusters)}})
		}
		r, found, err := q.memDBRow(db, "acl", name)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, memDBFault("notfound", "ACLNotFoundFault", "ACL %s was not found.", name)
		}
		view, err := q.memDBStoredACLView(r, clusters)
		if err != nil {
			return nil, err
		}
		return q.memDBProject(q.official.Output, map[string]any{"ACLs": []any{view}})
	}
	rows, err := list(db, "memorydb", q.region, "acl", "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	if !continued {
		items = append(items, q.memDBOpenAccessView(clusters))
	}
	out := map[string]any{}
	last := after
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, "acl", last)
			break
		}
		view, err := q.memDBStoredACLView(r, clusters)
		if err != nil {
			return nil, err
		}
		items = append(items, view)
		last = r.Seq
	}
	out["ACLs"] = items
	return q.memDBProject(q.official.Output, out)
}

func memDBUpdateACL(q *request) (map[string]any, error) {
	name, _ := q.input["ACLName"].(string)
	add, err := memDBUsersOf(q.input["UserNamesToAdd"], "UserNamesToAdd")
	if err != nil {
		return nil, err
	}
	remove, err := memDBUsersOf(q.input["UserNamesToRemove"], "UserNamesToRemove")
	if err != nil {
		return nil, err
	}
	for _, u := range add {
		if slices.Contains(remove, u) {
			return nil, memDBCombination("User %s is both added and removed.", u)
		}
	}
	if name == memDBOpenAccess {
		return nil, memDBInvalid("The open-access ACL cannot be modified.")
	}
	// UpdateAcl lists the acl and user resource types.
	for _, target := range append([]string{q.memDBARN("acl", name)}, q.memDBUserARNs(add, remove)...) {
		if err := q.authorize(target); err != nil {
			return nil, err
		}
	}
	var view map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		r, found, err := q.memDBRow(tx, "acl", name)
		if err != nil {
			return err
		}
		if !found {
			return memDBFault("notfound", "ACLNotFoundFault", "ACL %s was not found.", name)
		}
		a, err := memDBACLOf(r)
		if err != nil {
			return err
		}
		if status := a.status(q.now(), "active"); status != "active" {
			return memDBFault("conflict", "InvalidACLStateFault", "ACL %s is %s; it must be active.", name, status)
		}
		for _, u := range add {
			if slices.Contains(a.UserNames, u) {
				return memDBFault("conflict", "DuplicateUserNameFault", "User %s is already a member of ACL %s.", u, name)
			}
		}
		for _, u := range append(append([]string{}, add...), remove...) {
			user, found, err := q.memDBRow(tx, "user", u)
			if err != nil {
				return err
			}
			if !found {
				return memDBFault("notfound", "UserNotFoundFault", "User %s was not found.", u)
			}
			isAdd := slices.Contains(add, u)
			if !isAdd && !slices.Contains(a.UserNames, u) {
				return memDBInvalid("User %s is not a member of ACL %s.", u, name)
			}
			if err := memDBSetUserACL(tx, user, name, isAdd); err != nil {
				return err
			}
		}
		if len(add)+len(remove) > 0 {
			a.UserNames = append(slices.DeleteFunc(a.UserNames, func(n string) bool { return slices.Contains(remove, n) }), add...)
			a.memDBPhase = memDBPhase{Phase: "modifying", Since: q.now().UnixMilli()}
			doc, _ := encodeDoc(a)
			r.Document = doc
			if err := updateRow(tx, r); err != nil {
				return err
			}
		}
		clusters, err := q.memDBClusterACLs(tx)
		if err != nil {
			return err
		}
		view = q.memDBACLView(name, r.ARN, a.status(q.now(), "active"), a.UserNames, clusters[name])
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.memDBProject(q.official.Output, map[string]any{"ACL": view})
}

func (q *request) memDBUserARNs(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		for _, u := range g {
			out = append(out, q.memDBARN("user", u))
		}
	}
	return out
}

func memDBDeleteACL(q *request) (map[string]any, error) {
	name, _ := q.input["ACLName"].(string)
	if name == memDBOpenAccess {
		return nil, memDBInvalid("The open-access ACL cannot be deleted.")
	}
	if err := q.authorize(q.memDBARN("acl", name)); err != nil {
		return nil, err
	}
	var view map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := q.memDBRow(tx, "acl", name)
		if err != nil {
			return err
		}
		if !found {
			return memDBFault("notfound", "ACLNotFoundFault", "ACL %s was not found.", name)
		}
		a, err := memDBACLOf(r)
		if err != nil {
			return err
		}
		clusters, err := q.memDBClusterACLs(tx)
		if err != nil {
			return err
		}
		if len(clusters[name]) > 0 {
			return memDBFault("conflict", "InvalidACLStateFault", "ACL %s is associated with cluster %s.", name, clusters[name][0])
		}
		for _, u := range a.UserNames {
			user, found, err := q.memDBRow(tx, "user", u)
			if err != nil {
				return err
			}
			if found {
				if err := memDBSetUserACL(tx, user, name, false); err != nil {
					return err
				}
			}
		}
		view = q.memDBACLView(name, r.ARN, "deleting", a.UserNames, nil)
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.memDBProject(q.official.Output, map[string]any{"ACL": view})
}

func (q *request) memDBDefaultUserView() map[string]any {
	return map[string]any{"Name": memDBDefaultUser, "ARN": q.memDBARN("user", memDBDefaultUser), "Status": "active",
		"AccessString": memDBDefaultAccess, "ACLNames": []string{memDBOpenAccess}, "Authentication": map[string]any{"Type": "no-password"}}
}

func memDBUserView(r row) map[string]any {
	out := map[string]any{}
	for k, v := range r.Document {
		out[k] = v
	}
	out["ACLNames"] = memDBUserACLs(r)
	return out
}

func memDBDescribeUsers(q *request) (map[string]any, error) {
	if _, ok := q.input["Filters"]; ok {
		// DescribeUsers models InvalidParameterCombinationException, not
		// InvalidParameterValueException.
		return nil, memDBCombination("Filters is not supported by the simulator.")
	}
	name, named := q.input["UserName"].(string)
	limit, after, continued, err := q.memDBPage("user")
	if err != nil {
		return nil, err
	}
	target := q.memDBARN("user", "*")
	if named {
		target = q.memDBARN("user", name)
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	db := q.readStore()
	if named {
		if name == memDBDefaultUser {
			return q.memDBProject(q.official.Output, map[string]any{"Users": []any{q.memDBDefaultUserView()}})
		}
		r, found, err := q.memDBRow(db, "user", name)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, memDBFault("notfound", "UserNotFoundFault", "User %s was not found.", name)
		}
		return q.memDBProject(q.official.Output, map[string]any{"Users": []any{memDBUserView(r)}})
	}
	rows, err := list(db, "memorydb", q.region, "user", "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	if !continued {
		items = append(items, q.memDBDefaultUserView())
	}
	out := map[string]any{}
	last := after
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, "user", last)
			break
		}
		items = append(items, memDBUserView(r))
		last = r.Seq
	}
	out["Users"] = items
	return q.memDBProject(q.official.Output, out)
}

// memDBDeleteUser removes the user from every ACL of the Region, as the
// DeleteUser documentation states, and then deletes it.
func memDBDeleteUser(q *request) (map[string]any, error) {
	name, _ := q.input["UserName"].(string)
	if name == memDBDefaultUser {
		return nil, memDBInvalid("The default user cannot be deleted.")
	}
	if err := q.authorize(q.memDBARN("user", name)); err != nil {
		return nil, err
	}
	var view map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := q.memDBRow(tx, "user", name)
		if err != nil {
			return err
		}
		if !found {
			return memDBFault("notfound", "UserNotFoundFault", "User %s was not found.", name)
		}
		for _, aclName := range memDBUserACLs(r) {
			acl, found, err := q.memDBRow(tx, "acl", aclName)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			a, err := memDBACLOf(acl)
			if err != nil {
				return err
			}
			a.UserNames = slices.DeleteFunc(a.UserNames, func(n string) bool { return n == name })
			acl.Document, _ = encodeDoc(a)
			if err := updateRow(tx, acl); err != nil {
				return err
			}
		}
		view = memDBUserView(r)
		view["Status"] = "deleting"
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.memDBProject(q.official.Output, map[string]any{"User": view})
}

// memDBUpdateUser refuses the built-in default user, which cannot be modified.
func memDBUpdateUser(input map[string]any) error {
	if input["UserName"] == memDBDefaultUser {
		return Failure("InvalidParameterValueException", "The default user cannot be modified.")
	}
	return memoryDBAuthentication(input)
}

// memDBBuiltinTags refuses tag operations on the built-in open-access ACL and
// default user, which are served from code and have no stored tags.
func memDBBuiltinTags(input map[string]any) error {
	if arn, _ := input["ResourceArn"].(string); memDBBuiltinARN.MatchString(arn) {
		return Failure("InvalidParameterValueException", "The built-in open-access ACL and default user are not stored and carry no tags in the simulator.")
	}
	return memDBTagRule(input)
}

// memDBListTags answers an empty tag list for the built-in open-access ACL and
// default user after authorization, and lists stored tags otherwise.
func memDBListTags(q *request) (map[string]any, error) {
	if arn, _ := q.input["ResourceArn"].(string); memDBBuiltinARN.MatchString(arn) && strings.Contains(arn, ":memorydb:"+q.region+":"+q.e.cfg.Account+":") {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		return q.memDBProject(q.official.Output, map[string]any{"TagList": []any{}})
	}
	return q.listTags()
}

// memDBGroupInUse refuses deleting a subnet group or parameter group that a
// cluster of the Region still names.
func memDBGroupInUse(member, code string) func(*request, querier, row) error {
	return func(q *request, db querier, r row) error {
		rows, err := list(db, "memorydb", q.region, "cluster", "")
		if err != nil {
			return err
		}
		for _, c := range rows {
			if v, _ := c.Document[member].(string); v == r.Name {
				return memDBFault("dependents", code, "%s is used by cluster %s.", strings.TrimSuffix(member, "Name"), c.Name)
			}
		}
		return nil
	}
}
