package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AWS Network Security Manager: rules, templates, policies, scopes and
// deployments with their drafts and versions. nsm_enforce.go gives the published
// ones their effect on the web ACLs of local API Gateway stages.
const (
	nsmModel     = "network-security-manager"
	nsmVersions  = 10  // documented: snapshots per resource
	nsmTemplates = 2   // documented: templates per AWS WAF policy
	nsmTagLimit  = 200 // the TagMap maximum of the official model
	nsmPage      = 100 // the largest documented page, also used without maxResults
	nsmStageType = "AWS::ApiGateway::Stage"
)

// nsmLimits are the documented quotas per account and Region, in the order in
// which the resources build on each other.
var nsmLimits = []struct {
	kind, title, plural string
	limit               int
}{
	{"rule", "Rule", "Rules", 200}, {"template", "Template", "Templates", 100}, {"policy", "Policy", "Policies", 100},
	{"scope", "Scope", "Scopes", 100}, {"deployment", "Deployment", "Deployments", 100},
}

// nsmService declares the same operations for each of the five kinds.
func nsmService() *Service {
	s := &Service{Model: nsmModel, Title: "AWS Network Security Manager", IAMPrefix: nsmModel, Issues: []int{245}, Bounds: nsmBounds}
	for _, k := range nsmLimits {
		identifier := k.kind + "Identifier"
		s.Resources = append(s.Resources, &Resource{Kind: k.kind, Shape: "Get" + k.title + "Output", Summary: k.title + "Summary", ID: "alnum:32",
			ARN:      "arn:{partition}:network-security-manager:{region}:{account}:" + k.kind + ":{id}",
			IDMember: k.kind + "Id", ARNMember: k.kind + "Arn", NameMember: k.kind + "Name", Limit: k.limit})
		s.Ops = append(s.Ops,
			Op{Name: "Create" + k.title, Kind: Create, Resource: k.kind, Handle: nsmCreate, Described: true},
			Op{Name: "Get" + k.title, Kind: Read, Resource: k.kind, Lookup: identifier, Handle: nsmGet, Described: true},
			Op{Name: "List" + k.plural, Kind: List, Resource: k.kind, Handle: nsmList, Described: true},
			Op{Name: "Update" + k.title, Kind: Update, Resource: k.kind, Lookup: identifier, Handle: nsmUpdate},
			Op{Name: "Delete" + k.title, Kind: Delete, Resource: k.kind, Lookup: identifier, Handle: nsmDelete, Described: true},
			Op{Name: "Create" + k.title + "Snapshot", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.nsmSnapshot(k.kind) }},
			Op{Name: "List" + k.title + "Snapshots", Kind: Native, Handle: func(q *request) (map[string]any, error) { return q.nsmListSnapshots(k.kind) }})
	}
	s.Ops = append(s.Ops,
		Op{Name: "ListResourceAssociations", Kind: Native, Handle: nsmListAssociations},
		Op{Name: "ListResourceSynchronizationStatuses", Kind: Native, Handle: nsmListStatuses},
		Op{Name: "ListAggregateResourceSynchronizationStatuses", Kind: Native, Handle: nsmListAggregateStatuses},
		Op{Name: "ListEntityCoverages", Kind: Native, Handle: nsmListEntityCoverages},
		Op{Name: "ListProtectedResourceCoverages", Kind: Native, Handle: nsmListResourceCoverages},
		Op{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: nsmTagTarget},
		Op{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: nsmTagTarget},
		Op{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: nsmTagTarget})
	return s
}

func nsmTagTarget(input map[string]any) error {
	if strings.HasSuffix(dataText(input["resourceArn"]), ":DRAFT") {
		return invalid("resourceArn must not include a :DRAFT qualifier.")
	}
	return nil
}

// nsmRef is a parsed ARN: base is the ARN of the resource itself, and qualifier
// is "", DRAFT or the number of a version.
type nsmRef struct{ arn, kind, base, qualifier string }

