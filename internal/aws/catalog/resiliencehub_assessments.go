package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Assessments of AWS Resilience Hub. AWS does not publish how its assessment
// turns a configuration into recovery times, so an assessment here applies the
// simulator's own rules, all of them in this file, to the topology template of
// a published version and to the resiliency policy of its application. It
// reads no AWS resource. What the template does not show counts as absent, and
// what no rule covers is reported as not assessed, never as met. Every text a
// result carries starts with rhProvenance.
const (
	rhProvenance = "Simulator rule, not an AWS estimate: "
	rhRulePrefix = "tenkacloud-simulator:"
	// The simulator's assumptions about recovery, in seconds.
	rhRebuildSeconds = 3600  // to rebuild or restore one resource
	rhBackupSeconds  = 86400 // between two backups of a backup plan
	rhNoRecovery     = math.MaxInt64

	rhBackupPlan  = "AWS::Backup::BackupPlan"
	rhAssessments = 200
)

// rhTypes are the resource types the rules cover: whether the service runs in
// several Availability Zones whatever its configuration, as its documentation
// states, and whether a lost resource loses data.
var rhTypes = map[string]struct{ zones, data bool }{
	"AWS::DynamoDB::Table":  {zones: true, data: true},
	"AWS::EC2::Instance":    {},
	"AWS::EC2::Volume":      {data: true},
	"AWS::Lambda::Function": {zones: true},
	"AWS::RDS::DBInstance":  {data: true},
	"AWS::S3::Bucket":       {zones: true, data: true},
}

// rhStatuses orders the compliance states: the status of a whole is the last
// one any of its parts has.
var rhStatuses = []string{"MissingPolicy", "PolicyMet", "NotApplicable", "PolicyBreached"}

type rhLogical struct {
	Identifier          string `json:"identifier"`
	LogicalStackName    string `json:"logicalStackName"`
	ResourceGroupName   string `json:"resourceGroupName"`
	TerraformSourceName string `json:"terraformSourceName"`
	EKSSourceName       string `json:"eksSourceName"`
}

type rhNode struct {
	ID   rhLogical `json:"logicalResourceId"`
	Type string    `json:"type"`
	Name string    `json:"name"`
}

func (n rhNode) String() string { return rhShort(n.Name) + " (" + rhShort(n.Type) + ")" }

// rhTopology is what the rules read of a template rhTemplateCheck accepted.
type rhTopology struct {
	Resources  []rhNode `json:"resources"`
	Components []struct {
		Name    string   `json:"name"`
		Members []string `json:"resourceNames"`
	} `json:"appComponents"`
	Excluded struct {
		IDs []rhLogical `json:"logicalResourceIds"`
	} `json:"excludedResources"`
}

// rhShort keeps a name of the template within the texts of a result, which
// the model bounds at 500 characters.
func rhShort(text string) string {
	if runes := []rune(text); len(runes) > 80 {
		return string(runes[:80]) + "..."
	}
	return text
}

// rhEstimate is the recovery time or data loss one rule counts, and why.
type rhEstimate struct {
	seconds      int64
	rule, reason string
}

// rhOutlook is what the rules count for one disruption of a resource, an
// Application Component or an application. A non-empty open says why a part of
// it is not assessed.
type rhOutlook struct {
	rto, rpo rhEstimate
	open     string
}

// worst joins two parts of a whole, which recovers as late as its last part.
func (o rhOutlook) worst(part rhOutlook) rhOutlook {
	if o.rto.rule == "" || part.rto.seconds > o.rto.seconds {
		o.rto = part.rto
	}
	if o.rpo.rule == "" || part.rpo.seconds > o.rpo.seconds {
		o.rpo = part.rpo
	}
	if o.open == "" {
		o.open = part.open
	}
	return o
}

