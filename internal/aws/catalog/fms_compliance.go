package catalog

import (
	"database/sql"
	"sort"
)

// Compliance of a Firewall Manager Shield Advanced policy. Nothing is stored:
// every read evaluates the policy against the resources that exist in the
// native stores, the Shield Advanced protections that exist, and the Shield
// Advanced subscription at the engine clock.

const (
	// fmsViolatorLimit is the documented number of noncompliant resources a
	// compliance detail lists; beyond it EvaluationLimitExceeded is true.
	fmsViolatorLimit = 100
	fmsShieldRegion  = "aws-global"
	fmsShieldIssue   = "The account has no active Shield Advanced subscription."
)

// fmsShieldKinds maps a policy ResourceType to the Shield Advanced protected
// resource type of the same resources.
var fmsShieldKinds = map[string]string{
	fmsLoadBalancerType: "APPLICATION_LOAD_BALANCER",
	fmsDistributionType: "CLOUDFRONT_DISTRIBUTION",
}

// fmsShieldActive reports whether the account's Shield Advanced subscription
// is in force at the engine clock.
func (q *request) fmsShieldActive(tx *sql.Tx) (bool, error) {
	s, err := shieldLoad(tx)
	if err == errShieldNoSubscription {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.active(q.now()), nil
}

// fmsResources lists the ARNs of the local resources of the policy's
// ResourceType in the request's Region that belong to the simulator account,
// sorted and without repeats. Without a provider hook there are none.
func (q *request) fmsResources(tx *sql.Tx, resourceType string) ([]string, error) {
	if q.e.cfg.FirewallManagerResources == nil {
		return nil, nil
	}
	found, err := q.e.cfg.FirewallManagerResources(q.ctx, tx, resourceType, q.region)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []string{}
	for _, arn := range found {
		kind, account := shieldClassify(arn)
		if kind != fmsShieldKinds[resourceType] || account != q.e.cfg.Account || seen[arn] {
			continue
		}
		seen[arn] = true
		out = append(out, arn)
	}
	sort.Strings(out)
	return out, nil
}

// fmsCompliance is one evaluation of a policy for the simulator account.
type fmsCompliance struct {
	inScope   bool
	violators []string
	issue     string
}

// fmsEvaluate evaluates the policy inside the caller's transaction. A
// resource complies when a Shield Advanced protection names it and the
// subscription is in force.
func (q *request) fmsEvaluate(tx *sql.Tx, policy row) (fmsCompliance, error) {
	if !fmsInScope(policy.Document, q.e.cfg.Account) {
		return fmsCompliance{}, nil
	}
	result := fmsCompliance{inScope: true, violators: []string{}}
	resources, err := q.fmsResources(tx, dataText(policy.Document["ResourceType"]))
	if err != nil {
		return result, err
	}
	active, err := q.fmsShieldActive(tx)
	if err != nil {
		return result, err
	}
	if !active {
		result.issue, result.violators = fmsShieldIssue, resources
		return result, nil
	}
	protections, err := shieldProtections(tx, fmsShieldRegion)
	if err != nil {
		return result, err
	}
	protected := map[string]bool{}
	for _, p := range protections {
		protected[dataText(p.Document["ResourceArn"])] = true
	}
	for _, arn := range resources {
		if !protected[arn] {
			result.violators = append(result.violators, arn)
		}
	}
	return result, nil
}

// fmsRemediate creates a Shield Advanced protection for every in-scope
// resource that has none, inside the transaction that stores the policy. A
// resource type that already holds the Shield Advanced quota of protections
// gains no more; the resources left over stay noncompliant.
func (q *request) fmsRemediate(tx *sql.Tx, policy row) error {
	status, err := q.fmsEvaluate(tx, policy)
	if err != nil || len(status.violators) == 0 {
		return err
	}
	kind := fmsShieldKinds[dataText(policy.Document["ResourceType"])]
	protections, err := shieldProtections(tx, fmsShieldRegion)
	if err != nil {
		return err
	}
	used := 0
	for _, p := range protections {
		if other, _ := shieldClassify(dataText(p.Document["ResourceArn"])); other == kind {
			used++
		}
	}
	for _, arn := range status.violators {
		if used >= shieldResourceQuota {
			return nil
		}
		id, err := newID("uuid", "")
		if err != nil {
			return err
		}
		r := row{Service: "shield", Region: fmsShieldRegion, Kind: "protection", ID: id, Name: arn, ARN: "arn:aws:shield::" + q.e.cfg.Account + ":protection/" + id, Tags: map[string]string{}}
		r.Document = map[string]any{"Id": id, "ProtectionId": id, "ProtectionArn": r.ARN, "ResourceArn": arn,
			"Name": "FMManagedShieldProtection-" + policy.ID, "HealthCheckIds": []any{}}
		if err := insertNewResource(tx, shield.resource("protection"), &r, nil); err != nil {
			return err
		}
		used++
	}
	return nil
}

func fmsIssues(issue string) map[string]any {
	if issue == "" {
		return map[string]any{}
	}
	return map[string]any{"AWSSHIELD_ADVANCED": issue}
}

// fmsStatus reads the policy and evaluates it in one transaction.
func (q *request) fmsStatus(id string) (admin string, policy row, status fmsCompliance, err error) {
	err = q.fmsRead(func(tx *sql.Tx) (err error) {
		if admin, err = q.fmsRequireAdmin(tx); err != nil {
			return err
		}
		if policy, err = q.fmsPolicy(tx, id); err != nil {
			return err
		}
		status, err = q.fmsEvaluate(tx, policy)
		return err
	})
	return admin, policy, status, err
}

func fmsListComplianceStatus(q *request) (map[string]any, error) {
	id, _ := q.input["PolicyId"].(string)
	if err := q.authorize(q.fmsPolicyARN(id)); err != nil {
		return nil, err
	}
	if _, sent := q.input["NextToken"]; sent {
		// The list never has a second page, so no NextToken was ever issued.
		return nil, &fault{kind: "token", message: "The NextToken does not belong to this request."}
	}
	admin, policy, status, err := q.fmsStatus(id)
	if err != nil {
		return nil, err
	}
	list := []any{}
	if status.inScope {
		compliance := "COMPLIANT"
		if len(status.violators) > 0 {
			compliance = "NON_COMPLIANT"
		}
		list = append(list, map[string]any{
			"PolicyOwner": admin, "PolicyId": policy.ID, "PolicyName": policy.Document["PolicyName"], "MemberAccount": q.e.cfg.Account,
			"EvaluationResults": []any{map[string]any{"ComplianceStatus": compliance, "ViolatorCount": int64(len(status.violators)),
				"EvaluationLimitExceeded": len(status.violators) > fmsViolatorLimit}},
			"LastUpdated": q.now(), "IssueInfoMap": fmsIssues(status.issue),
		})
	}
	return q.fmsProject(map[string]any{"PolicyComplianceStatusList": list})
}

func fmsGetComplianceDetail(q *request) (map[string]any, error) {
	id, _ := q.input["PolicyId"].(string)
	if err := q.authorize(q.fmsPolicyARN(id)); err != nil {
		return nil, err
	}
	admin, policy, status, err := q.fmsStatus(id)
	if err != nil {
		return nil, err
	}
	if q.input["MemberAccount"] != q.e.cfg.Account || !status.inScope {
		return nil, fmsMissing("The simulator holds no compliance information for that account and policy: only the account " + q.e.cfg.Account + " holds resources, and only while it is in the scope of the policy.")
	}
	resourceType := policy.Document["ResourceType"]
	violators := []any{}
	for _, arn := range status.violators {
		if len(violators) == fmsViolatorLimit {
			break
		}
		violators = append(violators, map[string]any{"ResourceId": arn, "ViolationReason": "RESOURCE_MISSING_SHIELD_PROTECTION", "ResourceType": resourceType})
	}
	return q.fmsProject(map[string]any{"PolicyComplianceDetail": map[string]any{
		"PolicyOwner": admin, "PolicyId": policy.ID, "MemberAccount": q.e.cfg.Account, "Violators": violators,
		"EvaluationLimitExceeded": len(status.violators) > fmsViolatorLimit, "IssueInfoMap": fmsIssues(status.issue),
	}})
}