func (q *request) nsmParse(arn string) (nsmRef, error) {
	prefix := "arn:aws:network-security-manager:" + q.region + ":" + q.e.cfg.Account + ":"
	parts := strings.Split(strings.TrimPrefix(arn, prefix), ":")
	if !strings.HasPrefix(arn, prefix) || len(parts) < 2 || len(parts) > 3 || nsmTitle(parts[0]) == "" {
		return nsmRef{}, invalid("%s is not the ARN of a Network Security Manager resource in this account and Region.", arn)
	}
	ref := nsmRef{arn: arn, kind: parts[0], base: prefix + parts[0] + ":" + parts[1]}
	if len(parts) == 3 {
		ref.qualifier = parts[2]
	}
	return ref, nil
}

func nsmTitle(kind string) string {
	for _, k := range nsmLimits {
		if k.kind == kind {
			return k.title
		}
	}
	return ""
}

// nsmIdentifier reads the identifier of the operation's own resource and
// authorizes the operation on it.
func (q *request) nsmIdentifier(member, kind string) (nsmRef, error) {
	ref, err := q.nsmParse(dataText(q.input[member]))
	if err != nil {
		return ref, err
	}
	if ref.kind != kind {
		return ref, invalid("%s must be the ARN of a %s.", member, kind)
	}
	if ref.qualifier == "DRAFT" {
		return ref, q.authorize(ref.base)
	}
	return ref, q.authorize(ref.arn)
}

// nsmResource is nsmIdentifier for an operation on a resource as a whole.
func (q *request) nsmResource(member, kind string) (nsmRef, error) {
	ref, err := q.nsmIdentifier(member, kind)
	if err == nil && ref.qualifier != "" {
		err = invalid("%s must be an ARN without a version or :DRAFT.", member)
	}
	return ref, err
}

func nsmFind(db querier, arn string) (row, error) {
	r, err := findARN(db, nsmModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return r, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
	}
	return r, err
}

// nsmContent takes the members that describe the resource out of a request.
// References are kept in the form in which outputs return them.
func (q *request) nsmContent(kind string) map[string]any {
	out := map[string]any{}
	for member, value := range q.input {
		if slices.Contains([]string{"clientToken", "isPublished", "updateToken", "tags", kind + "Name", kind + "Identifier"}, member) {
			continue
		}
		if slices.Contains(nsmLists, member) {
			refs := []any{}
			for _, item := range value.([]any) {
				for name, arn := range item.(map[string]any) {
					refs = append(refs, map[string]any{strings.TrimSuffix(name, "Identifier") + "Arn": arn})
				}
			}
			value = refs
		}
		out[member] = stored(value)
	}
	return out
}

// nsmLists are the members that refer to other resources of the service.
var nsmLists = []string{"associatedRuleList", "associatedTemplateAndRuleList", "associatedPolicyList", "associatedScopeList"}

// nsmRefs lists the ARNs that a description refers to, in their order, in all
// such members or in the given one.
func nsmRefs(content map[string]any, members ...string) []string {
	if members == nil {
		members = nsmLists
	}
	var out []string
	for _, member := range members {
		refs, _ := content[member].([]any)
		for _, ref := range refs {
			for _, arn := range ref.(map[string]any) {
				out = append(out, dataText(arn))
			}
		}
	}
	return out
}

func nsmPublished(r row) map[string]any {
	content, _ := r.Document["published"].(map[string]any)
	return content
}

func (q *request) nsmWantsPublished() bool {
	publish, sent := q.input["isPublished"].(bool)
	return publish || !sent
}

// nsmAuthorizeRefs authorizes the operation on every resource it refers to.
func (q *request) nsmAuthorizeRefs(content map[string]any) error {
	for _, arn := range nsmRefs(content) {
		if _, err := q.nsmParse(arn); err != nil {
			return err
		}
		if err := q.authorize(arn); err != nil {
			return err
		}
	}
	return nil
}