// rhRule counts the recovery of one resource. copies is the number of
// resources of its type in its Application Component, itself included, and
// backup reports whether that component names a backup plan.
func rhRule(disruption string, node rhNode, copies int, backup bool) rhOutlook {
	kind, covered := rhTypes[node.Type]
	both := func(seconds int64, rule, reason string) rhOutlook {
		estimate := rhEstimate{seconds, rule, node.String() + " " + reason}
		return rhOutlook{rto: estimate, rpo: estimate}
	}
	switch {
	case disruption == "Region":
		return rhOutlook{open: "a template names no resource of another Region, so no rule covers this disruption"}
	case !covered:
		return rhOutlook{open: "no rule covers the resource type of " + node.String()}
	case disruption != "Software" && kind.zones:
		return both(0, "several-zones", "runs in several Availability Zones, so 0 seconds are counted")
	case disruption == "Hardware" && !kind.data && copies > 1:
		return both(0, "second-resource", fmt.Sprintf("is one of %d resources of its type in the Application Component, so 0 seconds are counted", copies))
	case !kind.data:
		outlook := both(rhRebuildSeconds, "rebuild", fmt.Sprintf("is counted as rebuilt in %d seconds", rhRebuildSeconds))
		outlook.rpo = both(0, "rebuild", "holds no data the rules count, so 0 seconds are counted").rpo
		return outlook
	case backup:
		outlook := both(rhRebuildSeconds, "restore", fmt.Sprintf("is counted as restored in %d seconds from the %s in its Application Component", rhRebuildSeconds, rhBackupPlan))
		outlook.rpo = both(rhBackupSeconds, "restore", fmt.Sprintf("is counted as backed up every %d seconds by the %s in its Application Component", rhBackupSeconds, rhBackupPlan)).rpo
		return outlook
	}
	return both(rhNoRecovery, "no-backup", "holds data and its Application Component names no "+rhBackupPlan+", so no recovery is counted")
}

// compliance compares the outlook with one objective of the policy, as the
// DisruptionCompliance of the API. A breach stands whatever else is open.
func (o rhOutlook) compliance(objective map[string]any) map[string]any {
	out, breached, counted := map[string]any{}, false, []string{}
	for _, side := range []struct {
		name     string
		estimate rhEstimate
	}{{"Rto", o.rto}, {"Rpo", o.rpo}} {
		lower, text := strings.ToLower(side.name), "no recovery"
		limit, _ := Number(objective[lower+"InSecs"])
		breached = breached || float64(side.estimate.seconds) > limit
		if side.estimate.seconds != rhNoRecovery {
			out["current"+side.name+"InSecs"] = side.estimate.seconds
			text = fmt.Sprintf("%d seconds", side.estimate.seconds)
		}
		out[lower+"Description"] = rhProvenance + side.estimate.reason + "."
		out[lower+"ReferenceId"] = rhRulePrefix + side.estimate.rule
		counted = append(counted, fmt.Sprintf("%s: %s against an objective of %.0f seconds", strings.ToUpper(side.name), text, limit))
	}
	if o.open != "" {
		if !breached {
			return map[string]any{"complianceStatus": "NotApplicable", "message": rhProvenance + "not assessed: " + o.open + "."}
		}
		counted = append(counted, "not assessed: "+o.open)
	}
	out["complianceStatus"], out["message"] = "PolicyMet", rhProvenance+strings.Join(counted, "; ")+"."
	if breached {
		out["complianceStatus"] = "PolicyBreached"
	}
	return out
}

// rhCompliance compares the outlook of every disruption the policy names, and
// returns the status of them all: MissingPolicy when there is no objective.
func rhCompliance(objectives map[string]any, outlooks map[string]rhOutlook) (map[string]any, string) {
	compliance, worst := map[string]any{}, 0
	for disruption, value := range objectives {
		objective, _ := value.(map[string]any)
		entry := outlooks[disruption].compliance(objective)
		compliance[disruption] = entry
		worst = max(worst, slices.Index(rhStatuses, dataText(entry["complianceStatus"])))
	}
	return compliance, rhStatuses[worst]
}

