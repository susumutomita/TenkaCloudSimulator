package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// nsmSchema holds the web ACLs that the service made, each with the policies
// whose merged configuration it carries. Only these are ever deleted.
const nsmSchema = `CREATE TABLE IF NOT EXISTS aws_nsm_web_acls(
 region TEXT NOT NULL, policies TEXT NOT NULL, arn TEXT NOT NULL, PRIMARY KEY(region, policies))`

// nsmSettings are the web ACL settings that the simulator's AWS WAF keeps, in
// the order in which differences are reported. Each takes a single value.
var nsmSettings = []string{"DefaultAction", "VisibilityConfig", "Description"}

// FirewallStage is an API Gateway REST API stage with the ARN of its web ACL.
type FirewallStage struct{ ARN, WebACL string }

// StageFirewalls reaches the stages of the team and their web ACLs inside the
// transaction that changes the policies, so both change together or not at all.
type StageFirewalls interface {
	Stages(ctx context.Context, tx *sql.Tx, region string) ([]FirewallStage, error)
	// Check says why AWS WAF would refuse the settings, or "".
	Check(region string, settings map[string]any) string
	// Settings returns nil for a web ACL that doesn't exist.
	Settings(ctx context.Context, tx *sql.Tx, region, acl string) (map[string]any, error)
	Create(ctx context.Context, tx *sql.Tx, region, name string, settings map[string]any) (acl, refused string, err error)
	Update(ctx context.Context, tx *sql.Tx, region, acl string, settings map[string]any) error
	// Associate takes the web ACL away when acl is "".
	Associate(ctx context.Context, tx *sql.Tx, region, stage, acl string) error
	Delete(ctx context.Context, tx *sql.Tx, region, acl string) error
}

// nsmCheck validates a description. What can't be enforced here is refused when
// it is published; a draft may hold it, because a draft has no effect.
func (q *request) nsmCheck(tx *sql.Tx, r row, content map[string]any, publish bool) error {
	seen := map[string]bool{}
	for _, member := range nsmLists {
		refs, _ := content[member].([]any)
		for _, item := range refs {
			for name, arn := range item.(map[string]any) {
				ref, err := q.nsmParse(dataText(arn))
				if err != nil {
					return err
				}
				if ref.kind+"Arn" != name || seen[ref.base] {
					return invalid("%s refers to %s, which is of another kind or listed twice.", member, ref.arn)
				}
				seen[ref.base] = true
				if used, err := q.nsmContentOf(tx, ref.arn); err != nil {
					return err
				} else if used == nil {
					return invalid("%s does not exist or is not published.", ref.arn)
				}
			}
		}
	}
	switch r.Kind {
	case "rule":
		return q.nsmCheckRule(content, publish)
	case "template":
		if publish && content["firewallType"] != "WAF" {
			return nsmOnlyWAF()
		}
	case "policy":
		return q.nsmCheckPolicy(tx, r, content, publish)
	case "scope":
		return q.nsmCheckScope(content, publish)
	}
	return nil
}

func nsmOnlyWAF() error {
	return invalid("Only the firewall type WAF can be published: the simulator has nothing that enforces another one. isPublished false keeps a draft.")
}

func (q *request) nsmCheckRule(content map[string]any, publish bool) error {
	if !publish {
		return nil
	}
	if content["firewallType"] != "WAF" {
		return nsmOnlyWAF()
	}
	if content["ruleType"] != "CONFIGURATION" {
		return invalid("Only CONFIGURATION rules can be published: the simulator's AWS WAF has no rule groups. isPublished false keeps a draft.")
	}
	settings, _ := content["configuration"].(map[string]any)
	if len(settings) != 1 {
		return invalid("configuration must hold exactly one web ACL setting.")
	}
	for name := range settings {
		if !slices.Contains(nsmSettings, name) {
			return invalid("The simulator's AWS WAF can't apply %s. Only %s can be published; isPublished false keeps a draft.", name, strings.Join(nsmSettings, ", "))
		}
	}
	if q.e.cfg.StageFirewalls != nil {
		if refused := q.e.cfg.StageFirewalls.Check(q.region, settings); refused != "" {
			return invalid("The simulator's AWS WAF refuses the configuration: %s", refused)
		}
	}
	return nil
}

