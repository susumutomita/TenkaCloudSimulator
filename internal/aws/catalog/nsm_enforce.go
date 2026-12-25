package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// NetworkSecurityManagerSchema holds the web ACLs that the service made, each with
// the policies whose merged configuration it carries. Only these are ever
// deleted. CloudFormation reads it too.
const NetworkSecurityManagerSchema = `CREATE TABLE IF NOT EXISTS aws_nsm_web_acls(
 region TEXT NOT NULL, policies TEXT NOT NULL, arn TEXT NOT NULL, PRIMARY KEY(region, policies))`

// nsmSettings are the web ACL settings that the simulator's AWS WAF keeps, in
// the order in which differences are reported. Each takes a single value.
var nsmSettings = []string{"DefaultAction", "VisibilityConfig", "Description"}

// FirewallStage is an API Gateway REST API stage with the ARN of its web ACL.
type FirewallStage struct{ ARN, WebACL string }

// StageFirewalls reaches the stages of the team and their web ACLs inside the
// transaction that changes the policies, so both change together or not at all.
type StageFirewalls interface {
	// Schema lets a stage be deleted together with the association of a web ACL
	// that the service made. It is run after
	// NetworkSecurityManagerSchema.
	Schema() string
	Stages(ctx context.Context, tx *sql.Tx, region string) ([]FirewallStage, error)
	// Check says why AWS WAF would refuse the settings, or "".
	Check(region string, settings map[string]any) string
	// Settings returns nil for a web ACL that doesn't exist.
	Settings(ctx context.Context, tx *sql.Tx, region, acl string) (map[string]any, error)
	Create(ctx context.Context, tx *sql.Tx, region, name string, settings map[string]any) (acl, refused string, err error)
	// Update gives a web ACL the settings, if it exists and doesn't have them. With
	// whole it holds nothing else afterwards; otherwise its other members stay.
	Update(ctx context.Context, tx *sql.Tx, region, acl string, settings map[string]any, whole bool) (exists bool, err error)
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
	priority, _ := Number(content["priority"])
	for _, kind := range []string{"policy", "policySnapshot"} { // a version can be deployed at any time
		others, err := listRegion(tx, nsmModel, q.region, kind)
		if err != nil {
			return err
		}
		for _, other := range others {
			own := other.ARN == r.ARN || strings.HasPrefix(other.ARN, r.ARN+":")
			for _, version := range []string{"published", "draft"} {
				if used, ok := Number(lookupPath(other.Document, version+".priority")); ok && used == priority && !own {
					return &fault{kind: "conflict", message: "The policy " + other.ARN + " already has this priority."}
				}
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

// nsmSelected returns the indexes of the stages that a published scope holds.
func nsmSelected(scope map[string]any, stages []nsmStage) (selected []int) {
	scopes, _ := lookupPath(scope, "scopeConfiguration.resourceScopes").(map[string]any)
	selection, ok := scopes[nsmStageType].(map[string]any)
	if !ok {
		return nil
	}
	// The scope has exactly one of includeAll, include and exclude.
	named := map[any]bool{}
	for _, member := range []string{"include", "exclude"} {
		arns, _ := lookupPath(selection, member+".explicitArns").([]any)
		for _, arn := range arns {
			named[arn] = true
		}
	}
	for i := range stages {
		if selection["includeAll"] == true || named[stages[i].ARN] == (selection["exclude"] == nil) {
			selected = append(selected, i)
		}
	}
	return selected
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

// nsmReach is what the deployments that hold a stage ask of it. Stages with the
// same deployments share one, because an evaluation runs every second.
type nsmReach struct {
	covers []nsmCover     // the highest priority first
	key    string         // the ARNs of the covers
	want   map[string]any // the merged settings
}

type nsmStage struct {
	FirewallStage
	*nsmReach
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

// nsmEvaluation is one evaluation of a Region. It runs every second and holds the
// only connection to the database, so it reads nothing twice.
type nsmEvaluation struct {
	*request
	tx        *sql.Tx
	firewalls StageFirewalls
	contents  map[string]map[string]any // what is published, by ARN
	owned     map[string]string         // the web ACLs of the service, by nsmStage.key
	needed    map[string]bool           // the keys of all stages, and of the web ACLs that stay
	corrected map[string]bool           // web ACLs that were updated already
}

func (v *nsmEvaluation) content(arn string) (map[string]any, error) {
	if content, read := v.contents[arn]; read {
		return content, nil
	}
	content, err := v.nsmContentOf(v.tx, arn)
	if err == nil {
		v.contents[arn] = content
	}
	return content, err
}

func (v *nsmEvaluation) policy(arn string) (*nsmPolicy, error) {
	content, err := v.content(arn)
	if err != nil {
		return nil, err
	}
	configuration, _ := content["policyConfiguration"].(map[string]any)
	p := &nsmPolicy{arn: arn, remediate: configuration["remediationEnabled"] == true, settings: map[string]any{},
		resolution: dataText(lookupPath(configuration, "wafConfig.existingCustomerWebACLResolution"))}
	p.priority, _ = Number(content["priority"])
	for _, ref := range nsmRefs(content) {
		used, err := v.content(ref)
		if err != nil {
			return nil, err
		}
		rules := []string{ref}
		if used["configuration"] == nil {
			rules = nsmRefs(used) // of a template
		}
		for _, arn := range rules {
			rule, err := v.content(arn)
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
	v := &nsmEvaluation{request: q, tx: tx, firewalls: firewalls, contents: map[string]map[string]any{}, owned: owned, needed: map[string]bool{}, corrected: map[string]bool{}}
	stages, err := v.cover()
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for i := range stages {
		if err := v.correct(&stages[i]); err != nil {
			return nil, err
		}
		used[stages[i].WebACL] = true
	}
	for key, acl := range v.owned {
		if used[acl] {
			continue
		}
		if err := firewalls.Delete(q.ctx, tx, q.region, acl); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM aws_nsm_web_acls WHERE region=? AND policies=?", q.region, key); err != nil {
			return nil, err
		}
	}
	settings := map[string]map[string]any{}
	for i, s := range stages {
		if s.WebACL == "" || len(s.covers) == 0 {
			continue
		}
		if settings[s.WebACL] == nil {
			if settings[s.WebACL], err = firewalls.Settings(q.ctx, tx, q.region, s.WebACL); err != nil {
				return nil, err
			}
		}
		stages[i].settings = settings[s.WebACL]
	}
	return stages, nil
}

// cover lists the stages of the Region with the policies that reach them.
func (v *nsmEvaluation) cover() ([]nsmStage, error) {
	deployments, err := list(v.tx, nsmModel, v.region, "deployment", "")
	if err != nil {
		return nil, err
	}
	found, err := v.firewalls.Stages(v.ctx, v.tx, v.region)
	if err != nil {
		return nil, err
	}
	stages := make([]nsmStage, len(found))
	for i := range found {
		stages[i].FirewallStage = found[i]
	}
	policies := map[string]*nsmPolicy{}
	asked := make([][]string, len(deployments)) // the policies of each deployment
	held := make([][]byte, len(stages))         // 1 for each deployment that holds the stage
	for i := range held {
		held[i] = make([]byte, len(deployments))
	}
	for n, d := range deployments {
		content := nsmPublished(d)
		if content == nil {
			continue
		}
		scope, err := v.content(nsmRefs(content, "associatedScopeList")[0])
		if err != nil {
			return nil, err
		}
		for _, i := range nsmSelected(scope, stages) {
			held[i][n] = 1
		}
		asked[n] = nsmRefs(content, "associatedPolicyList")
		for _, arn := range asked[n] {
			if policies[arn] == nil {
				if policies[arn], err = v.policy(arn); err != nil {
					return nil, err
				}
			}
		}
	}
	shared := map[string]*nsmReach{}
	for i := range stages {
		reach := shared[string(held[i])]
		if reach == nil {
			reach = &nsmReach{}
			for n, holds := range held[i] {
				if holds == 1 {
					for _, arn := range asked[n] {
						reach.cover(policies[arn], deployments[n].ARN)
					}
				}
			}
			reach.merge()
			shared[string(held[i])] = reach
		}
		stages[i].nsmReach = reach
		v.needed[reach.key] = true
		// Another stage must not turn a web ACL that stays here into its own.
		if made := v.made(stages[i].WebACL); stages[i].keeps(made) {
			v.needed[made] = true
		}
	}
	return stages, nil
}

// made returns the policies that the service made a web ACL for, or nothing for
// one of the customer.
func (v *nsmEvaluation) made(acl string) string {
	for key, own := range v.owned {
		if own == acl {
			return key
		}
	}
	return ""
}

func (r *nsmReach) lead() int {
	return slices.IndexFunc(r.covers, func(c nsmCover) bool { return c.remediate })
}

// keeps reports whether a stage that no policy may correct stays with the web ACL
// that the service made for the given policies: none of them may be gone.
func (r *nsmReach) keeps(made string) bool {
	return r.lead() < 0 && (made == r.key || !slices.ContainsFunc(strings.Fields(made), func(former string) bool {
		return !slices.ContainsFunc(r.covers, func(c nsmCover) bool { return c.arn == former })
	}))
}

func (r *nsmReach) cover(policy *nsmPolicy, deployment string) {
	for i := range r.covers {
		if r.covers[i].nsmPolicy == policy {
			r.covers[i].deployments = append(r.covers[i].deployments, deployment)
			return
		}
	}
	r.covers = append(r.covers, nsmCover{policy, []any{deployment}})
}

// merge puts the covers in the order of their priority and merges their settings.
func (r *nsmReach) merge() {
	slices.SortFunc(r.covers, func(a, b nsmCover) int {
		return cmp.Or(cmp.Compare(a.priority, b.priority), cmp.Compare(a.arn, b.arn))
	})
	var arns []string
	for _, cover := range r.covers {
		arns = append(arns, cover.arn)
	}
	r.key, r.want = strings.Join(arns, " "), nsmMerge(r.covers)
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

// correct gives a stage the web ACL that its policies want, as far as they allow
// it.
func (v *nsmEvaluation) correct(s *nsmStage) (err error) {
	made, lead := v.made(s.WebACL), s.lead()
	customers := s.WebACL != "" && made == ""
	acl := s.WebACL
	switch {
	case lead < 0:
		// No policy here may correct anything. The service still takes back a web ACL
		// that it made for a policy which is gone.
		if !s.keeps(made) {
			acl = ""
		}
	case customers && s.covers[lead].resolution == "NO_REMEDIATION":
	case customers && s.covers[lead].resolution == "RETROFIT":
		// Stages can share a web ACL. The first one decides, so that two
		// configurations don't replace each other for ever.
		_, err = v.update(acl, s.want, false)
	default:
		acl, s.issue, err = v.own(s, made)
	}
	if err != nil || acl == s.WebACL {
		return err
	}
	s.WebACL = acl
	return v.firewalls.Associate(v.ctx, v.tx, v.region, s.ARN, acl)
}

// update brings a web ACL up to date once in an evaluation.
func (v *nsmEvaluation) update(acl string, want map[string]any, whole bool) (exists bool, err error) {
	if v.corrected[acl] {
		return true, nil
	}
	v.corrected[acl] = true
	return v.firewalls.Update(v.ctx, v.tx, v.region, acl, want, whole)
}

// own returns the web ACL that the service keeps for the policies of a stage,
// with their merged settings and nothing else. When there can't be one, it
// returns the reason with the web ACL that the stage has then.
func (v *nsmEvaluation) own(s *nsmStage, made string) (string, map[string]any, error) {
	for _, name := range []string{"DefaultAction", "VisibilityConfig"} {
		if s.want[name] == nil {
			left := s.WebACL
			if made != "" {
				left = "" // its settings are not those of the policies
			}
			return left, map[string]any{"issueType": "INCOMPLETE_CONFIGURATION", "message": "The merged policies set no " + name + ", which the web ACL of the service needs.",
				"correctiveAction": "Add a published CONFIGURATION rule with " + name + " to a policy of the deployment."}, nil
		}
	}
	if acl := v.owned[s.key]; acl != "" {
		if exists, err := v.update(acl, s.want, true); exists || err != nil {
			return acl, nil, err
		}
		delete(v.owned, s.key) // somebody deleted the web ACL
	}
	if made != "" && !v.needed[made] {
		// The web ACL of the former policies becomes that of the new ones, so that
		// the limit of web ACLs can't leave the stage without one.
		if _, err := v.tx.Exec("UPDATE OR REPLACE aws_nsm_web_acls SET policies=? WHERE region=? AND policies=?", s.key, v.region, made); err != nil {
			return "", nil, err
		}
		delete(v.owned, made)
		v.owned[s.key] = s.WebACL
		_, err := v.update(s.WebACL, s.want, true)
		return s.WebACL, nil, err
	}
	acl, refused, err := v.firewalls.Create(v.ctx, v.tx, v.region, "NetworkSecurityManager-"+newID("uuid", ""), s.want)
	if err != nil {
		return "", nil, err
	}
	if refused != "" {
		// Another web ACL is better than none.
		return s.WebACL, map[string]any{"issueType": "WEB_ACL_REFUSED", "message": "AWS WAF refused the new web ACL: " + refused,
			"correctiveAction": "Delete web ACLs that are not needed."}, nil
	}
	if _, err := v.tx.Exec("INSERT OR REPLACE INTO aws_nsm_web_acls VALUES(?,?,?)", v.region, s.key, acl); err != nil {
		return "", nil, err
	}
	v.owned[s.key], v.corrected[acl] = acl, true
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

// nsmStatus compares a stage with a merged configuration.
func (q *request) nsmStatus(s nsmStage, want map[string]any, deployment string) map[string]any {
	now := q.now().Format(time.RFC3339Nano)
	out := map[string]any{"synchronizationStatus": "IN_SYNC", "accountId": q.e.cfg.Account, "resourceArn": s.ARN, "resourceType": nsmStageType, "updatedAt": now, "evaluatedAt": now}
	if deployment != "" {
		out["deploymentArn"] = deployment
	}
	var reason map[string]any
	if s.WebACL == "" {
		reason = map[string]any{"missingFirewall": "AWS::WAFv2::WebACL"}
	} else if wrong := nsmDifferences(s.settings, want); len(wrong) > 0 {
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
		covers, want := s.covers, s.want
		if deployment != "" {
			covers = slices.DeleteFunc(slices.Clone(covers), func(c nsmCover) bool { return !slices.Contains(c.deployments, any(deployment)) })
			want = nsmMerge(covers)
		}
		if len(covers) == 0 {
			continue
		}
		view := q.nsmStatus(s, want, deployment)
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
	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			failure := ""
			if err := e.EvaluateNetworkSecurityManager(ctx); err != nil && ctx.Err() == nil {
				failure = err.Error()
			}
			if failure != "" && failure != last { // not the same one every second
				log.Printf("AWS Network Security Manager could not evaluate its deployments: %s", failure)
			}
			last = failure
		}
	}
}

// EvaluateNetworkSecurityManager runs one evaluation in every Region that has a
// deployment or a web ACL of the service. A failed one is due at the next turn.
func (e *Engine) EvaluateNetworkSecurityManager(ctx context.Context) error {
	regions, err := e.nsmRegions(ctx)
	failures := []error{err}
	for _, region := range regions {
		q := &request{e: e, ctx: ctx, region: region}
		if err := q.commit(func(tx *sql.Tx) error {
			_, err := q.nsmEvaluate(tx)
			return err
		}); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", region, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) nsmRegions(ctx context.Context) ([]string, error) {
	rows, err := e.store.db.QueryContext(ctx, `SELECT region FROM aws_catalog_resources WHERE service=? AND kind='deployment'
		UNION SELECT region FROM aws_nsm_web_acls`, nsmModel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var regions []string
	for rows.Next() {
		var region string
		if err := rows.Scan(&region); err != nil {
			return nil, err
		}
		regions = append(regions, region)
	}
	return regions, rows.Err()
}
