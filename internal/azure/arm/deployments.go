package arm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

const (
	maxTemplateBytes   = 1 << 20
	maxDeploymentsKept = 50
	maxDeploymentName  = 64
	// The state before the deployment, its outputs and its errors each have a
	// share of the stored record, so a deployment that started can be saved.
	maxDeploymentState   = 256 << 10
	maxDeploymentOutputs = 128 << 10
	maxDeploymentBytes   = 640 << 10
	maxFailureText       = 1 << 10
	deploymentsNamespace = "Microsoft.Resources"
)

// deployments serves resource group deployments of templates. A template
// creates resources only through the create operations of the other providers.
var deployments = &Provider{
	Namespace: deploymentsNamespace, Model: "Microsoft.Resources.deployments", APIVersion: "2026-06-01", Title: "Template deployments", Issues: catalogIssue,
	Handlers: []Handler{
		{Operation: "Deployments_CreateOrUpdate", Action: "Microsoft.Resources/deployments/write", MaxBody: maxTemplateBytes, Serve: deploy},
		{Operation: "Deployments_Validate", Action: "Microsoft.Resources/deployments/validate/action", MaxBody: maxTemplateBytes, Serve: validateDeployment},
		{Operation: "Deployments_WhatIf", Action: "Microsoft.Resources/deployments/whatIf/action", MaxBody: maxTemplateBytes, Serve: whatIf},
		{Operation: "Deployments_Get", Action: "Microsoft.Resources/deployments/read", Serve: getDeployment},
		{Operation: "Deployments_CheckExistence", Action: "Microsoft.Resources/deployments/read", Serve: checkDeployment},
		{Operation: "Deployments_ListByResourceGroup", Action: "Microsoft.Resources/deployments/read", Query: []string{"$filter", "$top"}, Serve: listDeployments},
		{Operation: "Deployments_Delete", Action: "Microsoft.Resources/deployments/delete", Serve: deleteDeployment},
		{Operation: "Deployments_ExportTemplate", Action: "Microsoft.Resources/deployments/exportTemplate/action", Serve: exportTemplate},
		{Operation: "Deployments_CalculateTemplateHash", Action: "Microsoft.Resources/calculateTemplateHash/action", MaxBody: maxTemplateBytes, Serve: calculateTemplateHash},
		{Operation: "DeploymentOperations_List", Action: "Microsoft.Resources/deployments/operations/read", Query: []string{"$top"}, Serve: listDeploymentOperations},
		{Operation: "DeploymentOperations_Get", Action: "Microsoft.Resources/deployments/operations/read", Serve: getDeploymentOperation},
	},
	Protocol: []Protocol{{Path: "/subscriptions/{subscriptionId}/resourcegroups/{resourceGroupName}/providers/Microsoft.Resources/deployments/{deploymentName}/operationStatuses/{operationId}", Like: "Deployments_Get", Serve: deploymentStatus}},
	Bounds: []string{
		"Resource group scope and incremental mode only; complete mode, templateLink, parametersLink, onErrorDeployment, debugSetting and every other scope are refused.",
		"A template deploys only the resource types of this catalog, each at its reviewed api-version. Nested deployments, deployment scripts and other types are refused by name before anything is deployed.",
		"At most 1 MiB, 100 resources, 256 parameters, 256 variables, 64 outputs and 24,576 characters for each expression.",
		"Everything that is known before the deployment shares 100,000 evaluation steps, 4 MiB of text and 5 seconds, and a template that needs more is refused before anything is written. Each resource body that uses reference(), and the outputs, then have 20,000 steps, 1 MiB and 5 seconds of their own.",
		"reference() is accepted in the properties of a resource and in outputs. Errors name members and types but never repeat a computed value.",
		"Resources are written one at a time in dependency order. When one fails, the resources written before it stay, those that depend on it are not attempted, and independent ones continue.",
		"Values of secure parameters and outputs are never stored or returned. Key Vault references and list* functions are refused.",
		"The newest 50 deployments of each resource group are kept, and 8 MiB of their history in total; the oldest are deleted first. Deleting a deployment does not delete its resources.",
	},
}