func nsmCreate(q *request) (map[string]any, error) {
	kind, res := q.op.Resource, q.resource()
	content := q.nsmContent(kind)
	id := newID(res.ID, "")
	r := row{Service: nsmModel, Region: q.region, Kind: kind, ID: id, Name: dataText(q.input[kind+"Name"]), ARN: q.formatARN(res, id, "", nil),
		Tags: q.nsmTags(), Document: map[string]any{"nextVersion": 1}}
	if len(nsmRefs(content)) == 0 {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
	}
	if err := q.nsmAuthorizeRefs(content); err != nil {
		return nil, err
	}
	if err := q.nsmAuthorizeTags(r.ARN); err != nil {
		return nil, err
	}
	return q.nsmAnswer(func(tx *sql.Tx) (row, error) {
		replay, made, err := q.nsmRemember(tx, r)
		if replay || err != nil {
			return made, err
		}
		if err := q.nsmDescribe(tx, &r, content); err != nil {
			return r, err
		}
		if err := insertNewResource(tx, res, &r, nil); err != nil {
			return r, err
		}
		_, err = q.nsmEvaluate(tx)
		return r, err
	})
}

func (q *request) nsmTags() map[string]string {
	if tags, sent := q.input["tags"]; sent {
		return q.tagsFrom("TagMap", tags)
	}
	return map[string]string{}
}

// nsmAuthorizeTags checks the action that every create needs when it sends tags.
func (q *request) nsmAuthorizeTags(arn string) error {
	if _, sent := q.input["tags"]; !sent {
		return nil
	}
	return q.authorizeAction(nsmModel+":TagResource", arn)
}

// nsmRemember records the client token of a request that makes r, or returns
// what the first request with that token made.
func (q *request) nsmRemember(tx *sql.Tx, r row) (bool, row, error) {
	var arn string
	err := tx.QueryRow("SELECT arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		nsmModel, q.region, q.op.Name, dataText(q.input["clientToken"]), q.now().Unix()-idempotencyLifetime).Scan(&arn)
	if err == nil {
		r.ARN = arn
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, r, err
	}
	replay, made, err := q.updateToken(tx, r)
	if errors.Is(err, sql.ErrNoRows) {
		err = &fault{kind: "conflict", message: "The resource made with this client token no longer exists."}
	}
	return replay, made, err
}

// nsmDescribe checks a new description and stores it as the published one, or as
// the draft that lies over it.
func (q *request) nsmDescribe(tx *sql.Tx, r *row, content map[string]any) error {
	publish := q.nsmWantsPublished()
	if err := q.nsmCheck(tx, *r, content, publish); err != nil {
		return err
	}
	if publish {
		r.Document["published"] = content
		delete(r.Document, "draft")
	} else {
		r.Document["draft"] = content
	}
	r.Document["updateToken"], r.Document["updatedAt"] = newID("uuid", ""), q.now().Format(time.RFC3339Nano)
	return nil
}

// nsmAnswer runs a write and answers with the resource that it returns.
func (q *request) nsmAnswer(write func(*sql.Tx) (row, error)) (map[string]any, error) {
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := write(tx)
		if err != nil {
			return err
		}
		out, err = q.nsmOutput(tx, r, "")
		return err
	})
	return out, err
}

func nsmGet(q *request) (map[string]any, error) {
	ref, err := q.nsmIdentifier(q.op.Lookup, q.op.Resource)
	if err != nil {
		return nil, err
	}
	arn := ref.arn
	if ref.qualifier == "DRAFT" {
		arn = ref.base
	}
	r, err := nsmFind(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	return q.nsmOutput(q.e.store.db, r, ref.qualifier)
}

// nsmOutput projects a resource onto the output of the operation.
func (q *request) nsmOutput(db querier, r row, qualifier string) (map[string]any, error) {
	if qualifier == "DRAFT" && r.Document["draft"] == nil {
		return nil, &fault{kind: "notfound", message: "The resource " + r.ARN + " has no draft."}
	}
	view := nsmView(r)
	if r.Kind == "deployment" {
		if err := q.nsmDeploymentView(db, view); err != nil {
			return nil, err
		}
	}
	return q.nsmProject(view), nil
}

func (q *request) nsmProject(view map[string]any) map[string]any {
	out, _ := (&encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}).project(q.official.Output, view, 0)
	return out.(map[string]any)
}