func (q *request) nsmCheckPolicy(tx *sql.Tx, r row, content map[string]any, publish bool) error {
	others, err := list(tx, nsmModel, q.region, "policy", "")
	if err != nil {
		return err
	}
	priority, _ := Number(content["priority"])
	for _, other := range others {
		for _, version := range []string{"published", "draft"} {
			used, ok := Number(lookupPath(other.Document, version+".priority"))
			if ok && used == priority && other.ARN != r.ARN {
				return &fault{kind: "conflict", message: "The policy " + other.ARN + " already has this priority."}
			}
		}
	}
	refs, templates := nsmRefs(content), 0
	for _, arn := range refs {
		if ref, _ := q.nsmParse(arn); ref.kind == "template" {
			templates++
		}
	}
	configuration, _ := content["policyConfiguration"].(map[string]any)
	switch {
	case !publish:
		return nil
	case content["firewallType"] != "WAF":
		return nsmOnlyWAF()
	case len(refs) == 0 || templates > nsmTemplates:
		return invalid("An AWS WAF policy has 1 to 100 templates or rules, at most %d of them templates.", nsmTemplates)
	case configuration["resourcesCleanUp"] != true:
		return invalid("policyConfiguration.resourcesCleanUp must be true.")
	case configuration["wafConfig"] == nil || configuration["igwFirewallConfig"] != nil:
		return invalid("policyConfiguration of an AWS WAF policy needs wafConfig and no igwFirewallConfig.")
	}
	return nil
}

func (q *request) nsmCheckScope(content map[string]any, publish bool) error {
	configuration, _ := content["scopeConfiguration"].(map[string]any)
	if configuration["accountFilter"] != nil {
		// Whether a scope has one is fixed when it is made, so not even a draft may.
		return invalid("scopeConfiguration.accountFilter is for organization administrators. The simulator has a single account, whose scopes must omit it.")
	}
	if !publish {
		return nil
	}
	if content["specializedScopeType"] != nil {
		return invalid("A scope with specializedScopeType can't be published: the simulator has no automated internet firewall.")
	}
	stage := "arn:aws:apigateway:" + q.region + "::/restapis/"
	scopes, _ := configuration["resourceScopes"].(map[string]any)
	for name, value := range scopes {
		if name != nsmStageType {
			return invalid("Only resources of the type %s can be in a published scope: the simulator's AWS WAF protects no %s.", nsmStageType, name)
		}
		selection, _ := value.(map[string]any)
		if len(selection) != 1 || selection["includeAll"] == false {
			return invalid("%s needs exactly one of includeAll true, include and exclude.", name)
		}
		for _, value := range selection {
			set, ok := value.(map[string]any)
			if !ok {
				continue // includeAll
			}
			if set["expression"] != nil {
				return invalid("A published scope selects stages by explicitArns: the stages of the simulator have no tags that an expression could match.")
			}
			arns, _ := set["explicitArns"].([]any)
			if len(arns) == 0 {
				return invalid("include and exclude need explicitArns.")
			}
			for _, arn := range arns {
				if text := dataText(arn); !strings.HasPrefix(text, stage) || !strings.Contains(text, "/stages/") {
					return invalid("%s is not the ARN of a REST API stage in this Region.", text)
				}
			}
		}
	}
	return nil
}

// nsmSelects reports whether a published scope holds the stage.
func nsmSelects(scope map[string]any, stage string) bool {
	scopes, _ := lookupPath(scope, "scopeConfiguration.resourceScopes").(map[string]any)
	selection, ok := scopes[nsmStageType].(map[string]any)
	if !ok {
		return false
	}
	named := func(member string) bool {
		arns, _ := lookupPath(selection, member+".explicitArns").([]any)
		return slices.Contains(arns, any(stage))
	}
	return selection["includeAll"] == true || named("include") || selection["exclude"] != nil && !named("exclude")
}