var (
	deploymentTemplates  = recordKind{name: "deployment template", history: "deployments", keep: maxDeploymentsKept, limit: maxTemplateBytes}
	deploymentOperations = recordKind{name: "deployment operations", history: "deployments", keep: maxDeploymentsKept, limit: maxDeploymentBytes}
	deploymentRecords    = recordKind{name: "deployment", history: "deployments", keep: maxDeploymentsKept, limit: maxDeploymentBytes, parts: []recordKind{deploymentTemplates, deploymentOperations}}
)

// active holds the deployments that this process is running.
type active struct {
	lock sync.Mutex
	keys map[string]bool
}

func (a *active) enter(key string) bool {
	a.lock.Lock()
	defer a.lock.Unlock()
	if a.keys[key] {
		return false
	}
	if a.keys == nil {
		a.keys = map[string]bool{}
	}
	a.keys[key] = true
	return true
}

func (a *active) leave(key string) {
	a.lock.Lock()
	defer a.lock.Unlock()
	delete(a.keys, key)
}

// snapshot returns the running deployments. It must be taken before their
// records are read, because a deployment stores its result before it leaves.
func (a *active) snapshot() map[string]bool {
	a.lock.Lock()
	defer a.lock.Unlock()
	return maps.Clone(a.keys)
}

// deploymentID is the ID of the deployment that the request path names.
func (q *request) deploymentID(group map[string]any) string {
	return text(group, "id") + "/providers/Microsoft.Resources/deployments/" + q.values["deploymentName"]
}

func (q *request) deploymentKey() string {
	return strings.ToLower(q.groupKey() + "/providers/Microsoft.Resources/deployments/" + q.values["deploymentName"])
}

// groupDocument reads the resource group of the request path.
func (q *request) groupDocument(db querier) (map[string]any, error) {
	group, err := find(db, q.groupKey())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail(404, "ResourceGroupNotFound", "Resource group '%s' could not be found.", q.group)
	}
	return group.Document, err
}