// rhEvaluate applies the rules to a template under a ResiliencyPolicy, or
// under none. It returns the application's compliance and status and an
// AppComponentCompliance per Application Component, in template order. Its
// inputs never change after an assessment, so the components are evaluated
// again when they are listed instead of being stored.
func rhEvaluate(template string, policy map[string]any) (map[string]any, string, []any, error) {
	var topology rhTopology
	if err := json.Unmarshal([]byte(template), &topology); err != nil {
		return nil, "", nil, err
	}
	objectives, _ := policy["policy"].(map[string]any)
	// An excluded resource keeps its name listed, with nothing to assess.
	listed, placed := map[string][]rhNode{}, map[string]bool{}
	for _, node := range topology.Resources {
		nodes := listed[node.Name]
		if !slices.Contains(topology.Excluded.IDs, node.ID) && !slices.Contains(topology.Excluded.IDs, rhLogical{Identifier: node.ID.Identifier}) {
			nodes = append(nodes, node)
		}
		listed[node.Name] = nodes
	}
	whole, components := map[string]rhOutlook{}, []any{}
	for _, component := range topology.Components {
		members, copies, open := []rhNode{}, map[string]int{}, ""
		for _, name := range slices.Compact(slices.Sorted(slices.Values(component.Members))) {
			nodes, known := listed[name]
			if !known {
				open = "the Application Component " + rhShort(component.Name) + " names " + rhShort(name) + ", which is no resource of the template"
			}
			placed[name] = true
			for _, node := range nodes {
				copies[node.Type]++
				if node.Type != rhBackupPlan {
					members = append(members, node)
				}
			}
		}
		if len(members) == 0 && open == "" {
			open = "the Application Component " + rhShort(component.Name) + " has no resource to assess"
		}
		outlooks := map[string]rhOutlook{}
		for disruption := range objectives {
			outlook := rhOutlook{open: open}
			for _, node := range members {
				outlook = outlook.worst(rhRule(disruption, node, copies[node.Type], copies[rhBackupPlan] > 0))
			}
			outlooks[disruption] = outlook
			whole[disruption] = whole[disruption].worst(outlook)
		}
		compliance, status := rhCompliance(objectives, outlooks)
		components = append(components, map[string]any{"appComponentName": component.Name, "compliance": compliance, "status": status})
	}
	open := ""
	if len(components) == 0 {
		open = "the version has no Application Component"
	}
	for _, name := range slices.Sorted(maps.Keys(listed)) {
		for _, node := range listed[name] {
			if open == "" && !placed[name] && node.Type != rhBackupPlan {
				open = node.String() + " belongs to no Application Component"
			}
		}
	}
	for disruption := range objectives {
		whole[disruption] = whole[disruption].worst(rhOutlook{open: open})
	}
	compliance, status := rhCompliance(objectives, whole)
	return compliance, status, components, nil
}

// rhAssess completes a new assessment in the transaction that stores it: the
// version it assessed, a copy of the application's policy and the result.
func rhAssess(tx querier, r row) error {
	arn, version := dataText(r.Document["appArn"]), dataText(r.Document["appVersion"])
	app, err := findIdentity(tx, r.Service, r.Region, "app", "", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return &fault{kind: "notfound", message: "The app " + arn + " does not exist."}
	}
	if err != nil {
		return err
	}
	if version == rhDraft {
		return invalid("A draft can change and is not assessed; publish it with PublishAppVersion first.")
	}
	stored, err := rhVersion(tx, app.ARN, version)
	if err != nil {
		return err
	}
	message := fmt.Sprintf("version %d of the application was assessed, and no AWS resource was read", stored.identifier)
	policy, err := findARN(tx, r.Service, dataText(app.Document["policyArn"]))
	switch {
	case err == nil:
		r.Document["policy"] = policy.Document
		message += "; its policy is " + policy.Name
	case errors.Is(err, sql.ErrNoRows):
		message += "; it has no stored resiliency policy to compare with"
	default:
		return err
	}
	compliance, status, _, err := rhEvaluate(stored.template, policy.Document)
	if err != nil {
		return err
	}
	r.Document["assessedVersion"] = stored.identifier
	if stored.name != "" {
		r.Document["versionName"] = stored.name
	}
	r.Document["compliance"], r.Document["complianceStatus"] = compliance, status
	r.Document["message"] = rhProvenance + message + "."
	return nil
}

// rhAssessedApp is the IAM resource of the assessment operations: the service
// authorization reference lists the application, not the assessment. An
// assessment that does not exist is authorized as itself.
func rhAssessedApp(q *request, own string) string {
	if arn, sent := q.input["appArn"].(string); sent {
		return arn
	}
	if r, err := findIdentity(q.readStore(), q.b.spec.Model, q.region, "assessment", "", own); err == nil {
		return dataText(r.Document["appArn"])
	}
	return own
}

func rhComponentCompliances(q *request) (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	limit, after, err := q.rhPage(r.ARN)
	if err != nil {
		return nil, err
	}
	identifier, _ := Number(r.Document["assessedVersion"])
	version, err := rhVersion(mskReader{q.ctx, q.e.store.db}, dataText(r.Document["appArn"]), strconv.FormatInt(int64(identifier), 10))
	if err != nil {
		return nil, err
	}
	policy, _ := r.Document["policy"].(map[string]any)
	_, _, components, err := rhEvaluate(version.template, policy)
	if err != nil {
		return nil, err
	}
	page := []any{}
	for i, component := range components {
		if int64(i) >= after && len(page) < limit {
			page = append(page, component)
		}
	}
	out := map[string]any{"componentCompliances": page}
	if last := after + int64(len(page)); last < int64(len(components)) {
		out["nextToken"] = pageToken(q.op.Name, q.region, r.ARN, last)
	}
	return q.rhOutput(out), nil
}