// nsmView is a resource as outputs and summaries describe it: its draft if it
// has one, otherwise what is published.
func nsmView(r row) map[string]any {
	content, status := nsmPublished(r), "ACTIVE"
	if draft, ok := r.Document["draft"].(map[string]any); ok {
		content, status = draft, "DRAFT"
	}
	view := maps.Clone(content)
	kind, snapshot := strings.CutSuffix(r.Kind, "Snapshot")
	id, version := r.ID, fmt.Sprint(r.Document["nextVersion"])
	if snapshot {
		id, version = r.Parent, r.ID
	}
	maps.Copy(view, map[string]any{kind + "Id": id, kind + "Arn": r.ARN, kind + "Name": r.Name, "status": status, "version": version,
		"isSnapshot": snapshot, "hasPublishedVersion": nsmPublished(r) != nil, "updateToken": r.Document["updateToken"], "updatedAt": r.Document["updatedAt"]})
	if kind == "template" {
		view["templateOwner"] = "CUSTOMER"
	}
	if kind == "policy" && view["associatedTemplateAndRuleList"] == nil {
		view["associatedTemplateAndRuleList"] = []any{} // outputs require it, a draft may omit it
	}
	return view
}

func nsmUpdate(q *request) (map[string]any, error) {
	kind := q.op.Resource
	ref, err := q.nsmResource(q.op.Lookup, kind)
	if err != nil {
		return nil, err
	}
	content := q.nsmContent(kind)
	if err := q.nsmAuthorizeRefs(content); err != nil {
		return nil, err
	}
	return q.nsmAnswer(func(tx *sql.Tx) (row, error) {
		r, err := nsmFind(tx, ref.arn)
		if err != nil {
			return r, err
		}
		if replay, now, err := q.updateToken(tx, r); replay || err != nil {
			return now, err
		}
		if q.input["updateToken"] != r.Document["updateToken"] {
			return r, &fault{kind: "conflict", message: "The updateToken is not the current one. Read the resource again."}
		}
		next, drafted := r.Document["draft"].(map[string]any)
		if !drafted {
			next = nsmPublished(r)
		}
		next = maps.Clone(next)
		maps.Copy(next, content)
		if err := q.nsmDescribe(tx, &r, next); err != nil {
			return r, err
		}
		if err := updateRow(tx, r); err != nil {
			return r, err
		}
		_, err = q.nsmEvaluate(tx)
		return r, err
	})
}

func nsmDelete(q *request) (map[string]any, error) {
	ref, err := q.nsmIdentifier(q.op.Lookup, q.op.Resource)
	if err != nil {
		return nil, err
	}
	if ref.qualifier == "DRAFT" {
		return nil, invalid("%s must not include a :DRAFT qualifier.", q.op.Lookup)
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		r, err := nsmFind(tx, ref.arn)
		if err != nil {
			return err
		}
		users, err := q.nsmReferrers(tx, ref)
		if err != nil {
			return err
		}
		if len(users) > 0 {
			return &fault{kind: "dependents", message: "The resource is still referenced by " + users[0].ARN + "."}
		}
		if err := deleteRow(tx, r); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=?", nsmModel, q.region, r.Kind+"Snapshot", r.ID); err != nil {
			return err
		}
		_, err = q.nsmEvaluate(tx)
		return err
	})
}

// nsmReferrers lists the published resources and versions that refer to a
// resource; without a version in the ARN, also those that refer to a version.
func (q *request) nsmReferrers(db querier, to nsmRef) ([]row, error) {
	rows, err := listWhere(db, "service=? AND region=? AND instr(document,?)>0", nsmModel, q.region, to.base)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(rows, func(r row) bool {
		return !slices.ContainsFunc(nsmRefs(nsmPublished(r)), func(arn string) bool {
			return arn == to.arn || to.qualifier == "" && strings.HasPrefix(arn, to.base+":")
		})
	}), nil
}

func nsmListAssociations(q *request) (map[string]any, error) {
	ref, err := q.nsmParse(dataText(q.input["resourceIdentifier"]))
	if err != nil {
		return nil, err
	}
	if err := q.authorize(ref.arn); err != nil {
		return nil, err
	}
	if _, err := nsmFind(q.e.store.db, ref.arn); err != nil {
		return nil, err
	}
	rows, err := q.nsmReferrers(q.e.store.db, ref)
	if err != nil {
		return nil, err
	}
	return q.nsmRows("resourceAssociations", rows, func(r row) map[string]any {
		return map[string]any{"arn": r.ARN, "resourceType": nsmTitle(strings.TrimSuffix(r.Kind, "Snapshot"))}
	})
}

