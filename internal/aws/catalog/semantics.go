package catalog

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type request struct {
	// erFailure is a storage error met while deriving an Entity Resolution or
	// Elastic Beanstalk member.
	erFailure        error
	erGuarded        bool
	odbGuarded       bool
	sarFirst         sarVersion
	waWrites         waWrites
	conductorChecks  []conductorCheck
	committed        func()         // runs after the change of the request is stored
	cbPipeline       *cbPipeline    // set while an action of a pipeline starts its build
	cpBuilds         []*cbAdmission // of the pipeline actions that the transaction starts
	cpFetches        []cpFetchOrder // of the pipeline actions that wait for a repository
	curDelivery      *CURDelivery
	budgetPolicy     func(string, string) string
	budgetOwner      row
	budgetOwnerError error
	e                *Engine
	b                *binding
	op               *Op
	official         *Operation
	region           string
	// callerRegion is the Region the request was sent to, kept for a global
	// service whose region is the partition scope.
	callerRegion string
	principal    string
	input        map[string]any
	ctx          context.Context
	tls          bool
	host         string // of the request
	w            http.ResponseWriter
	// header holds the request headers for a service handler that verifies a
	// documented header outside the official input shape.
	header http.Header
	// useErr records a failed read made while projecting an App Runner configuration.
	useErr error
	// ancestorRow is the row an operation's Ancestor member resolved to.
	ancestorRow *row
	// passed holds the roles of NotePassRoles the caller may pass.
	passed map[string]bool
	// tokenDigest is the fingerprint of a request that Preflight completed.
	tokenDigest string
	// owner is the parent resolved before parentRow runs: the new parent of the
	// child that childRows prepares, whose row is not stored yet, or the parent
	// that a Preflight read from another service (Resource.ParentService).
	owner *row
	// m2Members are the batch sources that a new application version of AWS
	// Mainframe Modernization keeps.
	m2Members []m2Member
	// cacheErr records an ElastiCache row whose lifecycle could not be evaluated.
	cacheErr error
	// docdbErr records a DocumentDB record whose lifecycle could not be read.
	docdbErr error
	// clusterSource is the cluster or cluster snapshot whose data a new cluster
	// or snapshot takes over; nil for none.
	clusterSource *row
	// lexErr records a Lex locale whose build state could not be read.
	lexErr error
	// lexAliases holds the aliases DeleteBot authorized lex:DeleteBotAlias on.
	lexAliases []string
	// guardDutyRefused names the stored GuardDuty filter that keeps recorded
	// events from becoming findings.
	guardDutyRefused error
	// dryRun makes every check of an EC2 request and commits nothing.
	dryRun bool
	// filters are the parsed Filters of an EC2 Describe request.
	filters     []EC2Filter
	filterPaths map[string]string
	// scnImport is the file of a bill-of-materials import, read and checked
	// before the transaction that stores its records.
	scnImport *scnRun
	// ampStarted is when a request that writes a Prometheus rules file began to
	// have the due rules evaluated.
	ampStarted time.Time
}