// nsmContentOf returns what is published under an ARN, with or without a
// version, or nil when there is nothing.
func (q *request) nsmContentOf(db querier, arn string) (map[string]any, error) {
	r, err := findARN(db, nsmModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return nsmPublished(r), err
}

// nsmPolicy is a policy in force: its rules' settings and how it corrects.
type nsmPolicy struct {
	arn        string
	priority   float64
	remediate  bool
	resolution string
	settings   map[string]any
}

// nsmCover is a policy that reaches a stage, and the deployments through which.
type nsmCover struct {
	*nsmPolicy
	deployments []any
}

type nsmStage struct {
	FirewallStage
	covers   []nsmCover     // the highest priority first
	settings map[string]any // of the web ACL that the stage has now
	issue    map[string]any // why remediation could not give it one
}

// nsmMerge gives every setting the value of the highest-priority policy that
// has it, which is the documented strategy of all nsmSettings.
func nsmMerge(covers []nsmCover) map[string]any {
	out := map[string]any{}
	for _, cover := range covers {
		for name, value := range cover.settings {
			if _, set := out[name]; !set {
				out[name] = value
			}
		}
	}
	return out
}

func (q *request) nsmPolicyInForce(db querier, arn string) (*nsmPolicy, error) {
	content, err := q.nsmContentOf(db, arn)
	if err != nil {
		return nil, err
	}
	configuration, _ := content["policyConfiguration"].(map[string]any)
	p := &nsmPolicy{arn: arn, remediate: configuration["remediationEnabled"] == true, settings: map[string]any{},
		resolution: dataText(lookupPath(configuration, "wafConfig.existingCustomerWebACLResolution"))}
	p.priority, _ = Number(content["priority"])
	rules := []string{}
	for _, ref := range nsmRefs(content) {
		used, err := q.nsmContentOf(db, ref)
		if err != nil {
			return nil, err
		}
		if used["configuration"] == nil {
			rules = append(rules, nsmRefs(used)...) // of a template
		} else {
			rules = append(rules, ref)
		}
	}
	for _, ref := range rules {
		rule, err := q.nsmContentOf(db, ref)
		if err != nil {
			return nil, err
		}
		settings, _ := rule["configuration"].(map[string]any)
		for name, value := range settings {
			if _, set := p.settings[name]; !set {
				p.settings[name] = value
			}
		}
	}
	return p, nil
}

// nsmEvaluate finds what every published deployment of the Region asks of each
// stage, corrects the stages whose policies want that, and removes the web ACLs
// that no policy needs any more. It returns the state after the correction.
func (q *request) nsmEvaluate(tx *sql.Tx) ([]nsmStage, error) {
	firewalls := q.e.cfg.StageFirewalls
	if firewalls == nil {
		return nil, nil
	}
	owned, err := q.nsmOwned(tx)
	if err != nil {
		return nil, err
	}
	deployments, err := list(tx, nsmModel, q.region, "deployment", "")
	if err != nil {
		return nil, err
	}
	found, err := firewalls.Stages(q.ctx, tx, q.region)
	if err != nil {
		return nil, err
	}
	stages := make([]nsmStage, len(found))
	for i := range found {
		stages[i].FirewallStage = found[i]
	}
	policies := map[string]*nsmPolicy{}
	for _, d := range deployments {
		content := nsmPublished(d)
		if content == nil {
			continue
		}
		scope, err := q.nsmContentOf(tx, nsmRefs(content, "associatedScopeList")[0])
		if err != nil {
			return nil, err
		}
		for _, arn := range nsmRefs(content, "associatedPolicyList") {
			if policies[arn] == nil {
				if policies[arn], err = q.nsmPolicyInForce(tx, arn); err != nil {
					return nil, err
				}
			}
			for i := range stages {
				if nsmSelects(scope, stages[i].ARN) {
					stages[i].cover(policies[arn], d.ARN)
				}
			}
		}
	}
	used, retrofitted := map[string]bool{}, map[string]bool{}
	for i := range stages {
		slices.SortFunc(stages[i].covers, func(a, b nsmCover) int {
			return cmp.Or(cmp.Compare(a.priority, b.priority), cmp.Compare(a.arn, b.arn))
		})
		if err := q.nsmCorrect(tx, &stages[i], owned, retrofitted); err != nil {
			return nil, err
		}
		used[stages[i].WebACL] = true
	}
	for policies, acl := range owned {
		if used[acl] {
			continue
		}
		if err := firewalls.Delete(q.ctx, tx, q.region, acl); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM aws_nsm_web_acls WHERE region=? AND policies=?", q.region, policies); err != nil {
			return nil, err
		}
	}
	return stages, nil
}