// newDeployment evaluates the request's template up to the point where the
// first resource would be written. The evaluation ends with ctx.
func newDeployment(ctx context.Context, q *request) (*deployment, error) {
	name := q.values["deploymentName"]
	if len(name) > maxDeploymentName {
		return nil, fail(400, "DeploymentNameLengthLimitExceeded", "The deployment name '%s' exceeds the limit of %d characters.", name, maxDeploymentName)
	}
	if strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._()") != "" {
		return nil, fail(400, "DeploymentNameInvalidCharacters", "The deployment name '%s' has invalid characters. Only letters, digits, '-', '.', '_', '(' and ')' are allowed.", name)
	}
	if err := supported(q.body, "", "properties", "tags"); err != nil {
		return nil, err
	}
	properties, _ := q.body["properties"].(map[string]any)
	if err := supported(properties, "properties.", "template", "parameters", "mode", "validationLevel", "whatIfSettings"); err != nil {
		return nil, err
	}
	d := &deployment{q: q, ctx: ctx, name: name, budget: expression.NewBudget(ctx, evaluationTime, templateSteps, templateText), parsed: map[string]*expression.Node{}}
	d.mode, _ = properties["mode"].(string)
	d.level, _ = properties["validationLevel"].(string)
	if d.mode != "Incremental" {
		return nil, fail(400, "InvalidRequestContent", "Deployment mode '%s' is not supported by the simulator; only Incremental never deletes resources.", d.mode)
	}
	var ok bool
	if d.template, ok = properties["template"].(map[string]any); !ok {
		return nil, invalidContent("the deployment needs an inline template object.")
	}
	var raw struct {
		Properties struct {
			Template json.RawMessage `json:"template"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(q.raw, &raw); err != nil {
		return nil, invalidContent("the deployment needs an inline template object.")
	}
	_, d.hash = templateHash(raw.Properties.Template)
	var err error
	if d.group, err = q.groupDocument(q.e.store.db); err != nil {
		return nil, err
	}
	supplied, _ := properties["parameters"].(map[string]any)
	if err := d.load(supplied); err != nil {
		return nil, err
	}
	if err := d.expand(); err != nil {
		return nil, err
	}
	return d, d.declareOutputs()
}

// supported refuses official members that the simulator does not honour.
func supported(object map[string]any, at string, names ...string) error {
	for _, name := range sortedKeys(object) {
		if !equalsAny(name, names...) {
			return fail(400, "InvalidRequestContent", "Member '%s%s' is not supported by the simulator.", at, name)
		}
	}
	return nil
}

// templateHash returns the minified template and its hash. As in the
// official example, both ignore case. Azure does not publish its hash.
func templateHash(raw []byte) (string, string) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return "", ""
	}
	minified := strings.ToUpper(compact.String())
	sum := sha256.Sum256([]byte(minified))
	return minified, strconv.FormatUint(binary.BigEndian.Uint64(sum[:]), 10)
}

func calculateTemplateHash(q *request) (int, any, error) {
	minified, hash := templateHash(q.raw)
	return 200, map[string]any{"minifiedTemplate": minified, "templateHash": hash}, nil
}

// outcome is the result of writing one resource.
type outcome struct {
	planned  *planned
	status   int
	started  time.Time
	finished time.Time
	before   map[string]any // the document that was replaced
	stored   row
	failure  *armError
}

// run writes the resources in order. Without tx each resource commits by
// itself, as in a deployment. With tx nothing remains once it is rolled back,
// and waiting returns the resources whose bodies can be settled next.
func (d *deployment) run(tx *sql.Tx) (out []outcome, waiting []*planned, err error) {
	blocked, postponed := map[int]bool{}, map[int]bool{}
	for _, i := range d.order {
		if err := d.ctx.Err(); err != nil {
			return out, nil, err
		}
		p := d.resources[i]
		if p.skipped || p.existing {
			continue
		}
		for _, before := range p.after {
			blocked[i], postponed[i] = blocked[i] || blocked[before], postponed[i] || postponed[before]
		}
		if blocked[i] {
			continue
		}
		if postponed[i] = postponed[i] || tx != nil && !p.settled(); postponed[i] {
			waiting = append(waiting, p)
			continue
		}
		o := outcome{planned: p, started: d.q.e.cfg.Now()}
		if !p.settled() {
			if err := d.settle(p); err != nil {
				return out, nil, err
			}
		}
		err := d.write(tx, p, &o)
		o.finished = d.q.e.cfg.Now()
		if err != nil && !errors.As(err, &o.failure) {
			return out, nil, err
		}
		if blocked[i] = err != nil; blocked[i] {
			o.failure = o.failure.guarded(p).brief()
			if tx == nil {
				o.failure.info = nil // too long for the record
			}
		}
		out = append(out, o)
	}
	return out, waiting, nil
}

// write sends one resource through the create operation of its provider, so
// a template can do nothing that a direct request cannot.
func (d *deployment) write(tx *sql.Tx, p *planned, o *outcome) error {
	if p.fault != nil {
		return p.fault
	}
	b := p.bound
	values := map[string]string{b.sub: d.q.e.cfg.Subscription, b.group: text(d.group, "name")}
	for i, name := range b.names {
		values[name] = p.names[i]
	}
	q := &request{e: d.q.e, b: b, r: d.q.r.WithContext(d.ctx), subject: d.q.subject, values: values, params: map[string]any{}, now: d.q.now, policies: d.judging}
	if err := q.path(); err != nil {
		return err
	}
	if err := q.e.authorize(q); err != nil {
		return err
	}
	err := q.decode(p.data)
	if err != nil {
		return err
	}
	if tx == nil {
		o.status, _, err = q.put()
		return err
	}
	return savepoint(tx, func() error {
		if before, err := find(tx, p.key()); err == nil {
			o.before = before.Document
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if o.status, _, err = q.putIn(tx); err != nil {
			return err
		}
		o.stored, err = find(tx, p.key())
		return err
	})
}

// savepoint undoes the writes of f inside tx when it fails.
func savepoint(tx *sql.Tx, f func() error) error {
	if _, err := tx.Exec("SAVEPOINT resource"); err != nil {
		return err
	}
	if err := f(); err != nil {
		if _, failure := tx.Exec("ROLLBACK TO resource"); failure != nil {
			return failure
		}
		if _, failure := tx.Exec("RELEASE resource"); failure != nil {
			return failure
		}
		return err
	}
	_, err := tx.Exec("RELEASE resource")
	return err
}

// rehearse finds what a deployment would write. Each round writes the
// resources whose bodies are settled and rolls them back. The bodies that
// refer to them are evaluated between the rounds, when the connection is free.
// What they read is forgotten at the end, because a deployment reads anew.
func (d *deployment) rehearse() ([]outcome, error) {
	d.judging = newPolicyLoader(d.ctx, d.q.e, nil)
	d.judging.budget = expression.NewBudget(d.ctx, policyRehearsalTime, policyRehearsalSteps, policyRehearsalText)
	defer func() {
		d.rehearsed, d.pending, d.judging = nil, nil, nil
		for _, p := range d.resources {
			if len(p.late) > 0 {
				p.data, p.fault = nil, nil
			}
		}
	}()
	for {
		outcomes, waiting, err := d.attempt()
		if err != nil || len(waiting) == 0 {
			return outcomes, err
		}
		written := map[*planned]row{}
		for _, o := range outcomes {
			if o.failure == nil {
				written[o.planned] = o.stored
			}
		}
		// A body sees what the deployment writes before it, and nothing that
		// it writes later. The first body that waits never has to wait again.
		d.rehearsed, d.pending = map[string]row{}, map[string]bool{}
		for _, i := range d.order {
			p := d.resources[i]
			if stored, ok := written[p]; ok {
				d.rehearsed[stored.Key] = stored
			}
			if !slices.Contains(waiting, p) {
				continue
			}
			if !p.settled() {
				if err := d.settle(p); errors.Is(err, errPending) {
					break
				} else if err != nil {
					return nil, err
				}
			}
			d.pending[p.key()] = true
		}
	}
}

// attempt writes the settled resources in a transaction that is always rolled
// back.
func (d *deployment) attempt() ([]outcome, []*planned, error) {
	tx, err := d.q.e.store.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	return d.run(tx)
}

// policies refuses a deployment before it starts when a policy would deny one
// of its resources.
func (d *deployment) policies() error {
	assignments, err := assignmentRecords.all(d.q.e.store.db)
	if err != nil || len(assignments) == 0 {
		return err
	}
	outcomes, err := d.rehearse()
	if err != nil {
		return err
	}
	var denied []*armError
	for _, failure := range failures(outcomes) {
		if failure.code == policyDenied {
			denied = append(denied, failure)
		}
	}
	if len(denied) == 0 {
		return nil
	}
	out := fail(400, "InvalidTemplateDeployment", "The template deployment failed because of policy violation. Please see details for more information.")
	out.details = denied
	return out
}

// guarded is the error of a resource as responses and records show it. The
// text of a provider can repeat the request, so it is left out when the
// resource uses a secure parameter.
func (e *armError) guarded(p *planned) *armError {
	out := *e
	if p.secret && p.fault == nil {
		out.info, out.details = nil, nil
		if e.code != policyDenied { // which names only the resource and the policies
			out.message = "The provider refused the resource '" + p.id + "'. It uses a secure parameter, so the simulator leaves out the message."
		}
	}
	return &out
}

// brief shortens an error for a record, because it can quote the request.
func (e *armError) brief() *armError {
	out := *e
	out.message = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, out.message)
	if len(out.message) > maxFailureText {
		out.message = strings.ToValidUTF8(out.message[:maxFailureText], "") + "..."
	}
	return &out
}

// failures collects the errors of the resources that could not be written.
func failures(outcomes []outcome) []*armError {
	var out []*armError
	for _, o := range outcomes {
		if o.failure != nil {
			out = append(out, o.failure)
		}
	}
	return out
}

// properties is the state of the deployment that responses show.
func (d *deployment) properties(state string, started time.Time, correlation string) map[string]any {
	providers, dependencies := map[string]map[string]any{}, []any{}
	describe := func(p *planned) map[string]any {
		return map[string]any{"id": p.id, "resourceType": p.bound.rt.full, "resourceName": p.name}
	}
	for _, p := range d.resources {
		if p.skipped || p.existing {
			continue
		}
		namespace := p.bound.provider.spec.Namespace
		if providers[namespace] == nil {
			providers[namespace] = map[string]any{}
		}
		providers[namespace][p.bound.rt.spec.Name] = true
		if len(p.after) > 0 {
			entry := describe(p)
			before := []any{}
			for _, i := range p.after {
				before = append(before, describe(d.resources[i]))
			}
			entry["dependsOn"] = before
			dependencies = append(dependencies, entry)
		}
	}
	namespaces := []any{}
	for _, namespace := range sortedKeys(providers) {
		types := []any{}
		for _, name := range sortedKeys(providers[namespace]) {
			types = append(types, map[string]any{"resourceType": name})
		}
		namespaces = append(namespaces, map[string]any{"namespace": namespace, "resourceTypes": types})
	}
	parameters := map[string]any{}
	for _, p := range d.parameters {
		parameters[p.name] = p.output()
	}
	now := d.q.e.cfg.Now().UTC()
	out := map[string]any{"provisioningState": state, "correlationId": correlation, "timestamp": now.Format(time.RFC3339Nano), "duration": isoDuration(now.Sub(started)),
		"mode": d.mode, "parameters": parameters, "templateHash": d.hash, "providers": namespaces, "dependencies": dependencies}
	return out
}

func (d *deployment) document(properties map[string]any) map[string]any {
	out := map[string]any{"id": d.q.deploymentID(d.group), "name": d.name, "type": "Microsoft.Resources/deployments", "properties": properties}
	if tags, ok := d.q.body["tags"]; ok {
		out["tags"] = tags
	}
	return out
}

// save stores the deployment while its resource group exists. It stores every
// part each time, because newer history may have displaced the first version.
func (d *deployment) save(document map[string]any, operations []any) error {
	tx, err := d.q.e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := d.q.groupDocument(tx); err != nil {
		return err
	}
	key, scope := d.q.deploymentKey(), d.q.groupKey()
	if err := deploymentRecords.save(tx, key, scope, document); err != nil {
		return err
	}
	if err := deploymentTemplates.save(tx, key, scope, d.public); err != nil {
		return err
	}
	if err := deploymentOperations.save(tx, key, scope, map[string]any{"value": operations}); err != nil {
		return err
	}
	return tx.Commit()
}

func deploy(q *request) (int, any, error) {
	key := q.deploymentKey()
	if !q.e.active.enter(key) {
		return 0, nil, fail(409, "DeploymentActive", "The deployment with resource id '%s' cannot be saved, because this would overwrite an existing deployment which is still active. Please see https://aka.ms/arm-deploy for usage details.", key)
	}
	defer q.e.active.leave(key)
	// As in Azure, a deployment continues when its client leaves.
	d, err := newDeployment(context.WithoutCancel(q.r.Context()), q)
	if err != nil {
		return 0, nil, err
	}
	if err := d.policies(); err != nil {
		return 0, nil, err
	}
	started, correlation := q.e.cfg.Now().UTC(), newUUID()
	first := d.document(d.properties("Running", started, correlation))
	if data, err := compact(first); err != nil || len(data) > maxDeploymentState {
		return 0, nil, fail(400, "InvalidRequestContent", "The parameters and dependencies of the deployment exceed the simulator's %d KiB limit.", maxDeploymentState>>10)
	}
	if err := d.save(first, []any{}); err != nil {
		return 0, nil, err
	}
	outcomes, _, err := d.run(nil)
	id := q.deploymentID(d.group)
	operations := []any{}
	for _, o := range outcomes {
		operations = append(operations, operation(id, o))
	}
	details := failures(outcomes)
	state, outputs := "Succeeded", d.results
	if err == nil && len(details) == 0 {
		var failure *armError
		began := q.e.cfg.Now()
		if outputs == nil {
			d.late()
			outputs, err = d.settledOutputs()
		}
		if errors.As(err, &failure) {
			failure = failure.brief()
			details, err = []*armError{fail(400, "DeploymentOutputEvaluationFailed", "Unable to evaluate template outputs. Please see the error details. %s", failure.message)}, nil
			details[0].details = []*armError{failure}
		}
		if len(outputs) > 0 || len(details) > 0 {
			o := outcome{started: began, finished: q.e.cfg.Now(), status: 200}
			if len(details) > 0 {
				o.failure = details[0]
			}
			operations = append(operations, operation(id, o))
		}
	}
	internal := err
	if internal != nil {
		details = append(details, fail(500, "InternalServerError", "The simulator could not store the state of the deployment."))
	}
	if len(details) > 0 {
		state = "Failed"
	}
	properties := d.properties(state, started, correlation)
	if len(details) > 0 {
		properties["error"] = deploymentFailed(details).body()
	} else {
		if len(outputs) > 0 {
			properties["outputs"] = outputs
		}
		resources := []any{}
		for _, o := range outcomes {
			resources = append(resources, map[string]any{"id": o.planned.id})
		}
		properties["outputResources"] = resources
	}
	document := d.document(properties)
	if err := d.save(document, operations); err != nil {
		return 0, nil, err
	}
	if internal != nil {
		return 0, nil, internal
	}
	// Clients read the outcome of a long-running operation at this address,
	// so a failed deployment surfaces its error there.
	q.headers = map[string]string{"Azure-AsyncOperation": q.external(id+"/operationStatuses/"+correlation, q.b.provider.spec.APIVersion), "Retry-After": "0"}
	return 201, document, nil
}

func deploymentFailed(details []*armError) *armError {
	out := fail(409, "DeploymentFailed", "At least one resource deployment operation failed. Please list deployment operations for details. Please see https://aka.ms/arm-deployment-operations for usage details.")
	out.details = details
	return out
}

// operation is the entry of one step of a deployment.
func operation(deployment string, o outcome) map[string]any {
	id := strings.ToUpper(strings.ReplaceAll(newUUID(), "-", "")[:16])
	state, status := "Succeeded", o.status
	properties := map[string]any{"provisioningOperation": "EvaluateDeploymentOutput", "timestamp": o.finished.UTC().Format(time.RFC3339Nano), "duration": isoDuration(o.finished.Sub(o.started))}
	if o.planned != nil {
		properties["provisioningOperation"] = "Create"
		properties["targetResource"] = map[string]any{"id": o.planned.id, "resourceType": o.planned.bound.rt.full, "resourceName": o.planned.name}
	}
	if o.failure != nil {
		state, status = "Failed", o.failure.status
		properties["statusMessage"] = map[string]any{"status": "Failed", "error": o.failure.body()}
	}
	properties["provisioningState"], properties["statusCode"] = state, strings.ReplaceAll(http.StatusText(status), " ", "")
	return map[string]any{"id": deployment + "/operations/" + id, "operationId": id, "properties": properties}
}

func validateDeployment(q *request) (int, any, error) {
	d, err := newDeployment(q.r.Context(), q)
	if err != nil {
		return 0, nil, err
	}
	if d.level != "Template" {
		outcomes, err := d.rehearse()
		if err != nil {
			return 0, nil, err
		}
		if details := failures(outcomes); len(details) > 0 {
			return 0, nil, d.refused(details...)
		}
	}
	properties := d.properties("Succeeded", q.e.cfg.Now(), newUUID())
	validated := []any{}
	for _, p := range d.resources {
		if !p.skipped && !p.existing {
			validated = append(validated, map[string]any{"id": p.id})
		}
	}
	properties["validatedResources"] = validated
	return 200, d.document(properties), nil
}

// deployment reads the stored deployment of the request path.
func (q *request) deployment() (record, error) {
	running := q.e.active.snapshot()
	r, err := deploymentRecords.find(q.e.store.db, q.deploymentKey())
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := q.groupDocument(q.e.store.db); err != nil {
			return record{}, err
		}
		return record{}, fail(404, "DeploymentNotFound", "Deployment '%s' could not be found.", q.values["deploymentName"])
	} else if err != nil {
		return record{}, err
	}
	interrupted(r, running)
	return r, nil
}

// interrupted corrects the state of a deployment that the simulator stopped
// running, for example at a restart.
func interrupted(r record, running map[string]bool) {
	properties, _ := r.Document["properties"].(map[string]any)
	if properties["provisioningState"] == "Running" && !running[r.Key] {
		properties["provisioningState"] = "Failed"
		properties["error"] = fail(500, "InternalServerError", "The simulator stopped before the deployment finished. The resources written before remain.").body()
	}
}

func getDeployment(q *request) (int, any, error) {
	r, err := q.deployment()
	return 200, r.Document, err
}

func checkDeployment(q *request) (int, any, error) {
	_, err := q.deployment()
	var missing *armError
	if errors.As(err, &missing) && missing.status == 404 {
		return 404, nil, nil
	}
	return 204, nil, err
}

func listDeployments(q *request) (int, any, error) {
	if _, err := q.groupDocument(q.e.store.db); err != nil {
		return 0, nil, err
	}
	filter, _ := q.params["$filter"].(string)
	state := ""
	if filter != "" {
		var ok bool
		if state, ok = strings.CutPrefix(filter, "provisioningState eq '"); ok {
			state, ok = strings.CutSuffix(state, "'")
		}
		if !ok || state == "" {
			return 0, nil, fail(400, "InvalidFilterInQueryString", "The $filter must have the form: provisioningState eq '{state}'.")
		}
	}
	running := q.e.active.snapshot()
	return q.page(deploymentRecords, q.groupKey(), func(r record) bool {
		interrupted(r, running)
		return state == "" || strings.EqualFold(text(r.Document, "properties.provisioningState"), state)
	}, func(r record) any { return r.Document })
}

func deleteDeployment(q *request) (int, any, error) {
	key := q.deploymentKey()
	if !q.e.active.enter(key) {
		return 0, nil, fail(409, "DeploymentActiveAndUneditable", "The deployment '%s' is still active and cannot be deleted.", q.values["deploymentName"])
	}
	defer q.e.active.leave(key)
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	if _, err := q.groupDocument(tx); err != nil {
		return 0, nil, err
	}
	if _, err := deploymentRecords.remove(tx, key); err != nil {
		return 0, nil, err
	}
	return 204, nil, tx.Commit()
}

func exportTemplate(q *request) (int, any, error) {
	if _, err := q.deployment(); err != nil {
		return 0, nil, err
	}
	r, err := deploymentTemplates.find(q.e.store.db, q.deploymentKey())
	return 200, map[string]any{"template": r.Document}, err
}

func (q *request) operations() ([]any, error) {
	if _, err := q.deployment(); err != nil {
		return nil, err
	}
	r, err := deploymentOperations.find(q.e.store.db, q.deploymentKey())
	list, _ := r.Document["value"].([]any)
	return list, err
}

func listDeploymentOperations(q *request) (int, any, error) {
	list, err := q.operations()
	if err != nil {
		return 0, nil, err
	}
	if top, ok := q.params["$top"].(int64); ok {
		if top < 1 {
			return 0, nil, fail(400, "InvalidQueryParameterValue", "Query parameter '$top' must be positive.")
		}
		list = list[:min(int(top), len(list))]
	}
	return 200, map[string]any{"value": list}, nil
}

func getDeploymentOperation(q *request) (int, any, error) {
	list, err := q.operations()
	if err != nil {
		return 0, nil, err
	}
	for _, item := range list {
		if entry, _ := item.(map[string]any); strings.EqualFold(text(entry, "operationId"), q.values["operationId"]) {
			return 200, entry, nil
		}
	}
	return 0, nil, fail(404, "DeploymentOperationNotFound", "Deployment operation '%s' could not be found.", q.values["operationId"])
}

// deploymentStatus answers the address that a deployment's create response
// names in Azure-AsyncOperation. It is part of the documented protocol for
// long-running operations, not of the specification's operations.
func deploymentStatus(q *request) (int, any, error) {
	r, err := q.deployment()
	if err != nil {
		return 0, nil, err
	}
	if !strings.EqualFold(text(r.Document, "properties.correlationId"), q.values["operationId"]) {
		return 0, nil, fail(404, "NotFound", "The deployment has no such operation status.")
	}
	out := map[string]any{"status": text(r.Document, "properties.provisioningState")}
	if failure, ok := lookup(r.Document, "properties.error"); ok {
		out["error"] = failure
	}
	return 200, out, nil
}