func (q *request) execute() (map[string]any, error) {
	if (q.b.spec.Model == erModel || q.b.spec.Model == "elasticbeanstalk") && !q.erGuarded {
		q.erGuarded = true
		out, err := q.execute()
		if err == nil && q.erFailure != nil {
			return nil, q.erFailure
		}
		return out, err
	}
	if q.b.spec.Model == "repostspace" && !q.odbGuarded {
		q.odbGuarded = true
		out, err := q.execute()
		return out, q.rePostErrorFields(err)
	}
	if (q.b.spec.Model == odbModel || q.b.spec.Model == novaActModel) && !q.odbGuarded {
		q.odbGuarded = true
		out, err := q.execute()
		if q.b.spec.Model == novaActModel {
			return out, q.novaActErrorFields(err)
		}
		return out, q.odbErrorFields(err)
	}
	if kind, ok := q.op.Kinds[dataText(q.input[q.op.KindBy])]; ok {
		op := *q.op
		op.Resource, op.Kinds = kind, nil
		q.op = &op
	}
	if q.b.spec.Model == "mgh" {
		if dry, sent := q.input["DryRun"].(bool); sent {
			if dry {
				return nil, q.migrationDryRun()
			}
			delete(q.input, "DryRun")
		}
	}
	for _, member := range q.b.spec.AccountMembers {
		if value, ok := q.input[member].(string); ok && value != q.e.cfg.Account {
			return nil, invalid("%s must be the simulator account %s.", member, q.e.cfg.Account)
		}
	}
	if q.b.spec.Model == "cur" {
		if err := q.prepareCUR(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == "budgets" && (q.op.Handle != nil || q.op.Name == "UpdateBudget") {
		name := dataText(q.input["BudgetName"])
		if q.op.Name == "UpdateBudget" {
			name = dataText(lookupPath(q.input, "NewBudget.BudgetName"))
		}
		arn := q.formatARN(q.resource(), name, name, nil)
		// Bind the request to the originally named budget before the caller waits
		// for a policy snapshot. Only disclose ownership after authorization.
		q.budgetOwner, q.budgetOwnerError = findARN(mskReader{q.ctx, q.e.store.db}, "budgets", arn)
	}
	if q.b.spec.Model == "budgets" && (q.op.Name == "CreateBudget" || q.op.Name == "UpdateBudget" || q.op.Name == "CreateBudgetAction" || q.op.Name == "UpdateBudgetAction") && q.e.cfg.AuthorizeSnapshot != nil {
		var err error
		q.budgetPolicy, err = q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
		if err != nil {
			return nil, err
		}
	}
	if q.op.Check != nil {
		if err := q.op.Check(q.input); err != nil {
			return nil, err
		}
	}
	for _, res := range q.b.spec.Resources {
		if err := q.provideBuiltIn(res); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Preflight != nil {
		if err := q.b.spec.Preflight(q); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == codeBuildModel && (q.op.Name == "CreateProject" || q.op.Name == "UpdateProject") {
		if err := q.cbPassRole(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == personalizeModel {
		if err := q.personalizeDependents(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == "kendra" {
		if err := q.kendraPassRole(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == "sagemaker" && q.op.Name == "CreateFlowDefinition" {
		// The service authorization reference lists iam:PassRole for the role
		// Augmented AI assumes to write human loop output.
		if role, _ := q.input["RoleArn"].(string); role != "" {
			if err := q.authorizeAction("iam:PassRole", role); err != nil {
				return nil, err
			}
		}
	}
	// The service authorization reference lists iam:PassRole for the Greengrass
	// service role and for the role of AWS IoT Device Defender audits.
	if role, sent := q.input["roleArn"].(string); sent && (q.b.spec.Model == ggModel && q.op.Name == "AssociateServiceRoleToAccount" || q.b.spec.Model == "iot" && q.op.Name == "UpdateAccountAuditConfiguration") {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	for _, path := range q.op.PassRoles {
		for _, role := range refValues(q.input, path) {
			if err := q.authorizeAction("iam:PassRole", role); err != nil {
				return nil, err
			}
		}
	}
	for _, path := range q.op.NotePassRoles {
		for _, role := range refValues(q.input, path) {
			decision, err := q.e.cfg.Authorize(q.ctx, q.principal, "iam:PassRole", role)
			if err != nil {
				return nil, err
			}
			if q.passed == nil {
				q.passed = map[string]bool{}
			}
			q.passed[role] = decision == "allowed"
		}
	}
	if q.b.spec.Model == "appflow" {
		if err := q.appFlowPassRoles(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == "medialive" {
		if err := q.mediaLivePassRole(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == "glue" && (q.op.Name == "CreateJob" || q.op.Name == "UpdateJob") {
		if err := q.gluePassRole(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == "ssm-incidents" && (q.op.Name == "CreateResponsePlan" || q.op.Name == "UpdateResponsePlan") {
		if err := q.incidentsPassRole(); err != nil {
			return nil, err
		}
	}
	if q.b.spec.Model == amModel {
		if err := q.amCollect(); err != nil {
			return nil, err
		}
	}
	if q.e.ownedPrivateRDS != nil && q.b.spec.Model == "rds" {
		defer q.e.ownedPrivateRDS.lock(q.region, q.op.Kind)()
	}
	if q.b.spec.Model == "servicediscovery" && q.op.Kind != Tag && q.op.Kind != Untag && q.op.Kind != ListTags {
		return q.cloudMapWorkflow()
	}
	if q.b.spec.Model == "dsql" {
		return q.dsqlWorkflow()
	}
	if q.b.spec.Model == "serverlessrepo" && q.op.Handle == nil && (q.op.Name == "CreateApplication" || q.op.Name == "GetApplication" || q.op.Name == "UpdateApplication") {
		return q.sarApplication()
	}
	if q.b.spec.Model == "rds" {
		return q.docdbExecute()
	}
	if q.b.spec.Model == "lexv2-models" {
		return q.lexExecute()
	}
	if q.op.Handle != nil {
		return q.op.Handle(q)
	}
	return q.executeKind()
}

// executeKind runs the generic operation kind of the specification. A native
// handler that only decorates a generic operation calls it directly.
func (q *request) executeKind() (map[string]any, error) {
	if q.b.spec.Model == "bedrock" && q.op.Resource == "foundationModel" {
		return q.bedrockFoundationModel()
	}
	if q.b.spec.Model == "service-quotas" {
		switch q.op.Name {
		case "GetServiceQuota", "GetAWSDefaultServiceQuota":
			return q.readQuota()
		case "ListServices", "ListServiceQuotas", "ListAWSDefaultServiceQuotas":
			return q.listQuotas()
		case "RequestServiceQuotaIncrease":
			return q.requestQuotaIncrease()
		case "GetRequestedServiceQuotaChange":
			return q.getQuotaIncrease()
		case "ListRequestedServiceQuotaChangeHistory", "ListRequestedServiceQuotaChangeHistoryByQuota":
			return q.listQuotaIncreaseHistory()
		}
	}
	if q.b.spec.Model == "sesv2" && q.op.Resource == "domainIdentity" {
		if q.op.Name == "SendEmail" {
			return q.sendSESEmail()
		}
		return q.sesDomainIdentity()
	}
	switch q.op.Kind {
	case Create:
		if q.isECSTaskDefinition() {
			return q.registerECSRevision()
		}
		if q.isBatchJobDefinition() {
			return q.registerBatchDefinition()
		}
		if q.isVideoStreamCreate() {
			return q.createVideoStream()
		}
		return q.create(0)
	case Read:
		if q.b.spec.Model == "resource-groups" {
			switch q.op.Name {
			case "GetGroupQuery":
				return q.getGroupQuery()
			case "ListGroupResources":
				return q.listGroupResources()
			}
		}
		return q.read()
	case List:
		if q.b.spec.Model == "billingconductor" {
			switch q.op.Name {
			case "ListPricingPlans":
				return q.listConductorPlans()
			case "ListBillingGroups":
				return q.listConductorGroups()
			case "ListCustomLineItems":
				return q.listConductorCharges()
			}
		}
		if q.isBatchJobDefinition() {
			return q.describeBatchDefinitions()
		}
		return q.list()
	case Update:
		return q.update()
	case Delete:
		return q.remove()
	case Put:
		return q.put()
	case Tag, Untag:
		return q.tag()
	}
	return q.listTags()
}

// identifier is the value that names the target of this operation.
func (q *request) identifier() string {
	if q.resource() != nil && q.resource().Singleton {
		return "default"
	}
	for _, member := range append([]string{q.op.Lookup}, q.op.LookupAlt...) {
		if value, ok := lookupPath(q.input, member).(string); ok && value != "" {
			return value
		}
	}
	return ""
}

// lookupPath reads a member or a dotted path into nested structures.
func lookupPath(input map[string]any, path string) any {
	var current any = input
	for _, part := range strings.Split(path, ".") {
		object, ok := current.(map[string]any)
		if !ok {
			return nil
		}
		current = object[part]
	}
	return current
}

// put creates the identified resource or replaces the supplied members of
// the existing one; generated identity members are preserved.
func (q *request) put() (map[string]any, error) {
	return q.putWithUpdateAuthorization(nil)
}

// putWithUpdateAuthorization lets a native handler enforce an additional
// action on the same resource snapshot that updateRow will commit.
func (q *request) putWithUpdateAuthorization(authorize func(row) error) (map[string]any, error) {
	res := q.resource()
	parent, err := q.parentRow(res)
	if err != nil {
		return nil, err
	}
	found, err := find(q.e.store.db, q.b.spec.Model, q.region, res.Kind, parentID(parent), q.identifier())
	if errors.Is(err, sql.ErrNoRows) {
		return q.create(0)
	}
	if err != nil {
		return nil, err
	}
	if err := q.authorizeTarget(found.ARN, parent); err != nil {
		return nil, err
	}
	if authorize != nil {
		if err := authorize(found); err != nil {
			return nil, err
		}
	}
	if err := q.checkToken(res, found); err != nil {
		return nil, err
	}
	resourceShape := q.b.model.shape(res.Shape)
	tagsMember := q.tagMember(q.official.Input)
	for key, value := range q.members() {
		if key == tagsMember || q.passive(key) && key != res.NameMember {
			continue
		}
		target := key
		if alias, ok := res.Aliases[key]; ok {
			target = alias
		}
		if !res.storable(resourceShape, target) {
			return nil, &fault{kind: "unsupported", message: fmt.Sprintf("Member %s of %s is not supported by the simulator.", key, q.op.Name)}
		}
		found.Document[target] = stored(value)
	}
	if value, ok := q.input[tagsMember]; ok && tagsMember != "" {
		for k, v := range q.tagsFrom(q.b.model.shape(q.official.Input).Members[tagsMember].Shape, value) {
			found.Tags[k] = v
		}
		if len(found.Tags) > maxTagsPerResource {
			return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
		}
	}
	for _, key := range q.op.Touch {
		found.Document[key] = q.now().Format(time.RFC3339Nano)
	}
	for key, value := range q.op.Set {
		found.Document[key] = q.generated(value, found, parent)
	}
	q.rotateToken(res, found.Document)
	if err := q.checkRefs(res, found.Document); err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if err := q.checkRefsIn(tx, res, found.Document); err != nil {
			return err
		}
		return updateRow(tx, found)
	}); err != nil {
		return nil, err
	}
	return q.output(found, parent), nil
}

// members flattens the From structure into the top-level input members.
func (q *request) members() map[string]any {
	members := map[string]any{}
	for key, value := range q.input {
		if key != q.op.From || q.op.From == "" {
			members[key] = value
		}
	}
	if nested, ok := q.input[q.op.From].(map[string]any); ok {
		for key, value := range nested {
			members[key] = value
		}
	}
	return members
}

// passive reports input members that carry no state change of their own.
func (q *request) passive(key string) bool {
	if key == q.op.Lookup || key == q.op.Parent || q.op.Ancestor != "" && key == q.op.Ancestor || key == q.op.Names || key == q.op.Token || key == strings.Split(q.op.Lookup, ".")[0] {
		return true
	}
	if q.op.Children != nil && key == q.op.Children.Member {
		return true
	}
	for _, member := range q.op.LookupAlt {
		if key == member {
			return true
		}
	}
	for _, member := range q.op.Accept {
		if key == member {
			return true
		}
	}
	if slices.Contains(q.op.Match, key) {
		return true
	}
	for _, member := range q.b.spec.AccountMembers {
		if key == member {
			return true
		}
	}
	return false
}

// rejectUnconsumed refuses input members the bounded operation would ignore.
func (q *request) rejectUnconsumed(consumed map[string]bool) error {
	keys := make([]string, 0, len(q.input))
	for key := range q.input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !consumed[key] && !q.passive(key) {
			return &fault{kind: "unsupported", message: fmt.Sprintf("Member %s of %s is not supported by the simulator.", key, q.op.Name)}
		}
	}
	return nil
}

// checkRefs requires every referenced ARN to name an existing resource of
// the declared kind. A reference path may reach into structures and lists.
func (q *request) checkRefs(res *Resource, document map[string]any) error {
	return q.checkRefsIn(q.readStore(), res, document)
}

func (q *request) checkRefsIn(db querier, res *Resource, document map[string]any) error {
	if err := q.sarRefuseUnsharedOrganizations(db, res, document); err != nil {
		return err
	}
	if err := q.checkPCSLifecycle(db, res, document); err != nil {
		return err
	}
	if err := q.checkPCSQueueReferences(db, res, document); err != nil {
		return err
	}
	for _, ref := range res.references() {
		for _, value := range refValues(document, ref.path) {
			var found row
			var err error
			if ref.byID {
				found, err = findBy(db, q.b.spec.Model, q.b.spec.scope(ref.kind, q.region), ref.kind, "", value, "id")
			} else {
				found, err = findARN(db, q.b.spec.Model, value)
			}
			if errors.Is(err, sql.ErrNoRows) || err == nil && found.Kind != ref.kind {
				return &fault{kind: "notfound", code: q.b.spec.resource(ref.kind).Missing, message: fmt.Sprintf("The referenced %s %s does not exist.", ref.kind, value)}
			}
			if err != nil {
				return err
			}
			if res.CheckRef != nil {
				if err := res.CheckRef(q.region, q.e.cfg.Account, document, found); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// reference is one declared Refs or RefIDs member of a resource.
type reference struct {
	path, kind string
	byID       bool
}

// names is the identity of the target that the reference holds.
func (r reference) names(target row) string {
	if r.byID {
		return target.ID
	}
	return target.ARN
}

// references lists the declared references of a kind, ordered by path.
func (res *Resource) references() []reference {
	out := make([]reference, 0, len(res.Refs)+len(res.RefIDs))
	for path, kind := range res.Refs {
		out = append(out, reference{path: path, kind: kind})
	}
	for path, kind := range res.RefIDs {
		out = append(out, reference{path: path, kind: kind, byID: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// refValues returns the strings a reference path names in a document: a
// member, a dotted path into structures, and [] after a segment for each
// element of a list (dataflowEdges[][] reaches every string of a list of
// lists).
func refValues(document map[string]any, path string) []string {
	out := []string{}
	for _, value := range refItems(document, path) {
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// refItems is refValues for values of any type.
func refItems(document map[string]any, path string) []any {
	current := []any{document}
	for _, segment := range strings.Split(path, ".") {
		name := strings.TrimRight(segment, "[]")
		depth := (len(segment) - len(name)) / 2
		next := []any{}
		for _, value := range current {
			if object, ok := value.(map[string]any); ok && object[name] != nil {
				next = append(next, object[name])
			}
		}
		for ; depth > 0; depth-- {
			var items []any
			for _, value := range next {
				if list, ok := value.([]any); ok {
					items = append(items, list...)
				}
			}
			next = items
		}
		current = next
	}
	return current
}

// referenced refuses deleting a resource whose kind declares InUse while a
// reference of another live resource of the service names it; it runs in
// the deleting transaction so a concurrent reference cannot slip past.
func (q *request) referenced(tx *sql.Tx, res *Resource, r row) error {
	if res.InUse == "" {
		return nil
	}
	for _, other := range q.b.spec.Resources {
		var refs []reference
		for _, ref := range other.references() {
			if ref.kind == res.Kind {
				refs = append(refs, ref)
			}
		}
		if len(refs) == 0 {
			continue
		}
		rows, err := listKind(tx, r.Service, other.Kind)
		if err != nil {
			return err
		}
		for _, candidate := range rows {
			for _, ref := range refs {
				if slices.Contains(refValues(candidate.Document, ref.path), ref.names(r)) {
					message := res.InUseMessage
					if message == "" {
						message = fmt.Sprintf("The %s %s is still referenced by the %s %s.", res.Kind, r.Name, other.Kind, candidate.Name)
					}
					return &fault{kind: "dependents", code: res.InUse, message: message}
				}
			}
		}
	}
	return nil
}

func (q *request) authorize(resource string) error {
	if q.b.spec.Model == "account" && q.op.Resource == "alternateContact" {
		return q.authorizeAlternateContact(resource)
	}
	if q.b.isResourceGroupServiceAction(q.op.Name) || q.b.spec.Model == "wellarchitected" && q.op.Name == "CreateWorkload" || q.b.spec.Model == erModel && (q.op.Name == "CreateSchemaMapping" || q.op.Name == "CreateMatchingWorkflow") {
		resource = "*"
	}
	if q.b.spec.Model == "fis" {
		if err := q.fisAuthorizeActions(); err != nil {
			return err
		}
	}
	if q.op.AuthorizeEach != nil {
		for _, arn := range q.op.AuthorizeEach(q) {
			if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+q.op.action(), arn); err != nil {
				return err
			}
		}
		return nil
	}
	if q.op.AuthorizeResource != nil {
		resource = q.op.AuthorizeResource(q, resource)
	}
	if q.b.spec.Model == "lexv2-models" {
		return q.lexAuthorize(resource)
	}
	if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+q.op.action(), resource); err != nil {
		return err
	}
	if q.b.spec.Model == erModel && (q.op.Name == "CreateMatchingWorkflow" || q.op.Name == "UpdateMatchingWorkflow") {
		return q.authorizeAction("iam:PassRole", erText(q.input["roleArn"]))
	}
	if q.b.spec.Model == "fis" {
		return q.fisPassRole()
	}
	return nil
}

// authorizeChain authorizes the Ancestor row, the parent and then the target,
// in that order, so a deny on any of them wins.
func (q *request) authorizeChain(resource string, parent *row) error {
	seen := map[string]bool{}
	for _, arn := range []string{q.ancestorARN(), parentARN(parent), resource} {
		if arn == "" || seen[arn] {
			continue
		}
		seen[arn] = true
		if err := q.authorize(arn); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) ancestorARN() string {
	if q.ancestorRow == nil {
		return ""
	}
	return q.ancestorRow.ARN
}

func parentARN(parent *row) string {
	if parent == nil {
		return ""
	}
	return parent.ARN
}

// authorizeTarget separates an identity policy's resource from the
// private catalog row key only when the reviewed operation requires it.
func (q *request) authorizeTarget(resource string, parent *row) error {
	if handled, err := q.authorizePCS(resource, parent); handled {
		return err
	}
	if q.op.AuthorizeParent {
		if parent == nil || parent.ARN == "" {
			return fmt.Errorf("catalog %s/%s lacks a resolved authorization parent", q.b.spec.Model, q.op.Name)
		}
		resource = parent.ARN
	}
	if q.op.AuthorizeChain {
		return q.authorizeChain(resource, parent)
	}
	return q.authorize(resource)
}

func (q *request) authorizeAction(action, resource string) error {
	decision, err := q.e.cfg.Authorize(q.ctx, q.principal, action, resource)
	if err != nil {
		return err
	}
	return q.checkDecision(decision)
}

// authorizeTagged is authorizeAction for a resource with these tags.
func (q *request) authorizeTagged(action, resource string, tags map[string]string) error {
	if q.e.cfg.AuthorizeTagged == nil {
		return q.authorizeAction(action, resource)
	}
	decision, err := q.e.cfg.AuthorizeTagged(q.ctx, q.principal, action, resource, tags)
	if err != nil {
		return err
	}
	return q.checkDecision(decision)
}

func (q *request) checkDecision(decision string) error {
	q.w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		return &fault{kind: "denied", message: "IAM evaluation: " + decision}
	}
	return nil
}

func (q *request) resource() *Resource { return q.b.spec.resource(q.op.Resource) }

// action is the IAM action name an operation is authorized as.
func (op *Op) action() string {
	if op.Action != "" {
		return op.Action
	}
	return op.Name
}

func (q *request) arnRegion() string {
	if q.region == globalScope {
		return ""
	}
	return q.region
}

func (q *request) formatARN(res *Resource, id, name string, parent *row) string {
	replacer := []string{"{partition}", "aws", "{region}", q.arnRegion(), "{account}", q.e.cfg.Account, "{id}", id, "{name}", name}
	for _, match := range arnMember.FindAllStringSubmatch(res.ARN, -1) {
		value, ok := q.input[match[2]].(string)
		if !ok || value == "" {
			value = "*"
		} else if match[1] == "lower" {
			value = strings.ToLower(value)
		}
		replacer = append(replacer, match[0], value)
	}
	if parent != nil {
		grandparent := parent.Parent
		if grandparent == "" {
			grandparent = "*"
		}
		replacer = append(replacer, "{parent}", parent.ID, "{parentName}", parent.Name, "{grandparent}", grandparent)
	} else {
		replacer = append(replacer, "{parent}", "*", "{parentName}", "*", "{grandparent}", "*")
	}
	return strings.NewReplacer(replacer...).Replace(res.ARN)
}

// parentRow resolves the parent identified by the operation's parent member.
func (q *request) parentRow(res *Resource) (*row, error) {
	if res.Parent == "" || q.op.EveryParent && q.input[q.op.Parent] == nil {
		return nil, nil
	}
	if q.owner != nil {
		return q.owner, nil
	}
	if q.op.Through != "" {
		return q.parentThrough(res)
	}
	identifier, _ := q.input[q.op.Parent].(string)
	parentRes := q.b.spec.resource(res.Parent)
	ancestorID := ""
	if q.op.Ancestor != "" {
		ancestorRes := q.b.spec.resource(parentRes.Parent)
		ancestorIdentifier, _ := q.input[q.op.Ancestor].(string)
		ancestor, err := find(q.e.store.db, q.b.spec.Model, q.region, ancestorRes.Kind, "", ancestorIdentifier)
		if errors.Is(err, sql.ErrNoRows) {
			if err := q.authorize(q.missingARN(ancestorRes, ancestorIdentifier, nil)); err != nil {
				return nil, err
			}
			if err := q.authorizeMissingChain(res, parentRes, chainID(ancestorIdentifier), true); err != nil {
				return nil, err
			}
			return nil, q.missingResource(ancestorRes.Kind, ancestorIdentifier, fmt.Sprintf("The %s %s does not exist.", ancestorRes.Kind, ancestorIdentifier))
		}
		if err != nil {
			return nil, err
		}
		ancestorID = ancestor.ID
		q.ancestorRow = &ancestor
	}
	resolve := find
	if parentRes.IdentityOnly {
		resolve = findIdentity
	}
	found, err := resolve(q.e.store.db, q.b.spec.Model, q.region, parentRes.Kind, ancestorID, identifier)
	if errors.Is(err, sql.ErrNoRows) && res.AlsoParent != "" {
		found, err = find(q.e.store.db, q.b.spec.Model, q.region, res.AlsoParent, "", identifier)
	}
	if errors.Is(err, sql.ErrNoRows) {
		if q.op.AuthorizeChain && q.ancestorRow != nil {
			if err := q.authorize(q.ancestorRow.ARN); err != nil {
				return nil, err
			}
		}
		// A missing parent under a resolved ancestor is authorized with the real
		// ancestor in its ARN, never a wildcard that a policy cannot match.
		if err := q.authorize(q.missingARN(parentRes, identifier, q.ancestorRow)); err != nil {
			return nil, err
		}
		if err := q.authorizeMissingChain(res, parentRes, ancestorID, false); err != nil {
			return nil, err
		}
		return nil, q.missingResource(parentRes.Kind, identifier, fmt.Sprintf("The %s %s does not exist.", parentRes.Kind, identifier))
	}
	if err != nil {
		return nil, err
	}
	return &found, nil
}

// parentThrough resolves the parent of the resource that Op.Through names.
func (q *request) parentThrough(res *Resource) (*row, error) {
	identifier, _ := lookupPath(q.input, q.op.Through).(string)
	named, err := listWhere(q.e.store.db, "service=? AND region=? AND kind=? AND id=?", q.b.spec.Model, q.region, res.Kind, identifier)
	if err != nil {
		return nil, err
	}
	if len(named) > 0 {
		parent, err := findBy(q.e.store.db, q.b.spec.Model, q.region, res.Parent, "", named[0].Parent, "id")
		if !errors.Is(err, sql.ErrNoRows) {
			return &parent, err
		}
	}
	if err := q.authorize(q.formatARN(res, identifier, identifier, nil)); err != nil {
		return nil, err
	}
	missing := &fault{kind: "notfound", code: res.Shape + "NotFound", message: fmt.Sprintf("The %s %s does not exist.", res.Kind, identifier)}
	if !slices.Contains(q.official.Errors, missing.code) && q.b.model.Shapes[missing.code] != nil {
		// The API reference documents the error of the kind also where the
		// pinned model omits it (CreateVolume VolumeNotFound).
		missing.kind = "missing"
	}
	return nil, missing
}

// missingARN is the ARN a missing parent or ancestor is authorized on. An
// AuthorizeChain operation uses an ARN identifier as given, as
// authorizeMissingChain does, so a policy matches a missing resource named by
// its ARN as it matches an existing one; otherwise the ARN is built from the
// resource's template.
func (q *request) missingARN(res *Resource, identifier string, parent *row) string {
	if q.op.AuthorizeChain && strings.HasPrefix(identifier, "arn:") {
		return identifier
	}
	return q.formatARN(res, identifier, identifier, parent)
}

// authorizeMissingChain authorizes, for an AuthorizeChain operation whose
// ancestor or parent is missing, the ARNs the request names below it, built
// from the identifiers in the request: the parent when the ancestor is
// missing, and the target when the operation names one. A policy then refuses
// a missing chain with the same patterns as an existing one before the
// not-found answer. Other operations keep authorizing only the missing row.
func (q *request) authorizeMissingChain(res, parentRes *Resource, ancestorID string, ancestorMissing bool) error {
	if !q.op.AuthorizeChain {
		return nil
	}
	identifier, _ := q.input[q.op.Parent].(string)
	if ancestorMissing {
		parent := identifier
		if !strings.HasPrefix(parent, "arn:") {
			parent = q.formatARN(parentRes, identifier, identifier, &row{ID: ancestorID})
		}
		if err := q.authorize(parent); err != nil {
			return err
		}
	}
	if q.op.AuthorizeParent || q.op.Lookup == "" {
		// The parent is the operation's target.
		return nil
	}
	target := q.identifier()
	if !strings.HasPrefix(target, "arn:") {
		target = q.formatARN(res, target, target, &row{ID: chainID(identifier), Parent: ancestorID})
	}
	return q.authorize(target)
}

// chainID is an identifier's own ID: the last path segment of an ARN.
func chainID(identifier string) string {
	if strings.HasPrefix(identifier, "arn:") {
		return identifier[strings.LastIndex(identifier, "/")+1:]
	}
	return identifier
}

func parentID(parent *row) string {
	if parent == nil {
		return ""
	}
	return parent.ID
}

// lookup resolves the identified resource, authorizing before disclosure.
func (q *request) lookup() (row, *row, error) {
	res := q.resource()
	parent, err := q.parentRow(res)
	if err != nil {
		return row{}, nil, err
	}
	identifier := q.identifier()
	if q.isECSTaskDefinition() {
		r, err := q.lookupECSRevision(identifier)
		return r, parent, err
	}
	var found row
	if q.b.spec.Model == "kafka" || q.op.EveryParent {
		found, err = findARN(q.readStore(), q.b.spec.Model, identifier)
		if err == nil && (found.Region != q.region || found.Kind != res.Kind) {
			err = sql.ErrNoRows
		}
	} else if res.Supplied != nil {
		found, err = suppliedRow(q.current(res, nil), func(r row) bool { return r.ARN == identifier || r.ID == identifier })
	} else if res.IdentityOnly {
		found, err = findIdentity(q.e.store.db, q.b.spec.Model, q.region, res.Kind, parentID(parent), identifier)
	} else if q.op.By != "" {
		found, err = findBy(q.e.store.db, q.b.spec.Model, q.region, res.Kind, parentID(parent), identifier, q.op.By)
	} else {
		found, err = find(q.e.store.db, q.b.spec.Model, q.region, res.Kind, parentID(parent), identifier)
	}
	if errors.Is(err, sql.ErrNoRows) && res.Singleton {
		r := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, ID: "default", Name: "default", Tags: map[string]string{}, Document: map[string]any{}}
		r.ARN = q.formatARN(res, r.ID, r.Name, parent)
		if err := q.authorizeTarget(r.ARN, parent); err != nil {
			return row{}, nil, err
		}
		for key, value := range res.Generate {
			if generated := q.generated(value, r, parent); generated != nil {
				r.Document[key] = generated
			}
		}
		return r, parent, nil
	}
	if err == nil {
		res.advance(found, q.now())
	}
	if err == nil && !q.matches(found) {
		// A Match mismatch is a missing resource: answer before the stored ARN
		// is authorized, so a denied caller cannot learn that it exists.
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		guess := identifier
		if !strings.HasPrefix(identifier, "arn:") {
			guess = q.formatARN(res, identifier, identifier, parent)
		}
		if err := q.authorizeTarget(guess, parent); err != nil {
			return row{}, nil, err
		}
		return row{}, nil, q.missingResource(res.Kind, identifier, fmt.Sprintf("The %s %s does not exist.", res.Kind, identifier))
	}
	if err != nil {
		return row{}, nil, err
	}
	target := found.ARN
	if q.b.spec.Model == "pcs" {
		target, err = q.pcsStoredARN(found)
		if err != nil {
			return row{}, nil, err
		}
	}
	if err := q.authorizeTarget(target, parent); err != nil {
		return row{}, nil, err
	}
	if q.op.Guard != nil {
		if err := q.op.Guard(q, found, parent); err != nil {
			return row{}, nil, err
		}
	}
	if q.b.spec.Model == "acm" {
		if found, err = q.acmValidate(found); err != nil {
			return row{}, nil, err
		}
	}
	return pcsEffective(found, q.now()), parent, nil
}

// matches reports whether every supplied Match member equals the stored value.
func (q *request) matches(found row) bool {
	for _, member := range q.op.Match {
		if value, ok := q.input[member]; ok && fmt.Sprint(value) != fmt.Sprint(found.Document[member]) {
			return false
		}
	}
	return true
}

func newID(generator, name string) string {
	kind, size, prefix, err := idGenerator(generator)
	if err != nil {
		panic(err)
	}
	if kind == "name" {
		return name
	}
	b := make([]byte, size)
	_, _ = rand.Read(b)
	if kind == "uuid" {
		b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
		h := hex.EncodeToString(b)
		return prefix + h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	}
	alphabet := idAlphabets[kind]
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return prefix + string(b)
}

var idAlphabets = map[string]string{
	"digits": "0123456789", "hex": "0123456789abcdef", "alnum": "0123456789abcdefghijklmnopqrstuvwxyz", "base32": "abcdefghijklmnopqrstuvwxyz234567",
}

// idGenerator reads the text of an identifier generator. New checks those of the
// resources with it.
func idGenerator(text string) (kind string, size int, prefix string, err error) {
	kind, rest, _ := strings.Cut(text, ":")
	switch kind {
	case "name":
		return kind, 0, "", nil
	case "uuid":
		return kind, 16, rest, nil
	case "digits":
		size, err = strconv.Atoi(rest)
		if err != nil || size < 4 || size > 32 {
			return "", 0, "", errors.New("digits identifier generator needs a 4-32 character size")
		}
		return kind, size, "", nil
	case "alnum", "hex", "base32":
		sizeText, prefix, _ := strings.Cut(rest, ":")
		size, err = strconv.Atoi(sizeText)
		if err != nil || size < 4 || size > 64 {
			return "", 0, "", errors.New("identifier generator needs a 4-64 character size")
		}
		return kind, size, prefix, nil
	}
	return "", 0, "", errors.New("unknown identifier generator " + text)
}

// tagLike reports how a shape represents tags: "list" of key/value
// structures, "map" of strings, "specifications" (with the shape of their
// tags), or "" when the shape is not a tag shape.
func (m *Model) tagLike(shapeName string) (string, string, string) {
	shape := m.shape(shapeName)
	if shape.Type == "map" && m.shape(shape.Key.Shape).Type == "string" && m.shape(shape.Value.Shape).Type == "string" {
		return "map", "", ""
	}
	if shape.Type != "list" {
		return "", "", ""
	}
	element := m.shape(shape.Member.Shape)
	if element.Type != "structure" || len(element.Members) != 2 {
		return "", "", ""
	}
	if tags, ok := element.Members["Tags"]; ok && element.Members["ResourceType"].Shape != "" {
		// EC2 TagSpecifications: the tags of each resource type a request creates.
		return "specifications", tags.Shape, ""
	}
	for _, pair := range [][2]string{{"Key", "Value"}, {"key", "value"}, {"TagKey", "TagValue"}, {"tagKey", "tagValue"}} {
		if _, k := element.Members[pair[0]]; k {
			if _, v := element.Members[pair[1]]; v {
				return "list", pair[0], pair[1]
			}
		}
	}
	return "", "", ""
}

func (q *request) tagMember(shapeName string) string {
	shape := q.b.model.shape(shapeName)
	for _, name := range []string{"Tags", "tags", "TagList", "tagList", "Tag"} {
		if member, ok := shape.Members[name]; ok && q.b.model.isTagShape(member.Shape) {
			return name
		}
	}
	for _, name := range shape.sortedMembers() {
		if kind, _, _ := q.b.model.tagLike(shape.Members[name].Shape); kind != "" && strings.Contains(strings.ToLower(name), "tag") {
			return name
		}
	}
	return ""
}

func (q *request) tagsFrom(shapeName string, value any) map[string]string {
	kind, keyName, valueName := q.b.model.tagLike(shapeName)
	tags := map[string]string{}
	switch kind {
	case "map":
		for k, v := range value.(map[string]any) {
			tags[k] = v.(string)
		}
	case "list":
		for _, item := range value.([]any) {
			pair := item.(map[string]any)
			key, _ := pair[keyName].(string)
			val, _ := pair[valueName].(string)
			tags[key] = val
		}
	case "specifications":
		for _, item := range value.([]any) {
			if nested, sent := item.(map[string]any)["Tags"]; sent {
				maps.Copy(tags, q.tagsFrom(keyName, nested))
			}
		}
	}
	return tags
}

func (q *request) renderTags(shapeName string, tags map[string]string) any {
	kind, keyName, valueName := q.b.model.tagLike(shapeName)
	if kind == "map" {
		out := map[string]any{}
		for k, v := range tags {
			out[k] = v
		}
		return out
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{keyName: k, valueName: tags[k]})
	}
	return out
}

func idempotencyMember(shape *Shape) string {
	for _, name := range shape.sortedMembers() {
		if shape.Members[name].IdempotencyTok {
			return name
		}
	}
	return ""
}

func fingerprint(input map[string]any, skip ...string) string {
	clone := map[string]any{}
	for k, v := range input {
		if !slices.Contains(skip, k) {
			clone[k] = stored(v)
		}
	}
	data, _ := json.Marshal(clone)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// purgeTokens deletes the client tokens that no request replays any more: the
// operation's own at its tokenLifetime, where a row left until 24 hours would
// collide with the insert that follows, and all others at 24 hours. Creation
// tokens of EFS file systems stay, because a file system of an earlier release
// has its token only there (efsLegacyTokens).
func (q *request) purgeTokens(tx *sql.Tx, service string) error {
	now := q.now().Unix()
	_, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE (service!='efs' OR operation!='CreateFileSystem') AND (created<=? OR service=? AND operation=? AND created<=?)",
		now-idempotencyLifetime, service, q.op.Name, now-tokenLifetime(service, q.op.Name))
	return err
}

// updateToken records the client token of an update for the same lifetime
// as create tokens, which is also the age purgeTokens uses. A replay with
// the same parameters answers the current resource without writing; another
// request with the token is refused.
func (q *request) updateToken(tx *sql.Tx, r row) (replay bool, current row, err error) {
	member := idempotencyMember(q.b.model.shape(q.official.Input))
	token, _ := q.input[member].(string)
	replay, current, err = q.tokenReplay(tx, r)
	if token == "" || replay || err != nil {
		return replay, current, err
	}
	request := fingerprint(q.input, member)
	if err = q.purgeTokens(tx, r.Service); err != nil {
		return false, r, err
	}
	var rows int
	if err = tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return false, r, err
	}
	if rows >= maxIdempotencyRows {
		return false, r, &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	err = exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", r.Service, r.Region, q.op.Name, token, request, r.ARN, q.now().Unix()))
	return false, r, err
}

// tokenReplay finds the client token of an update among the recorded ones and
// then returns the resource as it is now.
func (q *request) tokenReplay(db querier, r row) (replay bool, current row, err error) {
	member := idempotencyMember(q.b.model.shape(q.official.Input))
	token, _ := q.input[member].(string)
	if token == "" {
		return false, r, nil
	}
	var previous, arn string
	err = db.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?", r.Service, r.Region, q.op.Name, token, q.now().Unix()-tokenLifetime(r.Service, q.op.Name)).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return false, r, nil
	}
	if err != nil {
		return false, r, err
	}
	// PCS names can identify a replacement resource after deletion.
	if r.Service == "pcs" && arn != r.ARN {
		return false, r, &fault{kind: "mismatch", message: "The client token was already used for another resource."}
	}
	if previous != fingerprint(q.input, member) {
		return false, r, &fault{kind: "mismatch", message: "The client token was already used with different parameters."}
	}
	current, err = findARN(db, r.Service, r.ARN)
	return true, current, err
}

func (q *request) now() time.Time { return q.e.cfg.Now().UTC().Truncate(time.Millisecond) }

func (q *request) generated(value any, r row, parent *row) any {
	switch nested := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, item := range nested {
			if generated := q.generated(item, r, parent); generated != nil {
				out[key] = generated
			}
		}
		return out
	case []any:
		out := []any{}
		for _, item := range nested {
			if generated := q.generated(item, r, parent); generated != nil {
				out = append(out, generated)
			}
		}
		return out
	}
	text, ok := value.(string)
	if !ok || !strings.HasPrefix(text, "$") {
		return value
	}
	if strings.HasPrefix(text, "$fmt:") {
		return strings.NewReplacer("{partition}", "aws", "{region}", q.arnRegion(), "{account}", q.e.cfg.Account, "{id}", r.ID, "{name}", r.Name).Replace(strings.TrimPrefix(text, "$fmt:"))
	}
	switch text {
	case "$arn":
		return r.ARN
	case "$id":
		return r.ID
	case "$name":
		return r.Name
	case "$now":
		return q.now().Format(time.RFC3339Nano)
	case "$uuid":
		return newID("uuid", "")
	case "$thinClientActivationCode":
		return thinClientActivationCode()
	case "$account":
		return q.e.cfg.Account
	case "$principal":
		return q.principal
	case "$region":
		return q.arnRegion()
	case "$parentArn":
		if parent != nil {
			return parent.ARN
		}
	case "$parentId":
		if parent != nil {
			return parent.ID
		}
	case "$parentName":
		if parent != nil {
			return parent.Name
		}
	}
	return nil
}

func (q *request) prepareCreate(ecsRevision int) (row, *row, error) {
	res := q.resource()
	inputShape := q.b.model.shape(q.official.Input)
	resourceShape := q.b.model.shape(res.Shape)
	parent, err := q.parentRow(res)
	if err != nil {
		return row{}, nil, err
	}
	// Creation tags are a member of the request, or of the structure From names.
	tagsShape := inputShape
	tagsMember := q.tagMember(q.official.Input)
	if tagsMember == "" && q.op.From != "" {
		from := inputShape.Members[q.op.From].Shape
		tagsShape, tagsMember = q.b.model.shape(from), q.tagMember(from)
	}
	tokenMember := idempotencyMember(inputShape)
	name := ""
	document := map[string]any{}
	supplied := map[string]bool{}
	members := q.members()
	for key, value := range members {
		// A Put names its resource with the lookup member, which is stored.
		if key == tagsMember || key == tokenMember || q.passive(key) && !(q.op.Kind == Put && key == q.op.Lookup) {
			continue
		}
		target := key
		if alias, ok := res.Aliases[key]; ok {
			target = alias
		}
		if !res.storable(resourceShape, target) {
			return row{}, nil, &fault{kind: "unsupported", message: fmt.Sprintf("Member %s of %s is not supported by the simulator.", key, q.op.Name)}
		}
		document[target] = stored(value)
		supplied[target] = true
	}
	if res.NameMember != "" {
		name, _ = document[res.NameMember].(string)
	}
	id := newID(res.ID, name)
	if res.IDPrefix != nil {
		id = res.IDPrefix(q) + id
	}
	if res.Singleton {
		id, name = "default", "default"
	}
	if name == "" {
		name = id
	}
	if id == "" {
		return row{}, nil, invalid("A name is required to identify this resource.")
	}
	tags := map[string]string{}
	if tagsMember != "" {
		if value, ok := members[tagsMember]; ok {
			tags = q.tagsFrom(tagsShape.Members[tagsMember].Shape, value)
		}
	}
	if len(tags) > q.tagLimit() {
		return row{}, nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", q.tagLimit())}
	}
	r := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, Parent: parentID(parent), ID: id, Name: name, Tags: tags}
	r.ARN = q.formatARN(res, id, name, parent)
	if ecsRevision > 0 {
		r.ARN = q.formatARN(res, fmt.Sprintf("%s:%d", name, ecsRevision), name, parent)
		r.ID = r.ARN
		document["revision"] = ecsRevision
	}
	if res.ARNMember != "" {
		document[res.ARNMember] = r.ARN
	}
	if res.IDMember != "" {
		document[res.IDMember] = r.ID
	}
	keys := make([]string, 0, len(res.Generate))
	for key := range res.Generate {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		// Literal and $name defaults are fallbacks: they never override a
		// supplied member. Other generators are server-authoritative.
		generator := fmt.Sprint(res.Generate[key])
		if _, present := document[key]; present && !strings.HasPrefix(generator, "$") || supplied[key] && generator == "$name" {
			continue
		}
		if value := q.generated(res.Generate[key], r, parent); value != nil {
			document[key] = value
		}
	}
	for _, key := range q.op.Touch {
		document[key] = q.now().Format(time.RFC3339Nano)
	}
	for key, value := range q.op.Set {
		document[key] = q.generated(value, r, parent)
	}
	q.rotateToken(res, document)
	if res.InitDocument != nil {
		res.InitDocument(document)
	}
	r.Document = document
	return r, parent, nil
}

func (q *request) create(ecsRevision int) (map[string]any, error) {
	r, parent, err := q.prepareCreate(ecsRevision)
	if err != nil {
		return nil, err
	}
	res := q.resource()
	tokenMember := idempotencyMember(q.b.model.shape(q.official.Input))
	var stream *firehoseStream
	if r.Service == "firehose" && q.e.cfg.FirehoseS3 != nil {
		verified, err := q.configureFirehose(r)
		if err != nil {
			return nil, err
		}
		stream = &verified
		r.Document["DeliveryStreamStatus"] = "ACTIVE"
	}
	var videoTime int64
	if q.isVideoStreamCreate() {
		videoTime, err = q.videoCreationTime(&r)
		if err != nil {
			return nil, err
		}
	}
	if r.Service == "billingconductor" && r.Kind == "customLineItem" {
		if err := q.prepareConductorCharge(&r); err != nil {
			return nil, err
		}
	} else if r.Service == "billingconductor" && r.Kind == "billingGroup" {
		if err := q.prepareConductorGroup(&r); err != nil {
			return nil, err
		}
	} else if r.Service == "billingconductor" && r.Kind == "pricingPlan" {
		if err := q.authorizeConductorRules(""); err != nil {
			return nil, err
		}
		r.Document["CreationTime"] = q.now().Unix()
		r.Document["LastModifiedTime"] = r.Document["CreationTime"]
	} else if q.b.spec.Model == "kafka" && q.op.Name == "CreateCluster" {
		if err := q.authorizeMSKCreate(r); err != nil {
			return nil, err
		}
	} else if err := q.authorizeTarget(r.ARN, parent); err != nil {
		return nil, err
	}
	if r.Service == "budgets" && len(r.Tags) > 0 {
		var err error
		if q.budgetPolicy != nil {
			err = q.budgetGrant("budgets:TagResource", r.ARN)
		} else {
			err = q.authorizeAction("budgets:TagResource", r.ARN)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := q.auroraAuthorizeCreate(r); err != nil {
		return nil, err
	}
	if res.TagOnCreate != "" && len(r.Tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+res.TagOnCreate, r.ARN); err != nil {
			return nil, err
		}
	}
	children, err := q.childRows(&r)
	if err != nil {
		return nil, err
	}
	tagARN := r.ARN
	if r.Service == thinClientModel {
		if token, _ := q.input[tokenMember].(string); token != "" {
			err := q.e.store.db.QueryRowContext(q.ctx, "SELECT arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
				r.Service, r.Region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&tagARN)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		if err := q.thinClientTagAuthorization(tagARN); err != nil {
			return nil, err
		}
	}
	if r.Service == "grafana" {
		if err := q.grafanaPassRole(r.Document["workspaceRoleArn"]); err != nil {
			return nil, err
		}
	}
	if r.Service == mpVODModel {
		if err := q.mpAuthorizeRole(lookupPath(r.Document, "Authorization.SecretsRoleArn")); err != nil {
			return nil, err
		}
	}
	if r.Service == "m2" {
		if err := q.m2PassRole(r); err != nil {
			return nil, err
		}
	}
	if r.Service == "chatbot" {
		if err := q.chatbotCreating(r); err != nil {
			return nil, err
		}
	}
	if r.Service == dlModel && (r.Kind == "queue" || r.Kind == "fleet") {
		if err := q.grafanaPassRole(r.Document["roleArn"]); err != nil {
			return nil, err
		}
	}
	if ecsRevision > 0 {
		if err := ecsRegistrationPermissions(q.e.cfg.Account, r, q.authorizeAction); err != nil {
			return nil, err
		}
	}
	if err := q.checkRefs(res, r.Document); err != nil {
		return nil, err
	}
	var authorityKey *pcaKeyMaterial
	if r.Service == "acm-pca" {
		// Generate the key pair after authorization and outside the write transaction.
		if authorityKey, err = pcaNewAuthority(r.Document); err != nil {
			return nil, err
		}
	}
	var certificate *acmMaterial
	if r.Service == "acm" {
		if certificate, err = q.acmIssue(&r); err != nil {
			return nil, err
		}
	}
	token, _ := q.input[tokenMember].(string)
	request := fingerprint(q.input, tokenMember)
	if r.Service == "appflow" {
		request = appFlowTokenDigest(q.input)
	} else if q.tokenDigest != "" {
		request = q.tokenDigest
	}
	var macieJobPlan *maciePlan
	if r.Service == "macie2" && r.Kind == "classificationJob" {
		// The analysis runs before, and outside, the write transaction.
		if macieJobPlan, err = q.macieAnalyze(&r, token); err != nil {
			return nil, err
		}
		if q.e.macieAnalyzed != nil {
			q.e.macieAnalyzed()
		}
	}
	tx, err := q.beginMutation()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if token != "" {
		var previous, arn string
		err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?", r.Service, r.Region, q.op.Name, token, q.now().Unix()-tokenLifetime(r.Service, q.op.Name)).Scan(&previous, &arn)
		if err == nil {
			if previous != request {
				if r.Service == "billingconductor" {
					// The stored identifier is the actual resource for this token.
					// Release the read transaction before the IAM store is queried.
					if err := tx.Rollback(); err != nil {
						return nil, err
					}
					if err := q.authorize(arn); err != nil {
						return nil, err
					}
					return nil, conductorMissingOrConflict("ConflictException", "The client token was already used with different parameters.", r.Kind, arn)
				}
				return nil, &fault{kind: "mismatch", message: "The client token was already used with different parameters."}
			}
			// An ARN made of a name can meanwhile belong to another kind: a
			// Directory Service Data group can take a deleted user's name.
			existing, err := findARN(tx, r.Service, arn)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if err != nil || existing.Kind != r.Kind {
				return nil, &fault{kind: "conflict", message: "The resource created with this client token no longer exists."}
			}
			res.advance(existing, q.now())
			if r.Service == thinClientModel && tagARN != arn {
				// A concurrent request won the token. Release the transaction
				// before asking IAM about the environment that actually won.
				if err := tx.Rollback(); err != nil {
					return nil, err
				}
				if err := q.thinClientTagAuthorization(arn); err != nil {
					return nil, err
				}
			}
			return q.output(existing, parent), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if r.Service == thinClientModel && tagARN != r.ARN {
		return nil, &fault{kind: "conflict", message: "The client token expired during authorization. Retry the request."}
	}
	if res.Same != nil {
		rows, err := listRegion(tx, r.Service, r.Region, r.Kind)
		if err != nil {
			return nil, err
		}
		if i := slices.IndexFunc(rows, func(stored row) bool { return res.Same(stored.Document, r.Document) }); i >= 0 {
			// Ask IAM about the stored resource after the transaction is released.
			if err := tx.Rollback(); err != nil {
				return nil, err
			}
			if err := q.authorizeAction(q.b.spec.IAMPrefix+":"+q.op.action(), rows[i].ARN); err != nil {
				return nil, err
			}
			return q.output(rows[i], parent), nil
		}
	}
	if err := q.checkRefsIn(tx, res, r.Document); err != nil {
		return nil, err
	}
	if res.CheckCreate != nil {
		if err := res.CheckCreate(tx, r); err != nil {
			return nil, err
		}
	}
	if err := q.checkRDSPrivatePostgresTopology(tx, r); err != nil {
		return nil, err
	}
	if err := q.docdbCreating(tx, r); err != nil {
		return nil, err
	}
	if err := q.auroraCreating(tx, r); err != nil {
		return nil, err
	}
	if r.Service == sbModel && r.Kind == "networkSettings" {
		if err := q.sbNetworkReferences(tx, r.Document); err != nil {
			return nil, err
		}
	}
	if videoTime != 0 {
		result, err := tx.ExecContext(q.ctx, "UPDATE aws_kinesisvideo_creation_clock SET last_ms=? WHERE singleton=1 AND last_ms<?", videoTime, videoTime)
		if err != nil {
			return nil, err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if updated == 0 {
			return nil, errVideoClockChanged
		}
	}
	q.curDocument(r)
	if r.Service == "macie2" && r.Kind == "classificationJob" {
		if err := q.macieCommitJob(tx, &r, macieJobPlan); err != nil {
			return nil, err
		}
	}
	if q.op.Record != nil {
		if err := q.op.Record(q, tx, &r); err != nil {
			return nil, err
		}
	}
	if err := insertNewResource(tx, res, &r, parent); err != nil {
		return nil, err
	}
	if err := q.rdsClusterStored(tx, r); err != nil {
		return nil, err
	}
	if err := q.rdsEvents(tx, r, q.op.Name); err != nil {
		return nil, err
	}
	for i := range children {
		if err := insertNewResource(tx, q.b.spec.resource(children[i].Kind), &children[i], &r); err != nil {
			return nil, err
		}
	}
	if stream != nil {
		if err := q.bindFirehose(tx, r, *stream); err != nil {
			return nil, err
		}
	}
	if r.Service == "billingconductor" && r.Kind == "customLineItem" {
		if err := q.attachConductorCharge(tx, r); err != nil {
			return nil, err
		}
	} else if r.Service == "billingconductor" && r.Kind == "billingGroup" {
		if err := q.attachConductorGroup(tx, r); err != nil {
			return nil, err
		}
	} else if r.Service == "billingconductor" && r.Kind == "pricingPlan" {
		if err := q.changeConductorRules(tx, r, true); err != nil {
			return nil, err
		}
	}
	if r.Service == "mwaa" {
		if err := q.mwaaReferences(tx, r.Document); err != nil {
			return nil, err
		}
	}
	if r.Service == "cloud9" && r.Kind == "environment" {
		if err := q.recordCloud9Owner(tx, r); err != nil {
			return nil, err
		}
	}
	if authorityKey != nil {
		if err := authorityKey.store(tx, r.ARN); err != nil {
			return nil, err
		}
	}
	if certificate != nil {
		if err := pcaUnchanged(tx, *certificate.authority, "InvalidParameterException"); err != nil {
			return nil, err
		}
		if err := certificate.store(tx, r.ARN); err != nil {
			return nil, err
		}
	}
	if err := q.deliverCUR(tx, r); err != nil {
		return nil, err
	}
	if r.Service == "budgets" {
		if err := q.evaluateBudget(tx, &r); err != nil {
			return nil, err
		}
		if _, exists := r.Document["CalculatedSpend"]; exists {
			r.Generation = 1
			if err := updateRow(tx, r); err != nil {
				return nil, err
			}
		}
	}
	if r.Service == "wellarchitected" && q.op.Name == "CreateWorkload" {
		if err := q.waCreated(tx, r); err != nil {
			return nil, err
		}
	}
	if r.Service == "serverlessrepo" && r.Kind == "application" {
		if err := q.sarCreated(tx, r); err != nil {
			return nil, err
		}
	}
	if r.Service == arcConfigModel && r.Kind == "cluster" {
		if err := q.arcClusterCreated(tx, r); err != nil {
			return nil, err
		}
	}
	if r.Service == "m2" {
		if err := q.m2Created(tx, &r); err != nil {
			return nil, err
		}
	}
	reserved := false
	if q.e.ownedPrivateRDS != nil && q.op.Name == "CreateDBInstance" && r.Service == "rds" {
		// insertRow writes generation 1. Reserve the exact identity in the
		// same transaction, then start the child only after commit.
		r.Generation = 1
		reserved, err = q.e.ownedPrivateRDS.reserve(tx, r)
		if err != nil {
			return nil, err
		}
	}
	if r.Service == "billingconductor" {
		rules, _ := q.input["PricingRuleArns"].([]any)
		if r.Kind != "pricingPlan" || len(rules) == 0 {
			q.expectConductorRow(r, 1)
		}
	}
	if token != "" {
		if err := q.purgeTokens(tx, r.Service); err != nil {
			return nil, err
		}
		var rows int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
			return nil, err
		}
		if rows >= maxIdempotencyRows {
			return nil, &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
		}
		created := q.now().Unix()
		if r.Service == "wellarchitected" {
			q.waWrites.expect("EXISTS(SELECT 1 FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND fingerprint=? AND arn=? AND created=?)", r.Service, r.Region, q.op.Name, token, request, r.ARN, created)
		}
		if r.Service == "billingconductor" {
			q.expectConductor("SELECT EXISTS(SELECT 1 FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND fingerprint=? AND arn=? AND created=?)", r.Service, r.Region, q.op.Name, token, request, r.ARN, created)
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", r.Service, r.Region, q.op.Name, token, request, r.ARN, created)); err != nil {
			return nil, err
		}
	}
	if err := q.commitMutation(tx); err != nil {
		return nil, err
	}
	if reserved {
		q.e.ownedPrivateRDS.startCommitted(q.ctx, r)
	}
	return q.output(r, parent), nil
}

// provideBuiltIn stores the BuiltIn resources of a kind that the Region of the
// request does not hold yet.
func (q *request) provideBuiltIn(res *Resource) error {
	if len(res.BuiltIn) == 0 {
		return nil
	}
	return q.commit(func(tx *sql.Tx) error {
		for _, name := range res.BuiltIn {
			r := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, ID: name, Name: name, Tags: map[string]string{}}
			r.ARN = q.formatARN(res, r.ID, r.Name, nil)
			if exists, err := nameTaken(tx, r.Service, r.Region, r.Kind, "", name); err != nil {
				return err
			} else if exists {
				continue
			}
			r.Document = map[string]any{res.ARNMember: r.ARN, res.NameMember: name}
			for member, value := range res.Generate {
				r.Document[member] = q.generated(value, r, nil)
			}
			if err := insertNewResource(tx, res, &r, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// member is the stored member that a request member writes.
func (res *Resource) member(key string) string {
	if alias, ok := res.Aliases[key]; ok {
		return alias
	}
	return key
}

func (res *Resource) exists(name string) error {
	return &fault{kind: "conflict", message: fmt.Sprintf("The %s %s already exists.", res.Kind, name)}
}

func insertNewResource(tx *sql.Tx, res *Resource, r *row, parent *row) error {
	if err := admitNewResource(tx, res, r, parent); err != nil {
		return err
	}
	return insertRow(tx, *r)
}

// admitNewResource checks that a new row may exist and gives it its place in
// the creation order.
func admitNewResource(tx *sql.Tx, res *Resource, r *row, parent *row) error {
	limit := res.liveLimit()
	count, err := countKind(tx, r.Service, r.Region, r.Kind, r.Parent)
	if err != nil {
		return err
	}
	if count >= limit {
		f := &fault{kind: "limit", code: res.LimitCode, message: fmt.Sprintf("The simulator allows at most %d %s resources per scope.", limit, res.Kind)}
		if r.Service == "cur" && r.Kind == "reportDefinition" {
			f.code = "ReportLimitReachedException"
		}
		if r.Service == dlModel && res.Kind != "budget" {
			f.message = fmt.Sprintf("The AWS Deadline Cloud quota allows at most %d %s resources per scope.", limit, res.Kind)
			f.code, f.fields = "ServiceQuotaExceededException", map[string]any{"reason": "SERVICE_QUOTA_EXCEEDED_EXCEPTION", "resourceType": res.Kind, "serviceCode": "deadline"}
		}
		if r.Service == erModel {
			f.code = "ExceedsLimitException"
			f.fields = map[string]any{"quotaName": erQuotaName(res.Kind), "quotaValue": int64(limit)}
		}
		return f
	}
	if res.Unique {
		taken, err := nameTaken(tx, r.Service, r.Region, r.Kind, r.Parent, r.Name)
		if err != nil {
			return err
		}
		if taken {
			return res.exists(r.Name)
		}
	}
	if err := parentAlive(tx, parent); err != nil {
		return err
	}
	r.Seq, err = nextSeq(tx)
	return err
}

func (q *request) read() (map[string]any, error) {
	if q.b.spec.Model == "firehose" {
		return q.describeFirehoseStream()
	}
	if err := q.rejectUnconsumed(nil); err != nil {
		return nil, err
	}
	r, parent, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if q.b.spec.Model == "sesv2" && q.op.Name == "TestRenderEmailTemplate" {
		return renderSESTemplate(q.ctx, r.Document["TemplateContent"], q.input["TemplateData"])
	}
	return q.output(r, parent), nil
}

// prepareUpdateDocument validates a candidate without committing any state.
// The native PCS availability boundary uses the same body/ref validation as
// metadata storage, while refusing unavailable provisioning before a write.
func (q *request) prepareUpdateDocument(r row, parent *row) (row, error) {
	if r.Service == "firehose" && r.Document["DeliveryStreamStatus"] == "ACTIVE" && q.op.Name == "StartDeliveryStreamEncryption" {
		return row{}, Failure("InvalidArgumentException", "Verified local Firehose delivery does not encrypt records.")
	}
	res := q.resource()
	if err := q.checkToken(res, r); err != nil {
		return row{}, err
	}
	resourceShape := q.b.model.shape(res.Shape)
	allowed := map[string]bool{}
	for _, f := range q.op.Fields {
		allowed[f] = true
	}
	members := q.members()
	var before map[string]any
	if q.op.Patch != nil {
		before = map[string]any{}
		if raw, err := json.Marshal(r.Document); err != nil {
			return row{}, err
		} else if err := json.Unmarshal(raw, &before); err != nil {
			return row{}, err
		}
	}
	for key, value := range members {
		if q.passive(key) {
			continue
		}
		target := key
		if alias, ok := res.Aliases[key]; ok {
			target = alias
		}
		if !res.storable(resourceShape, target) || !allowed[key] {
			return row{}, &fault{kind: "unsupported", message: fmt.Sprintf("Member %s of %s is not supported by the simulator.", key, q.op.Name)}
		}
		r.Document[target] = stored(value)
	}
	for _, key := range q.op.Fields {
		if _, sent := members[key]; sent || !q.op.clears(key) {
			continue
		}
		target := res.member(key)
		if value, generated := res.Generate[target]; generated {
			r.Document[target] = q.generated(value, r, parent)
		} else {
			delete(r.Document, target)
		}
	}
	if q.op.Patch != nil {
		if err := q.op.Patch(before, r.Document); err != nil {
			return row{}, err
		}
	}
	for _, key := range q.op.Touch {
		r.Document[key] = q.now().Format(time.RFC3339Nano)
	}
	for key, value := range q.op.Set {
		r.Document[key] = q.generated(value, r, parent)
	}
	if q.op.Merged != nil {
		if err := q.op.Merged(r.Document, members); err != nil {
			return row{}, err
		}
	}
	q.rotateToken(res, r.Document)
	if err := q.checkRefs(res, r.Document); err != nil {
		return row{}, err
	}
	return r, nil
}

// rename stores the name that an update wrote into the document as the name of
// the resource, which lookups and the uniqueness rule use. A row that an
// earlier version renamed only in its document is corrected by the next update
// that can write the name, unless another resource has taken that name since.
func (q *request) rename(tx *sql.Tx, res *Resource, r *row) error {
	if res.NameMember == "" || res.Singleton || !slices.ContainsFunc(q.op.Fields, func(key string) bool { return res.member(key) == res.NameMember }) {
		return nil
	}
	name, _ := r.Document[res.NameMember].(string)
	if name == "" {
		name = r.ID
	}
	if name == r.Name {
		return nil
	}
	if res.Unique {
		taken, err := nameTaken(tx, r.Service, r.Region, r.Kind, r.Parent, name)
		if err != nil {
			return err
		}
		if taken {
			previous, err := findARN(tx, r.Service, r.ARN)
			if err != nil {
				return err
			}
			if previous.Document[res.NameMember] == name {
				return nil // The update keeps the name that an earlier version wrote.
			}
			if r.Service == "dms" {
				// The modify operations document no error for a used name.
				return dmsState("The %s %s already exists.", res.Kind, name)
			}
			return res.exists(name)
		}
	}
	r.Name = name
	previous := r.ARN
	if r.Service == "rds" {
		// The name of an RDS resource is its identity and part of its ARN. Its
		// place in the creation order, and so its role in a DB cluster, stays.
		r.ID, r.ARN = name, q.formatARN(res, name, name, nil)
		r.Document[res.ARNMember] = r.ARN
	}
	return exactlyOne(tx.Exec("UPDATE aws_catalog_resources SET id=?, name=?, arn=? WHERE service=? AND arn=? AND seq=? AND generation=?", r.ID, name, r.ARN, r.Service, previous, r.Seq, r.Generation))
}

func (q *request) update() (map[string]any, error) {
	r, parent, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if q.op.Replay {
		if replay, current, err := q.tokenReplay(mskReader{q.ctx, q.e.store.db}, r); err != nil {
			return nil, err
		} else if replay {
			return q.output(current, parent), nil
		}
	}
	if err := q.thinClientTagAuthorization(r.ARN); err != nil {
		return nil, err
	}
	if r.Service == "grafana" {
		if err := q.grafanaPassRole(q.input["workspaceRoleArn"]); err != nil {
			return nil, err
		}
	}
	if r.Service == mpVODModel {
		if err := q.mpAuthorizeRole(lookupPath(q.input, "Authorization.SecretsRoleArn")); err != nil {
			return nil, err
		}
	}
	if r.Service == "chatbot" {
		if err := q.chatbotUpdating(r); err != nil {
			return nil, err
		}
	}
	if r.Service == dlModel && (r.Kind == "queue" || r.Kind == "fleet") {
		if err := q.grafanaPassRole(q.input["roleArn"]); err != nil {
			return nil, err
		}
	}
	r, err = q.prepareUpdateDocument(r, parent)
	if err != nil {
		return nil, err
	}
	res := q.resource()
	if q.e.ownedPrivateRDS != nil && r.Service == "rds" && r.Kind == "dbInstance" {
		if err := q.e.ownedPrivateRDS.preflightModify(q, r); err != nil {
			return nil, err
		}
	}
	if err := q.retireOwnedPrivateRDS(r); err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if err := q.checkRefsIn(tx, res, r.Document); err != nil {
			return err
		}
		if err := q.checkRDSPrivatePostgresTopology(tx, r); err != nil {
			return err
		}
		if err := q.docdbUpdating(tx, r); err != nil {
			return err
		}
		if err := q.auroraUpdating(tx, r); err != nil {
			return err
		}
		if r.Seq == 0 {
			// A singleton that was never stored is created by its first update.
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			r.Seq = seq
			return insertRow(tx, r)
		}
		if q.op.CheckUpdate != nil {
			previous, err := findARN(tx, r.Service, r.ARN)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && previous.Seq == r.Seq && previous.Generation == r.Generation {
				res.advance(previous, q.now())
				if err := q.op.CheckUpdate(tx, previous, r); err != nil {
					return err
				}
			}
		}
		if q.op.CheckReplacement != nil {
			previous, err := findARN(tx, r.Service, r.ARN)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			// A concurrent update/delete/recreation still receives the existing
			// CAS failure from updateRow; never validate against a new generation.
			if err == nil && previous.Seq == r.Seq && previous.Generation == r.Generation {
				res.advance(previous, q.now())
				if err := q.op.CheckReplacement(previous.Document, r.Document); err != nil {
					return err
				}
			}
		}
		if r.Service == reModel && q.op.Name == "UpdateIndexType" {
			if err := reSingleAggregator(tx, r); err != nil {
				return err
			}
		}
		if r.Service == "budgets" && q.op.Name == "UpdateBudget" {
			if err := q.evaluateBudget(tx, &r); err != nil {
				return err
			}
		}
		if r.Service == "timestream-write" && q.op.Name == "UpdateTable" {
			if err := q.updateTimeRetention(tx, r); err != nil {
				return err
			}
		}
		if r.Service == "kinesis" && (q.op.Name == "IncreaseStreamRetentionPeriod" || q.op.Name == "DecreaseStreamRetentionPeriod") {
			if err := q.changeKinesisRetention(tx, r); err != nil {
				return err
			}
		}
		if r.Service == "kinesisvideo" && q.op.Name == "UpdateDataRetention" {
			if err := q.updateVideoRetention(tx, r); err != nil {
				return err
			}
		}
		if r.Service == erModel {
			if err := q.erUpdating(tx, r); err != nil {
				return err
			}
		}
		if err := q.rename(tx, res, &r); err != nil {
			return err
		}
		if r.Service == "billingconductor" && r.Kind == "pricingPlan" {
			r.Document["LastModifiedTime"] = q.now().Unix()
		}
		if r.Service == "billingconductor" {
			q.expectConductorRow(r, r.Generation+1)
		}
		if r.Service == "wellarchitected" {
			if err := q.waWrites.workload(r, r.Generation+1); err != nil {
				return err
			}
		}
		if q.op.Replay || r.Service == sbModel && (r.Kind == "userSettings" || r.Kind == "networkSettings") {
			replay, current, err := q.updateToken(tx, r)
			if err != nil {
				return err
			}
			if replay {
				r = current
				return nil
			}
			if r.Kind == "networkSettings" && q.sbNetworkChanged() {
				if err := q.sbNetworkReferences(tx, r.Document); err != nil {
					return err
				}
			}
		}
		if r.Service == "appflow" {
			replay, current, err := q.appFlowUpdateToken(tx, r)
			if err != nil {
				return err
			}
			if replay {
				r = current
				return nil
			}
		}
		if r.Service == "m2" && q.op.Name == "UpdateApplication" {
			if err := q.m2Versioned(tx, r); err != nil {
				return err
			}
		}
		q.curDocument(r)
		if q.op.Record != nil {
			if err := q.op.Record(q, tx, &r); err != nil {
				return err
			}
		}
		if err := q.rdsEvents(tx, r, q.op.Name); err != nil {
			return err
		}
		if err := updateRow(tx, r); err != nil {
			return err
		}
		return q.deliverCUR(tx, r)
	}); err != nil {
		return nil, err
	}
	return q.output(r, parent), nil
}

// beginMutation binds the write to the request: when the caller leaves or the
// deadline passes before the commit, the change is rolled back.
func (q *request) beginMutation() (*sql.Tx, error) {
	q.conductorChecks = nil
	q.waWrites = waWrites{}
	ctx := q.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	tx, err := q.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if q.b != nil && q.b.spec.Model == "guardduty" {
		if err := q.guardDutyEvaluate(tx); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	return tx, nil
}

// database/sql checks its own child context at Commit. Its notification may
// arrive after the submitting request has already been canceled.
func (q *request) commitMutation(tx *sql.Tx) error {
	if q.dryRun {
		return ec2DryRun()
	}
	if err := q.waWrites.verify(q.ctx, tx); err != nil {
		return err
	}
	for _, check := range q.conductorChecks {
		if err := check(tx); err != nil {
			return err
		}
	}
	if q.ctx != nil {
		if err := q.ctx.Err(); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if q.committed != nil {
		q.committed()
	}
	return nil
}

func (q *request) commit(change func(*sql.Tx) error) error {
	tx, err := q.beginMutation()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		var f *fault
		if errors.As(err, &f) {
			return err
		}
		if errors.Is(err, errNotOneRow) {
			lost := &fault{kind: "conflict", message: "The resource changed concurrently; read it again before retrying."}
			// AppSync (HTTP 409) and WorkSpaces Applications model
			// ConcurrentModificationException on their writes.
			if q.b.spec.Model == "appsync" || q.b.spec.Model == "appstream" {
				lost.code = "ConcurrentModificationException"
			}
			return lost
		}
		return err
	}
	return q.commitMutation(tx)
}

func (q *request) children(res *Resource) []string {
	var kinds []string
	for _, child := range q.b.spec.Resources {
		if child.Parent == res.Kind || child.AlsoParent == res.Kind {
			kinds = append(kinds, child.Kind)
		}
	}
	return kinds
}

func (q *request) remove() (map[string]any, error) {
	if err := q.rejectUnconsumed(nil); err != nil {
		return nil, err
	}
	r, parent, err := q.lookup()
	var missing *fault
	if errors.As(err, &missing) && missing.kind == "notfound" && q.op.IdempotentDelete {
		// The official operation succeeds when the resource is already gone.
		if q.b.spec.Model == erModel {
			return map[string]any{"message": erDeleted}, nil
		}
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	if r.Seq == 0 {
		return nil, &fault{kind: "notfound", message: fmt.Sprintf("The %s has no stored configuration.", q.resource().Kind)}
	}
	res := q.resource()
	if err := q.checkToken(res, r); err != nil {
		return nil, err
	}
	if r.Service == "acm-pca" && pcaStatus(r.Document, q.now()) == "ACTIVE" {
		return nil, pcaState("An ACTIVE certificate authority cannot be deleted; set its Status to DISABLED with UpdateCertificateAuthority first.")
	}
	if err := q.retireOwnedPrivateRDS(r); err != nil {
		return nil, err
	}
	kinds := q.children(res)
	if err := q.authorizeChildDeletion(r, kinds); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if q.op.CheckDelete != nil || q.op.CheckInUse != nil {
			current, err := findARN(tx, r.Service, r.ARN)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			// A stale or missing row still receives deleteRow's existing CAS
			// failure, rather than validating a different row than authorized.
			if err == nil && current.Seq == r.Seq && current.Generation == r.Generation {
				res.advance(current, q.now())
				if q.op.CheckDelete != nil {
					if err := q.op.CheckDelete(tx, current); err != nil {
						return err
					}
				}
				if q.op.CheckInUse != nil {
					if err := q.op.CheckInUse(q, tx, current); err != nil {
						return err
					}
				}
			}
		}
		if err := lexDeleting(tx, r); err != nil {
			return err
		}
		if r.Service == "elasticbeanstalk" {
			if err := q.beanstalkDeleting(tx, r); err != nil {
				return err
			}
		}
		if err := q.referenced(tx, res, r); err != nil {
			return err
		}
		if len(kinds) > 0 {
			n, err := countChildren(tx, r.Service, r.Region, r.ID, kinds)
			if err != nil {
				return err
			}
			if n > 0 && !res.Cascade {
				return &fault{kind: "dependents", message: fmt.Sprintf("The %s %s still has dependent resources.", res.Kind, r.Name)}
			}
			if err := deleteChildren(tx, r.Service, r.Region, r.ID, kinds); err != nil {
				return err
			}
		}
		if r.Service == "billingconductor" {
			if err := q.checkConductorDelete(tx, r); err != nil {
				return err
			}
		}
		if r.Service == ssoModel {
			if err := q.ssoDeleting(tx, r); err != nil {
				return err
			}
		}
		if r.Service == reModel && r.Kind == "view" {
			// A view that is gone cannot stay the Region's default view.
			if _, err := tx.Exec("DELETE FROM aws_resource_explorer_defaults WHERE view_arn=?", r.ARN); err != nil {
				return err
			}
		}
		if r.Service == sbModel && r.Kind == "portal" {
			if err := q.sbPortalDeleting(tx, r); err != nil {
				return err
			}
		}
		if r.Service == arcConfigModel && r.Kind == "cluster" {
			if err := q.arcClusterDeleting(tx, r); err != nil {
				return err
			}
		}
		if r.Service == "appconfig" {
			if err := q.appConfigDeleteGuard(tx, r); err != nil {
				return err
			}
		}
		if r.Service == "wellarchitected" && r.Kind == "workload" {
			q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE arn=?)", r.ARN)
			q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_wa_reviews WHERE workload=?)", r.ARN)
			q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_wa_detached_reviews WHERE workload=?)", r.ARN)
			q.waWrites.expect("NOT EXISTS(SELECT 1 FROM aws_wa_milestones WHERE workload=?)", r.ARN)
		}
		if q.op.Record != nil {
			if err := q.op.Record(q, tx, &r); err != nil {
				return err
			}
		}
		if err := q.rdsEvents(tx, r, q.op.Name); err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	for key, value := range q.op.Set {
		r.Document[key] = q.generated(value, r, parent)
	}
	return q.output(r, parent), nil
}

// pagination returns the official paginator members, or the conventional
// NextToken/MaxResults members when the model declares no paginator.
func (q *request) pagination() (string, string, string) {
	if p := q.official.Paginator; p != nil {
		inputToken, _ := p.InputToken.(string)
		outputToken, _ := p.OutputToken.(string)
		return inputToken, outputToken, p.LimitKey
	}
	var inputToken, outputToken, limitKey string
	in := q.b.model.shape(q.official.Input)
	out := q.b.model.Shapes[q.official.Output]
	for _, name := range []string{"NextToken", "nextToken", "Marker", "marker"} {
		if _, ok := in.Members[name]; !ok || out == nil {
			continue
		}
		// A Marker input continues from NextMarker when the output has
		// both, since its Marker only echoes the request.
		for _, candidate := range []string{"Next" + strings.ToUpper(name[:1]) + name[1:], "next" + strings.ToUpper(name[:1]) + name[1:], name} {
			if _, ok := out.Members[candidate]; ok {
				inputToken, outputToken = name, candidate
				break
			}
		}
	}
	for _, name := range []string{"MaxResults", "maxResults", "Limit", "limit", "MaxItems", "maxItems", "MaxRecords", "PageSize", "pageSize"} {
		if _, ok := in.Members[name]; ok {
			limitKey = name
		}
	}
	return inputToken, outputToken, limitKey
}

// maxListLimit bounds any page size before it is converted to int.
const maxListLimit = 1000

// pageToken is 32 lowercase hex characters: a 64-bit digest binding the
// operation, Region and filter scope, then the last listed sequence number.
// That form fits every bound model's token constraints, including 100- and
// 128-character limits and standard base64 patterns.
func pageToken(op, region, scope string, after int64) string {
	return pageDigest(op, region, scope) + fmt.Sprintf("%016x", after)
}

func pageDigest(op, region, scope string) string {
	sum := sha256.Sum256([]byte(op + "\x00" + region + "\x00" + scope))
	return hex.EncodeToString(sum[:8])
}

// pageAfter returns the sequence number a token continues after.
func pageAfter(text, op, region, scope string) (int64, bool) {
	if len(text) != 32 || text[:16] != pageDigest(op, region, scope) {
		return 0, false
	}
	after, err := strconv.ParseInt(text[16:], 16, 64)
	return after, err == nil && after >= 0 && text[16:] == fmt.Sprintf("%016x", after)
}

func (q *request) list() (map[string]any, error) {
	if q.b.spec.Model == "firehose" {
		return q.listFirehoseStreams()
	}
	res := q.resource()
	parent, err := q.parentRow(res)
	if err != nil {
		return nil, err
	}
	inputToken, outputToken, limitKey := q.pagination()
	consumed := map[string]bool{q.op.Parent: true, inputToken: true, limitKey: true}
	if q.op.Ancestor != "" {
		consumed[q.op.Ancestor] = true
	}
	mskClusters := q.b.spec.Model == "kafka" && q.op.Name == "ListClusters"
	if mskClusters {
		consumed["ClusterNameFilter"] = true
	}
	for member := range q.op.Filters {
		consumed[member] = true
	}
	if q.b.spec.Model == "acm" {
		consumed["Includes"], consumed["CertificateStatuses"] = true, true
	}
	if q.b.model.EC2 && len(q.op.Filters) > 0 {
		consumed["Filters"] = true
	}
	appFlowProfileList := q.op.Name == "DescribeConnectorProfiles"
	if appFlowProfileList {
		consumed["connectorProfileNames"] = true
	}
	connectFlows := q.b.spec.Model == "connect" && q.op.Name == "ListContactFlows"
	if connectFlows {
		consumed["ContactFlowTypes"] = true
	}
	descending := q.op.Order == "Descending"
	if q.op.Order != "" {
		consumed["SortBy"] = true
		if by, ok := q.input["SortBy"]; ok && by != "CreationTime" {
			return nil, invalid("SortBy %v is not supported by the simulator: the list is sorted by CreationTime.", by)
		}
		for _, member := range []string{"SortOrder", "Order", "sortOrder"} {
			consumed[member] = true
			if order, ok := q.input[member].(string); ok {
				descending = strings.EqualFold(order, "Descending")
			}
		}
	}
	if err := q.rejectUnconsumed(consumed); err != nil {
		return nil, err
	}
	limit := 100
	if limitKey != "" {
		member := q.b.model.shape(q.official.Input).Members[limitKey]
		if max := q.b.model.shape(member.Shape).Max; max != nil && int(*max) < limit {
			limit = int(*max)
		}
		if n, ok := q.input[limitKey].(int64); ok {
			if n < 1 {
				return nil, invalid("%s must be at least 1.", limitKey)
			}
			// The bound check keeps the conversion within int on every platform.
			if n <= maxListLimit && int(n) < limit {
				limit = int(n)
			}
		} else if q.op.DefaultPage > 0 && q.op.DefaultPage < limit {
			limit = q.op.DefaultPage
		}
	}
	listResource := q.formatARN(res, "*", "*", parent)
	if q.op.ListRequiresWildcard {
		listResource = "*"
	}
	if q.op.AuthorizeParent && parent != nil && parent.ARN != "" {
		listResource = parent.ARN
	}
	if handled, err := q.authorizePCS(listResource, parent); handled {
		if err != nil {
			return nil, err
		}
	} else if q.op.AuthorizeChain {
		if err := q.authorizeChain(listResource, parent); err != nil {
			return nil, err
		}
	} else if err := q.authorize(listResource); err != nil {
		return nil, err
	}
	var rows []row
	if q.op.EveryRegion {
		rows, err = listKind(q.readStore(), q.b.spec.Model, res.Kind)
	} else if q.op.EveryParent && parent == nil {
		rows, err = listRegion(q.readStore(), q.b.spec.Model, q.region, res.Kind)
	} else {
		rows, err = list(q.readStore(), q.b.spec.Model, q.region, res.Kind, parentID(parent))
	}
	if err != nil {
		return nil, err
	}
	rows = q.current(res, rows)
	if q.b.spec.Model == "acm" {
		for i, r := range rows {
			// A damaged DNS record keeps its own request pending; the other
			// certificates are still listed.
			if validated, err := q.acmValidate(r); err == nil {
				rows[i] = validated
			}
		}
	}
	if q.isECSTaskDefinition() {
		return q.listECSRevisions(rows, parent, inputToken, outputToken, limitKey, limit)
	}
	prefix := dataText(q.input["ClusterNameFilter"])
	filtered := rows[:0]
	for _, r := range rows {
		if mskClusters && !strings.HasPrefix(r.Name, prefix) {
			continue
		}
		if q.b.spec.Model == "acm" && !acmListed(r.Document, q.input, q.now()) {
			continue
		}
		if appFlowProfileList && !appFlowProfileNamed(r.Name, q.input["connectorProfileNames"]) {
			continue
		}
		if q.op.Keep != nil && !q.op.Keep(q.input, r.Document) {
			continue
		}
		if connectFlows && !connectFlowTyped(r.Document, q.input["ContactFlowTypes"]) {
			continue
		}
		keep := true
		document := r.Document
		if r.Service == miModel && r.Kind == "datastore" {
			// The data store status is evaluated on the engine clock.
			document = ibClone(r.Document)
			miDatastoreStatus(document, q.now())
		}
		for member, stored := range q.op.Filters {
			if want, ok := q.input[member]; ok && fmt.Sprint(lookupPath(document, stored)) != fmt.Sprint(want) {
				keep = false
			}
		}
		if keep {
			filtered = append(filtered, r)
		}
	}
	var failures []any
	names, ok := q.input[q.op.Names].([]any)
	if name, single := q.input[q.op.Names].(string); single {
		// A string Names member (RDS DBSubnetGroupName) names one resource.
		names, ok = []any{name}, true
	}
	if ok {
		selected := []row{}
		for _, name := range names {
			identifier, _ := name.(string)
			var match *row
			for i := range filtered {
				if !res.IdentityOnly && filtered[i].Name == identifier || filtered[i].ARN == identifier || filtered[i].ID == identifier {
					match = &filtered[i]
				}
			}
			if match == nil && q.op.Failures != "" {
				if q.op.FailureItem == nil {
					failures = append(failures, identifier)
					continue
				}
				item := map[string]any{}
				for key, value := range q.op.FailureItem {
					if text, ok := value.(string); ok {
						value = strings.ReplaceAll(text, "$name", identifier)
					}
					item[key] = value
				}
				failures = append(failures, item)
				continue
			}
			if match == nil {
				// The code applies when the operation models an error named after
				// the resource (DataRepositoryAssociationNotFound).
				return nil, &fault{kind: "notfound", code: cmp.Or(res.Missing, res.Shape+"NotFound"), message: fmt.Sprintf("The %s %s does not exist.", res.Kind, identifier)}
			}
			selected = append(selected, *match)
		}
		filtered = selected
	}
	// EC2 and RDS filters narrow the resources that a request names: a named one
	// that does not match is left out, not reported as missing.
	filtered = slices.DeleteFunc(filtered, func(r row) bool { return !q.ec2Selects(r) || !q.rdsSelects(r.Document) })
	// A token is bound to the same filters and parent, not to the page size.
	clone := map[string]any{}
	for k, v := range q.input {
		if k != inputToken && k != limitKey {
			clone[k] = v
		}
	}
	scope := fingerprint(clone, "")
	start := int64(0)
	if text, ok := q.input[inputToken].(string); ok && text != "" {
		after, ok := pageAfter(text, q.op.Name, q.region, scope)
		if !ok {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
		start = after
	}
	position := func(r row) int64 { return r.Seq }
	if descending {
		position = func(r row) int64 { return math.MaxInt64 - r.Seq }
	}
	if start > 0 || descending || outputToken != "" && len(filtered) > limit {
		// Named resources keep the order of the request only when one page holds all.
		slices.SortStableFunc(filtered, func(a, b row) int { return cmp.Compare(position(a), position(b)) })
	}
	page := []row{}
	for _, r := range filtered {
		if position(r) > start {
			page = append(page, r)
		}
	}
	next := ""
	if outputToken != "" && len(page) > limit {
		page = page[:limit]
		next = pageToken(q.op.Name, q.region, scope, position(page[len(page)-1]))
	}
	out := q.listOutput(page, parent, outputToken, next)
	if q.op.HasMore != "" {
		out[q.op.HasMore] = next != ""
	}
	if q.op.Total != "" {
		out[q.op.Total] = int64(len(filtered))
	}
	if q.op.Failures != "" {
		enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
		if failures == nil {
			failures = []any{}
		}
		if value, ok := enc.project(q.b.model.shape(q.official.Output).Members[q.op.Failures].Shape, failures, 0); ok {
			out[q.op.Failures] = value
		}
	}
	return out, nil
}

func (q *request) listOutput(page []row, parent *row, outputToken, next string) map[string]any {
	res := q.resource()
	out := map[string]any{}
	shape := q.b.model.shape(q.official.Output)
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	for _, name := range shape.sortedMembers() {
		member := shape.Members[name]
		target := q.b.model.shape(member.Shape)
		if target.Type != "list" {
			continue
		}
		element := target.Member.Shape
		items := []any{}
		switch {
		case element == res.Shape || element == res.Summary || element == q.op.Element:
			for _, r := range page {
				document := q.responseDocument(res, r, element)
				if q.op.Answer != nil {
					document = q.op.Answer(q, r)
				}
				if value, ok := enc.project(element, document, 0); ok {
					items = append(items, value)
				}
			}
		case q.b.model.shape(element).Type == "string" && q.op.ListValue != "":
			for _, r := range page {
				if value, ok := r.Document[q.op.ListValue].(string); ok {
					items = append(items, value)
				}
			}
		default:
			continue
		}
		out[name] = items
	}
	if next != "" {
		out[outputToken] = next
	}
	return out
}

// responseDocument derives an output-only record including its stored tags.
func (q *request) responseDocument(res *Resource, r row, shapeName string) map[string]any {
	r = pcsEffective(r, q.now())
	doc := map[string]any{}
	for k, v := range r.Document {
		doc[k] = v
	}
	if res.ProjectResponse != nil {
		res.ProjectResponse(doc)
	}
	if q.b.spec.Model == "rds" {
		q.docdbView(res, r, doc)
	}
	if q.b.spec.Model == "lexv2-models" && res.Kind == "botLocale" {
		q.lexLocaleView(r, doc)
	}
	if q.b.spec.Model == "rds" {
		q.auroraView(res, r, doc)
	}
	if q.b.spec.Model == miModel && res.Kind == "datastore" {
		miDatastoreStatus(doc, q.now())
	}
	if q.b.spec.Model == erModel && res.Kind == "schemaMapping" {
		doc["hasWorkflows"] = q.erHasWorkflows(r)
	}
	if q.b.spec.Model == "redshift" && res.Kind == "cluster" {
		doc["ClusterStatus"] = redshiftClusterStatus(doc, q.now())
	}
	if q.b.spec.Model == "elasticbeanstalk" && res.Kind == "application" {
		doc["ConfigurationTemplates"] = q.beanstalkTemplateNames(r)
	}
	if q.b.spec.Model == "acm-pca" {
		doc["Status"] = pcaStatus(doc, q.now())
	}
	if q.b.spec.Model == "elasticache" {
		q.elastiCacheView(res.Kind, r, doc)
	}
	if q.b.spec.Model == "fsx" {
		q.fsxView(r, doc)
	}
	if q.b.spec.Model == "acm" {
		if _, has := doc["Status"]; has {
			if _, eligible := doc["RenewalEligibility"]; eligible {
				doc["RenewalEligibility"] = acmRenewalEligibility(doc, q.now())
			}
			doc["Status"] = acmStatus(doc, q.now())
			if doc["Status"] == "VALIDATION_TIMED_OUT" {
				doc["DomainValidationOptions"] = acmUnvalidated(doc["DomainValidationOptions"])
			}
		}
		if shapeName == "CertificateSummary" {
			acmSummarize(doc)
		}
	}
	if q.b.spec.Model == "apprunner" && res.Kind == "autoScalingConfiguration" {
		q.appRunnerAssociated(doc)
	}
	if q.b.spec.Model == "license-manager" && res.Kind == "licenseConfiguration" {
		q.lmDecorate(r.ARN, doc)
	}
	if q.b.spec.Model == "codeguruprofiler" && res.Kind == "profilingGroup" {
		q.cgpDecorate(r.ARN, doc)
	}
	if q.b.spec.Model == cloudHSMModel && res.Kind == "cluster" {
		q.cloudHSMView(r, doc)
	}
	if q.b.spec.Model == "pcs" && shapeName == "Cluster" {
		q.pcsEndpoints(r, doc)
	}
	if q.b.spec.Model == "mediaconvert" && res.Kind == "queue" {
		q.mediaConvertCounts(r.ARN, doc)
	}
	if q.b.spec.Model == dfModel && res.Kind == "upload" {
		doc["url"] = q.localURL(dfUploadPath + r.Parent + "/" + r.ID)
	}
	if q.b.spec.Model == mpModel && res.Kind == "channel" {
		q.mpChannelView(r, doc)
	}
	// ApplicationTag identifies an application group. The supported plain and
	// query groups expose their ordinary tags through the tag operations.
	if q.b.spec.Model == "resource-groups" && shapeName == "Group" {
		delete(doc, "ApplicationTag")
		return doc
	}
	if member := q.tagMember(shapeName); member != "" {
		doc[member] = q.renderTags(q.b.model.shape(shapeName).Members[member].Shape, r.Tags)
	}
	return doc
}

// output projects a resource onto the operation's official output shape.
func (q *request) output(r row, parent *row) map[string]any {
	if q.b.spec.Model == "resource-groups" && q.op.Name == "UpdateGroupQuery" {
		return groupQueryOutput(r)
	}
	out := map[string]any{}
	if q.official.Output == "" {
		return out
	}
	if _, has := q.b.model.shape(q.official.Output).Members["hasWorkflows"]; has && q.b.spec.Model == erModel && r.Kind == "schemaMapping" {
		// The official output is the resource shape itself: derive the flag
		// only for an output that carries it, so a write never fails after commit.
		document := map[string]any{}
		for k, v := range r.Document {
			document[k] = v
		}
		document["hasWorkflows"] = q.erHasWorkflows(r)
		r.Document = document
	}
	if q.b.spec.Model == "lexv2-models" && r.Kind == "botLocale" {
		// The locale operations answer with the locale description itself.
		document := maps.Clone(r.Document)
		q.lexLocaleView(r, document)
		r.Document = document
	}
	if q.b.spec.Model == mpModel && r.Kind == "channel" {
		// The channel operations answer with the channel itself.
		document := maps.Clone(r.Document)
		q.mpChannelView(r, document)
		r.Document = document
	}
	if q.b.spec.Model == "license-manager" && r.Kind == "licenseConfiguration" && q.official.Output == "GetLicenseConfigurationResponse" {
		// The official output is the resource shape itself.
		document := map[string]any{}
		for k, v := range r.Document {
			document[k] = v
		}
		q.lmDecorate(r.ARN, document)
		r.Document = document
	}
	res := q.b.spec.resource(r.Kind)
	members := r.Document
	if q.op.Answer != nil {
		members = q.op.Answer(q, r)
	}
	shape := q.b.model.shape(q.official.Output)
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// Only the output's own tags member carries the resource's tags; any other
	// tag-shaped member (for example stagingAreaTags) is a stored value.
	tagsMember := q.tagMember(q.official.Output)
	for _, name := range shape.sortedMembers() {
		member := shape.Members[name]
		if member.Location == "statusCode" {
			continue
		}
		var value any
		var ok bool
		switch {
		case member.Shape == res.Shape || member.Shape == res.Summary || member.Shape == q.op.Element:
			value, ok = enc.project(member.Shape, q.responseDocument(res, r, member.Shape), 0)
		case name == tagsMember:
			value, ok = enc.project(member.Shape, q.renderTags(member.Shape, r.Tags), 0)
		case q.b.model.EC2 && name == "Return":
			// "Returns true if the request succeeds; otherwise, it returns an error."
			value, ok = true, true
		default:
			if stored, present := members[name]; present {
				value, ok = enc.project(member.Shape, stored, 0)
			}
		}
		if ok {
			out[name] = value
		}
	}
	return out
}

func (m *Model) isTagShape(name string) bool {
	kind, _, _ := m.tagLike(name)
	return kind != ""
}

// identifiedARN is the ARN of the resource with an identifier whose prefix
// tells the kind (cluster-, backup-). Another identifier stays as it is and
// matches no resource.
func (q *request) identifiedARN(id string) string {
	for _, res := range q.b.spec.Resources {
		if parts := strings.SplitN(res.ID, ":", 3); len(parts) == 3 && res.Parent == "" && strings.HasPrefix(id, parts[2]) {
			return q.formatARN(res, id, id, nil)
		}
	}
	return id
}

func (q *request) tagged() (row, error) {
	arn, _ := q.input[q.op.Lookup].(string)
	if q.op.By == "id" {
		arn = q.identifiedARN(arn)
	}
	if q.b.spec.Model == "pcs" {
		return q.pcsTagged(arn)
	}
	if resource := q.b.spec.resource("domainIdentity"); q.b.spec.Model == "sesv2" && resource != nil {
		prefix := q.formatARN(resource, "", "", nil)
		if domain, ok := strings.CutPrefix(arn, prefix); ok && sesDomainName(domain) {
			if err := q.authorize(arn); err != nil {
				return row{}, err
			}
			return row{}, invalid("Local SES domain identities do not support tags.")
		}
	}
	found, err := findARN(q.e.store.db, q.b.spec.Model, arn)
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(arn); err != nil {
			return row{}, err
		}
		return row{}, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
	}
	if err != nil {
		return row{}, err
	}
	if err := q.authorize(found.ARN); err != nil {
		return row{}, err
	}
	if found.Region != q.b.spec.scope(found.Kind, q.region) {
		// Tagging stays inside the request's regional scope, like reads.
		return row{}, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
	}
	if q.b.spec.Model == "backup" && found.Kind == "recoveryPoint" {
		live, err := bkLive(found.Document, q.now())
		if err != nil {
			return row{}, err
		}
		if !live {
			return row{}, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
		}
	}
	if q.b.spec.Model == "fis" && fisRetired(found, q.now()) {
		return row{}, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
	}
	if q.b.spec.Model == "ecs" && !ecsVisible(found, q.now()) {
		return row{}, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
	}
	if res := q.b.spec.resource(found.Kind); res != nil && res.Gone != nil {
		if gone, err := res.Gone(q, q.e.store.db, found); err != nil {
			return row{}, err
		} else if gone {
			return row{}, &fault{kind: "notfound", message: "The resource " + arn + " does not exist."}
		}
	}
	return found, nil
}

// parentAlive rechecks inside the insert transaction that the parent read
// before authorization still exists, so a concurrent parent deletion
// cannot leave an orphaned child.
func parentAlive(tx *sql.Tx, parent *row) error {
	if parent == nil {
		return nil
	}
	if _, err := findARN(tx, parent.Service, parent.ARN); errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", message: "The parent resource " + parent.ARN + " no longer exists."}
	} else if err != nil {
		return err
	}
	return nil
}

// tagLimit is the per-resource tag limit: the simulator's 50, or the TagMap
// maximum of the official model for a service that serves it (Clean Rooms,
// Control Tower and Network Security Manager).
func (q *request) tagLimit() int {
	switch q.b.spec.Model {
	case crService:
		return crTagLimit
	case "controltower":
		return ctMaxTags
	case nsmModel:
		return nsmTagLimit
	}
	return maxTagsPerResource
}

func (q *request) tag() (map[string]any, error) {
	r, err := q.tagged()
	if err != nil {
		return nil, err
	}
	shape := q.b.model.shape(q.official.Input)
	for key := range q.input {
		if key == q.op.Lookup {
			continue
		}
		member := shape.Members[key]
		target := q.b.model.shape(member.Shape)
		switch {
		case q.op.Kind == Tag && q.b.model.isTagShape(member.Shape):
			for k, v := range q.tagsFrom(member.Shape, q.input[key]) {
				r.Tags[k] = v
			}
		case q.op.Kind == Untag && target.Type == "list" && q.b.model.shape(target.Member.Shape).Type == "string":
			for _, k := range q.input[key].([]any) {
				delete(r.Tags, k.(string))
			}
		default:
			return nil, &fault{kind: "unsupported", message: fmt.Sprintf("Member %s of %s is not supported by the simulator.", key, q.op.Name)}
		}
	}
	if len(r.Tags) > q.tagLimit() {
		return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", q.tagLimit())}
	}
	if err := q.retireOwnedPrivateRDS(r); err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if r.Service == "billingconductor" {
			q.expectConductorRow(r, r.Generation+1)
		}
		if r.Service == "wellarchitected" {
			if err := q.waWrites.workload(r, r.Generation+1); err != nil {
				return err
			}
		}
		return updateRow(tx, r)
	}); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) listTags() (map[string]any, error) {
	r, err := q.tagged()
	if err != nil {
		return nil, err
	}
	if q.b.spec.Model == "redshift" && q.op.Name == "DescribeTags" {
		return q.redshiftTaggedResources(r)
	}
	for key := range q.input {
		if key != q.op.Lookup {
			return nil, &fault{kind: "unsupported", message: fmt.Sprintf("Member %s of %s is not supported by the simulator.", key, q.op.Name)}
		}
	}
	out := map[string]any{}
	shape := q.b.model.shape(q.official.Output)
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	for _, name := range shape.sortedMembers() {
		member := shape.Members[name]
		if q.b.model.isTagShape(member.Shape) {
			if value, ok := enc.project(member.Shape, q.renderTags(member.Shape, r.Tags), 0); ok {
				out[name] = value
			}
		}
	}
	return out, nil
}

// storable reports whether a member is stored with the resource: a member
// of its official shape or one the specification keeps beside it.
func (res *Resource) storable(shape *Shape, member string) bool {
	_, ok := shape.Members[member]
	return ok || slices.Contains(res.Beside, member)
}

// checkToken refuses an operation whose supplied concurrency token differs
// from the stored one. It runs after authorization, and the generation
// guard of the following write keeps the comparison atomic.
func (q *request) checkToken(res *Resource, r row) error {
	supplied, ok := q.input[q.op.Token]
	if q.op.Token == "" || !ok {
		return nil
	}
	current := r.Document[res.Token]
	if a, isNumber := Number(supplied); isNumber {
		if b, stored := Number(current); stored && a == b {
			return nil
		}
	} else if text, isText := supplied.(string); isText && current == text {
		return nil
	}
	return &fault{kind: "stale", message: fmt.Sprintf("The %s %s does not match the current version of the %s; read it again before retrying.", q.op.Token, fmt.Sprint(supplied), res.Kind)}
}

// rotateToken gives a created or changed resource its next concurrency
// token: a fresh identifier, or the next value of a counter.
func (q *request) rotateToken(res *Resource, document map[string]any) {
	if res.Token == "" {
		return
	}
	if res.TokenID == "counter" {
		current, _ := Number(document[res.Token])
		document[res.Token] = int64(current) + 1
		return
	}
	generator := res.TokenID
	if generator == "" {
		generator = "uuid"
	}
	token := newID(generator, "")
	document[res.Token] = token
}

// arnMember matches the {member:Name} and {lower:Name} ARN placeholders,
// replaced by the request's string member Name (lowercased for lower).
var arnMember = regexp.MustCompile(`\{(member|lower):([A-Za-z0-9]+)\}`)