func (s *nsmStage) cover(policy *nsmPolicy, deployment string) {
	for i := range s.covers {
		if s.covers[i].nsmPolicy == policy {
			s.covers[i].deployments = append(s.covers[i].deployments, deployment)
			return
		}
	}
	s.covers = append(s.covers, nsmCover{policy, []any{deployment}})
}

func (q *request) nsmOwned(tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.Query("SELECT policies, arn FROM aws_nsm_web_acls WHERE region=?", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owned := map[string]string{}
	for rows.Next() {
		var policies, acl string
		if err := rows.Scan(&policies, &acl); err != nil {
			return nil, err
		}
		owned[policies] = acl
	}
	return owned, rows.Err()
}

// nsmCorrect brings the web ACL of a stage in line with its policies, as far as
// they allow it, and reads the settings that the stage has afterwards.
func (q *request) nsmCorrect(tx *sql.Tx, s *nsmStage, owned map[string]string, retrofitted map[string]bool) error {
	firewalls := q.e.cfg.StageFirewalls
	made := s.WebACL != "" && slices.Contains(slices.Collect(maps.Values(owned)), s.WebACL)
	customers := s.WebACL != "" && !made
	lead := slices.IndexFunc(s.covers, func(c nsmCover) bool { return c.remediate })
	want, acl := nsmMerge(s.covers), s.WebACL
	switch {
	case len(s.covers) == 0:
		if made {
			acl = "" // the stage has left every scope
		}
	case lead < 0, customers && s.covers[lead].resolution == "NO_REMEDIATION":
	case customers && s.covers[lead].resolution == "RETROFIT":
		// Stages can share a web ACL. The first one decides, so that two
		// configurations don't replace each other for ever.
		if !retrofitted[acl] {
			retrofitted[acl] = true
			if err := q.nsmApply(tx, acl, want); err != nil {
				return err
			}
		}
	default:
		own, issue, err := q.nsmOwnACL(tx, s.covers, want, owned)
		if err != nil {
			return err
		}
		s.issue = issue
		if own != "" || made {
			acl = own
		}
	}
	if acl != s.WebACL {
		if err := firewalls.Associate(q.ctx, tx, q.region, s.ARN, acl); err != nil {
			return err
		}
		s.WebACL = acl
	}
	if acl == "" {
		return nil
	}
	var err error
	s.settings, err = firewalls.Settings(q.ctx, tx, q.region, acl)
	return err
}

// nsmApply writes only a real difference, because a write changes the lock
// token that the owner of the web ACL holds.
func (q *request) nsmApply(tx *sql.Tx, acl string, want map[string]any) error {
	have, err := q.e.cfg.StageFirewalls.Settings(q.ctx, tx, q.region, acl)
	if err != nil || len(nsmDifferences(have, want)) == 0 {
		return err
	}
	return q.e.cfg.StageFirewalls.Update(q.ctx, tx, q.region, acl, want)
}

// nsmOwnACL returns the web ACL that the service keeps for a set of policies,
// up to date, or the issue that prevents one.
func (q *request) nsmOwnACL(tx *sql.Tx, covers []nsmCover, want map[string]any, owned map[string]string) (string, map[string]any, error) {
	var arns []string
	for _, cover := range covers {
		arns = append(arns, cover.arn)
	}
	policies := strings.Join(arns, " ")
	if acl := owned[policies]; acl != "" {
		have, err := q.e.cfg.StageFirewalls.Settings(q.ctx, tx, q.region, acl)
		if err != nil {
			return "", nil, err
		}
		if have != nil {
			return acl, nil, q.nsmApply(tx, acl, want)
		}
		delete(owned, policies) // somebody deleted the web ACL
	}
	for _, name := range []string{"DefaultAction", "VisibilityConfig"} {
		if want[name] == nil {
			return "", map[string]any{"issueType": "INCOMPLETE_CONFIGURATION", "message": "The merged policies set no " + name + ", which a new web ACL needs.",
				"correctiveAction": "Add a published CONFIGURATION rule with " + name + " to a policy of the deployment."}, nil
		}
	}
	sum := sha256.Sum256([]byte(policies))
	acl, refused, err := q.e.cfg.StageFirewalls.Create(q.ctx, tx, q.region, "NetworkSecurityManager-"+hex.EncodeToString(sum[:12]), want)
	if err != nil {
		return "", nil, err
	}
	if refused != "" {
		return "", map[string]any{"issueType": "WEB_ACL_REFUSED", "message": "AWS WAF refused the new web ACL: " + refused,
			"correctiveAction": "Delete web ACLs that are not needed."}, nil
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO aws_nsm_web_acls VALUES(?,?,?)", q.region, policies, acl); err != nil {
		return "", nil, err
	}
	owned[policies] = acl
	return acl, nil, nil
}

// nsmDifferences lists the wanted settings that a web ACL doesn't have. What no
// rule sets isn't evaluated, as documented.
func nsmDifferences(have, want map[string]any) []any {
	out := []any{}
	for _, name := range nsmSettings {
		expected, _ := json.Marshal(want[name])
		actual, _ := json.Marshal(have[name])
		if want[name] != nil && string(expected) != string(actual) {
			out = append(out, map[string]any{"configurationName": name, "expectedValue": string(expected), "actualValue": string(actual)})
		}
	}
	return out
}

// nsmStages runs the evaluation for an operation that reports its result.
func (q *request) nsmStages(check func(*sql.Tx) error) (stages []nsmStage, err error) {
	err = q.commit(func(tx *sql.Tx) (err error) {
		if err = check(tx); err == nil {
			stages, err = q.nsmEvaluate(tx)
		}
		return err
	})
	return stages, err
}

// nsmStatus compares a stage with the merged configuration of the given covers.
func (q *request) nsmStatus(s nsmStage, covers []nsmCover, deployment string) map[string]any {
	now := q.now().Format(time.RFC3339Nano)
	out := map[string]any{"synchronizationStatus": "IN_SYNC", "accountId": q.e.cfg.Account, "resourceArn": s.ARN, "resourceType": nsmStageType, "updatedAt": now, "evaluatedAt": now}
	if deployment != "" {
		out["deploymentArn"] = deployment
	}
	var reason map[string]any
	if s.WebACL == "" {
		reason = map[string]any{"missingFirewall": "AWS::WAFv2::WebACL"}
	} else if wrong := nsmDifferences(s.settings, nsmMerge(covers)); len(wrong) > 0 {
		reason = map[string]any{"invalidFirewall": map[string]any{"incorrectSingleValueConfigurations": wrong}}
	}
	if reason != nil {
		out["synchronizationStatus"], out["outOfSyncReasons"] = "OUT_OF_SYNC", map[string]any{"reasons": map[string]any{"WAF": reason}}
	}
	if s.issue != nil {
		out["remediationIssues"] = map[string]any{"issues": map[string]any{"WAF": s.issue}}
	}
	return out
}

func (q *request) nsmStatuses(stages []nsmStage, deployment string) (map[string]any, error) {
	items := []nsmItem{}
	for i, s := range stages {
		covers := slices.DeleteFunc(slices.Clone(s.covers), func(c nsmCover) bool { return deployment != "" && !slices.Contains(c.deployments, any(deployment)) })
		if len(covers) == 0 {
			continue
		}
		view := q.nsmStatus(s, covers, deployment)
		if wanted, sent := q.input["synchronizationStatus"]; !sent || wanted == view["synchronizationStatus"] {
			items = append(items, nsmItem{int64(i) + 1, view})
		}
	}
	return q.nsmItems("resourceSynchronizationStatuses", items)
}

func nsmListStatuses(q *request) (map[string]any, error) {
	ref, err := q.nsmResource("deploymentIdentifier", "deployment")
	if err != nil {
		return nil, err
	}
	stages, err := q.nsmStages(func(tx *sql.Tx) error {
		_, err := nsmFind(tx, ref.arn)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.nsmStatuses(stages, ref.arn)
}

func nsmListAggregateStatuses(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	stages, err := q.nsmStages(func(*sql.Tx) error { return nil })
	if err != nil {
		return nil, err
	}
	return q.nsmStatuses(stages, "")
}

func nsmListEntityCoverages(q *request) (map[string]any, error) {
	ref, err := q.nsmIdentifier("entityArn", "policy")
	if err != nil {
		return nil, err
	}
	stages, err := q.nsmStages(func(tx *sql.Tx) error {
		_, err := nsmFind(tx, ref.arn)
		return err
	})
	if err != nil {
		return nil, err
	}
	if owner, sent := q.input["resourceOwnerAccountId"]; sent && owner != q.e.cfg.Account {
		stages = nil
	}
	return q.nsmCoverages(stages, func(s nsmStage, c nsmCover) bool {
		return c.arn == ref.arn || ref.qualifier == "" && strings.HasPrefix(c.arn, ref.base+":")
	})
}

func nsmListResourceCoverages(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if kind, sent := q.input["entityType"]; sent && kind != "Policy" {
		return nil, invalid("The only supported entityType is Policy.")
	}
	stages, err := q.nsmStages(func(*sql.Tx) error { return nil })
	if err != nil {
		return nil, err
	}
	return q.nsmCoverages(stages, func(s nsmStage, _ nsmCover) bool { return s.ARN == q.input["resourceArn"] })
}

func (q *request) nsmCoverages(stages []nsmStage, keep func(nsmStage, nsmCover) bool) (map[string]any, error) {
	items := []nsmItem{}
	at := int64(0)
	for _, s := range stages {
		for _, c := range s.covers {
			at++
			if keep(s, c) {
				items = append(items, nsmItem{at, map[string]any{"resourceArn": s.ARN, "resourceType": nsmStageType, "resourceOwnerAccountId": q.e.cfg.Account,
					"entityType": "Policy", "entityArn": c.arn, "firewallType": "WAF", "coverageStatus": "IN_EFFECT", "deploymentArns": c.deployments, "updatedAt": q.now().Format(time.RFC3339Nano)}})
			}
		}
	}
	return q.nsmItems("resourceCoverages", items)
}

// nsmDeploymentView adds which resource types the policies of a deployment
// protect, with a warning for a policy that protects none.
func (q *request) nsmDeploymentView(db querier, view map[string]any) error {
	policies, types, warnings := []any{}, []any{}, []any{}
	for _, arn := range nsmRefs(view, "associatedScopeList") {
		scope, err := q.nsmContentOf(db, arn)
		if err != nil {
			return err
		}
		scopes, _ := lookupPath(scope, "scopeConfiguration.resourceScopes").(map[string]any)
		if scopes[nsmStageType] != nil {
			types = append(types, nsmStageType)
		}
	}
	for _, arn := range nsmRefs(view, "associatedPolicyList") {
		policies = append(policies, arn)
		if len(types) == 0 {
			warnings = append(warnings, map[string]any{"code": "NO_APPLICABLE_RESOURCES", "policyArn": arn, "message": "The scope selects no resource type that the policy protects."})
		}
	}
	view["deploymentCoverage"] = []any{map[string]any{"firewallType": "WAF", "policyArns": policies, "inScopeResourceTypes": types}}
	view["warnings"] = warnings
	return nil
}

// RunNetworkSecurityManager evaluates the published deployments until ctx ends,
// so that a stage made or changed after a deployment is protected too.
func (e *Engine) RunNetworkSecurityManager(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.EvaluateNetworkSecurityManager(ctx)
		}
	}
}

// EvaluateNetworkSecurityManager runs one evaluation in every Region that has a
// deployment or a web ACL of the service. A failed one is due at the next turn.
func (e *Engine) EvaluateNetworkSecurityManager(ctx context.Context) {
	rows, err := e.store.db.QueryContext(ctx, `SELECT region FROM aws_catalog_resources WHERE service=? AND kind='deployment'
		UNION SELECT region FROM aws_nsm_web_acls`, nsmModel)
	if err != nil {
		return
	}
	var regions []string
	for rows.Next() {
		var region string
		if rows.Scan(&region) == nil {
			regions = append(regions, region)
		}
	}
	rows.Close()
	for _, region := range regions {
		q := &request{e: e, ctx: ctx, region: region}
		_ = q.commit(func(tx *sql.Tx) error {
			_, err := q.nsmEvaluate(tx)
			return err
		})
	}
}