func (q *request) nsmSnapshot(kind string) (map[string]any, error) {
	ref, err := q.nsmResource(kind+"Identifier", kind)
	if err != nil {
		return nil, err
	}
	live, err := nsmFind(q.e.store.db, ref.arn)
	if err != nil {
		return nil, err
	}
	next, _ := Number(live.Document["nextVersion"])
	version := strconv.Itoa(int(next))
	r := row{Service: nsmModel, Region: q.region, Kind: kind + "Snapshot", Parent: live.ID, ID: version, Name: live.Name,
		ARN: live.ARN + ":" + version, Tags: q.nsmTags()}
	if err := q.nsmAuthorizeTags(r.ARN); err != nil {
		return nil, err
	}
	return q.nsmAnswer(func(tx *sql.Tx) (row, error) {
		if replay, made, err := q.nsmRemember(tx, r); replay || err != nil {
			return made, err
		}
		if nsmPublished(live) == nil {
			return r, &fault{kind: "conflict", message: "Only a published resource can have versions. Publish " + live.ARN + " first."}
		}
		count, err := countKind(tx, nsmModel, q.region, r.Kind, r.Parent)
		if err != nil {
			return r, err
		}
		if count >= nsmVersions {
			return r, &fault{kind: "limit", message: "A resource has at most " + strconv.Itoa(nsmVersions) + " versions."}
		}
		// A version number is never used again. The update also fails when the
		// resource has changed since it was read.
		live.Document["nextVersion"] = int(next) + 1
		if err := updateRow(tx, live); err != nil {
			return r, err
		}
		r.Document = map[string]any{"published": nsmPublished(live), "updatedAt": q.now().Format(time.RFC3339Nano)}
		if r.Seq, err = nextSeq(tx); err != nil {
			return r, err
		}
		return r, insertRow(tx, r)
	})
}

func (q *request) nsmListSnapshots(kind string) (map[string]any, error) {
	ref, err := q.nsmResource(kind+"Identifier", kind)
	if err != nil {
		return nil, err
	}
	live, err := nsmFind(q.e.store.db, ref.arn)
	if err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, nsmModel, q.region, kind+"Snapshot", live.ID)
	if err != nil {
		return nil, err
	}
	return q.nsmRows("snapshots", rows, nsmView)
}

func nsmList(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var rows []row
	if q.input["templateOwner"] != "AWS" { // AWS managed templates are not offered here.
		var err error
		if rows, err = list(q.e.store.db, nsmModel, q.region, q.op.Resource, ""); err != nil {
			return nil, err
		}
	}
	if status, sent := q.input["status"]; sent {
		rows = slices.DeleteFunc(rows, func(r row) bool { return nsmView(r)["status"] != status })
	}
	return q.nsmRows(map[string]string{"rule": "rules", "template": "templates", "policy": "policies", "scope": "scopes", "deployment": "deployments"}[q.op.Resource], rows, nsmView)
}

func (q *request) nsmRows(member string, rows []row, view func(row) map[string]any) (map[string]any, error) {
	items := make([]nsmItem, len(rows))
	for i, r := range rows {
		items[i] = nsmItem{r.Seq, view(r)}
	}
	return q.nsmItems(member, items)
}

// nsmItem is one element of a list; at grows and places it for the next page.
type nsmItem struct {
	at   int64
	view map[string]any
}

func (q *request) nsmItems(member string, items []nsmItem) (map[string]any, error) {
	var after int64
	scope := fingerprint(q.input, "nextToken", "maxResults")
	if token, sent := q.input["nextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok {
			return nil, &fault{kind: "token", message: "The nextToken does not belong to this request."}
		}
	}
	limit := nsmPage
	if size, sent := Number(q.input["maxResults"]); sent {
		limit = int(size)
	}
	views, out := []any{}, map[string]any{}
	for _, item := range items {
		if item.at <= after {
			continue
		}
		if len(views) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		after = item.at
		views = append(views, item.view)
	}
	out[member] = views
	return q.nsmProject(out), nil
}
