package catalog

import (
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The simulator evaluates a few published Trusted Advisor checks over its own
// EC2 security groups and S3 buckets. The criteria are the ones AWS publishes
// on the page each rule names; the evaluation is the simulator's, not AWS's.
// Every result is computed inside the request that reads it and nothing of it
// is stored.

const (
	// taEvaluatedPrefix starts the ID of every recommendation the simulator
	// evaluates. The operator file cannot use it, so the ARN of a
	// recommendation or a resource alone tells the two apart.
	taEvaluatedPrefix = "simulator-evaluated-"
	// taProvenance is the metadata entry of every check and resource that
	// names its origin. The operator file cannot set it.
	taProvenance = "simulatorProvenance"
	taAnywhere   = "0.0.0.0/0"
	taDocs       = "https://docs.aws.amazon.com/awssupport/latest/user/"
)

// TrustedAdvisorFacts are the stored resources the evaluated checks read.
type TrustedAdvisorFacts struct {
	SecurityGroups []TrustedAdvisorSecurityGroup
	Buckets        []TrustedAdvisorBucket
}

// TrustedAdvisorSecurityGroup is one EC2 security group. Name is empty for a
// group whose store keeps none.
type TrustedAdvisorSecurityGroup struct {
	Region, ID, Name string
	Ingress          []TrustedAdvisorIngress
}

// TrustedAdvisorIngress is one inbound IPv4 rule.
type TrustedAdvisorIngress struct {
	Protocol         string
	FromPort, ToPort int
	CIDR             string
}

// TrustedAdvisorBucket is one S3 bucket. Versioning is Enabled, Suspended or
// empty when it was never set.
type TrustedAdvisorBucket struct {
	Region, Name, Versioning string
}

// taRule is one evaluated check: its official identifier and criteria, the
// page that publishes them, and the evaluation.
type taRule struct {
	check    TrustedAdvisorCheck
	criteria string
	evaluate func(TrustedAdvisorFacts) []TrustedAdvisorResource
}

var taRules = []taRule{
	{
		check: TrustedAdvisorCheck{ID: "HCP4007jGY", Name: "Security Groups - Specific Ports Unrestricted",
			Description: "Checks security groups for inbound IPv4 rules that allow unrestricted access (0.0.0.0/0) to specific ports. Green: port 25, 80, 443 or 465. Red: port 20, 21, 22, 1433, 1434, 3306, 3389, 4333, 5432 or 5500. Yellow: any other port. This simulator evaluated its own security groups; it is not an AWS finding.",
			AwsServices: []string{"ec2"}, Pillars: []string{"security"}, Source: "ta_check",
			Metadata: taColumns("Region", "Security Group Name", "Security Group ID", "Protocol", "From Port", "To Port")},
		criteria: taDocs + "security-checks.html#security-groups-specific-ports-unrestricted",
		evaluate: taUnrestrictedPorts,
	},
	{
		check: TrustedAdvisorCheck{ID: "R365s2Qddf", Name: "Amazon S3 Bucket Versioning",
			Description: "Checks for S3 buckets that do not have versioning enabled, or that have versioning suspended. Green: versioning is enabled. Yellow: versioning is not enabled, or is suspended. This simulator evaluated its own buckets; it is not an AWS finding.",
			AwsServices: []string{"s3"}, Pillars: []string{"fault_tolerance"}, Source: "ta_check",
			Metadata: taColumns("Region", "Bucket Name", "Versioning", "MFA Delete Enabled")},
		criteria: taDocs + "fault-tolerance-checks.html#amazon-s3-bucket-versioning",
		evaluate: taBucketVersioning,
	},
}

// taColumns numbers the report columns of a check, or the values of one row.
func taColumns(values ...string) map[string]string {
	out := map[string]string{}
	for i, value := range values {
		out[strconv.Itoa(i)] = value
	}
	return out
}

var (
	taGreenPorts = []int{25, 80, 443, 465}
	taRedPorts   = []int{20, 21, 22, 1433, 1434, 3306, 3389, 4333, 5432, 5500}
)

// taPortStatus applies the published port lists to an unrestricted rule. A
// range is red when it contains a red port and yellow otherwise: no two green
// ports are adjacent, so every range contains some other port.
func taPortStatus(from, to int) string {
	switch {
	case slices.ContainsFunc(taRedPorts, func(port int) bool { return from <= port && port <= to }):
		return "error"
	case from == to && slices.Contains(taGreenPorts, from):
		return "ok"
	}
	return "warning"
}

// taUnrestrictedPorts reports one row for each unrestricted inbound rule, as
// the report columns do, and one ok row for a group that has none.
func taUnrestrictedPorts(facts TrustedAdvisorFacts) []TrustedAdvisorResource {
	var out []TrustedAdvisorResource
	for _, g := range facts.SecurityGroups {
		id := g.Region + "-" + g.ID
		seen := map[string]bool{}
		for _, rule := range g.Ingress {
			if rule.CIDR != taAnywhere {
				continue
			}
			row := fmt.Sprintf("%s-%s-%d-%d", id, rule.Protocol, rule.FromPort, rule.ToPort)
			if seen[row] {
				continue
			}
			seen[row] = true
			out = append(out, TrustedAdvisorResource{ID: row, AwsResourceID: g.ID, RegionCode: g.Region, Status: taPortStatus(rule.FromPort, rule.ToPort),
				Metadata: taColumns(g.Region, g.Name, g.ID, rule.Protocol, strconv.Itoa(rule.FromPort), strconv.Itoa(rule.ToPort))})
		}
		if len(seen) == 0 {
			out = append(out, TrustedAdvisorResource{ID: id, AwsResourceID: g.ID, RegionCode: g.Region, Status: "ok", Metadata: taColumns(g.Region, g.Name, g.ID, "", "", "")})
		}
	}
	return out
}

func taBucketVersioning(facts TrustedAdvisorFacts) []TrustedAdvisorResource {
	var out []TrustedAdvisorResource
	for _, b := range facts.Buckets {
		status, versioning := "warning", b.Versioning
		switch versioning {
		case "Enabled":
			status = "ok"
		case "":
			versioning = "Not enabled"
		}
		// A resource ID has no dot and a bucket name no underscore, so the
		// replacement is unambiguous. The S3 API refuses MFA Delete.
		out = append(out, TrustedAdvisorResource{ID: strings.ReplaceAll(b.Name, ".", "_"), AwsResourceID: b.Name, RegionCode: b.Region, Status: status,
			Metadata: taColumns(b.Region, b.Name, versioning, "No")})
	}
	return out
}

// taCriteria is the page that publishes the criteria of an evaluated check,
// or "" for any other check.
func taCriteria(check string) string {
	for _, rule := range taRules {
		if rule.check.ID == check {
			return rule.criteria
		}
	}
	return ""
}

// taMarked is a metadata map with the provenance of its check. The operator
// file cannot author an evaluated check, name one in a recommendation or set
// the provenance entry itself.
func taMarked(check string, metadata map[string]string) map[string]any {
	out := map[string]any{taProvenance: "operator-supplied data file; not evaluated"}
	if criteria := taCriteria(check); criteria != "" {
		out[taProvenance] = "evaluated by the simulator over its own resources, not by AWS; criteria: " + criteria
	}
	for k, v := range metadata {
		out[k] = v
	}
	return out
}

// taEvaluate computes one standard recommendation for each rule from the
// resources stored now, in the caller's transaction.
func (q *request) taEvaluate(tx *sql.Tx) ([]TrustedAdvisorRecommendation, error) {
	if q.e.cfg.TrustedAdvisorFacts == nil {
		return nil, nil
	}
	facts, err := q.e.cfg.TrustedAdvisorFacts(q.ctx, tx)
	if err != nil {
		return nil, err
	}
	at := q.now().Format(time.RFC3339Nano)
	var out []TrustedAdvisorRecommendation
	for _, rule := range taRules {
		c, resources := rule.check, rule.evaluate(facts)
		for i := range resources {
			resources[i].LastUpdatedAt = at
		}
		out = append(out, TrustedAdvisorRecommendation{ID: taEvaluatedPrefix + c.ID, CheckID: c.ID, Name: c.Name, Description: c.Description,
			Type: "standard", Pillars: c.Pillars, AwsServices: c.AwsServices, Source: c.Source, LastUpdatedAt: at, Resources: resources})
	}
	return out, nil
}
