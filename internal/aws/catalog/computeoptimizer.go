package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	coModel = "compute-optimizer"
	// The API reference states no default page size, so this is the
	// simulator's choice. maxResults itself is 0 to 1,000 in the pinned model.
	coDefaultPage = 100

	// One enrollment status per Region. No row means the Region never opted
	// in. Start-up writes no row and never reads one.
	coSchema = `CREATE TABLE IF NOT EXISTS aws_co_enrollment(
		region TEXT PRIMARY KEY, status TEXT NOT NULL, updated_ms INTEGER NOT NULL)`
)

var computeOptimizer = &Service{
	Model: coModel, Title: "AWS Compute Optimizer", IAMPrefix: "compute-optimizer", Issues: []int{193},
	Ops: []Op{
		{Name: "GetEnrollmentStatus", Kind: Native, Handle: coHandle},
		{Name: "UpdateEnrollmentStatus", Kind: Native, Handle: coHandle, Check: coCheckEnrollment},
		{Name: "GetEC2InstanceRecommendations", Kind: Native, Handle: coHandle, Check: coCheckRecommendations},
	},
	Bounds: []string{
		"Compute Optimizer recommendations are produced by an AWS analysis of CloudWatch metrics, and the API has no operation that takes utilization data or authors a recommendation. The simulator runs no analysis and reads no local EC2 or CloudWatch state: EC2 instance recommendations and the utilization samples behind them come only from a JSON file the operator names with --compute-optimizer-recommendations-file, and every value in it is operator-supplied synthetic data, not an AWS finding. The file must state its provenance (source and generatedBy), is validated whole at start-up (a bad file, or an instance ARN of another account or of a Region the simulator does not serve, stops the start), is read once and cannot be changed while the process runs. Its provenance and SHA-256 are printed at start-up and are not part of any API response, because the official shapes have no member for them. Without the file an opted-in Region has no recommendations.",
		"UpdateEnrollmentStatus and GetEnrollmentStatus keep one stored enrollment status per Region (Inactive until the first opt-in). The pages read for this change do not say whether AWS keeps enrollment per Region or per account, so the per-Region scope is the simulator's choice and is not verified. status Active or Inactive takes effect at once: Pending and Failed are never reported, no service-linked role is created, and the up-to-24-hour analysis delay of AWS does not exist. A request that names Pending or Failed answers InvalidParameterValueException, as the API reference says they cannot be used. A request that repeats the current status succeeds and leaves lastUpdatedTimestamp unchanged (not verified against AWS). includeMemberAccounts true is refused with InvalidParameterValueException: with Inactive because the user guide says it is an error, and with Active because the simulator enrolls no organization member accounts. memberAccountsEnrolled is always false and statusReason and numberOfMemberAccountsOptedIn are never returned.",
		"GetEC2InstanceRecommendations answers OptInRequiredException (HTTP 403, as the API reference states) unless the Region is Active, so opting out withdraws the recommendations and opting in again serves the file's recommendations at once. It returns the file's entries whose instance ARN is in the request's Region. utilizationMetrics and projectedUtilizationMetrics hold one Maximum statistic per metric, the highest of the file's samples, as the API reference says the API returns only the Maximum statistic. accountId and recommendationSources (the instance itself, type Ec2Instance) are derived from the instance ARN. lastRefreshTimestamp, savingsOpportunity, savingsOpportunityAfterDiscounts, effectiveRecommendationPreferences, tags, externalMetricStatus, GPU information and idle are never returned, and the errors list is always empty: an instanceArns entry without a recommendation is left out, because the error codes of AWS are not documented.",
		"filters are combined with AND and the values of one filter with OR (the AWS combination rule is not documented). Finding takes Underprovisioned, Overprovisioned, Optimized or NotOptimized (which no instance has), RecommendationSourceType takes Ec2Instance or AutoScalingGroup (which no instance has), FindingReasonCodes and InferredWorkloadTypes take the values of the pinned model; any other value, a filter without a name or without values, more than one accountIds entry (the API reference allows one) or an account other than the simulator account answers InvalidParameterValueException. The tag:key and tag-key filters of the API reference cannot be sent because the pinned model's filter name enumeration does not hold them. recommendationPreferences.cpuVendorArchitectures is refused with InvalidParameterValueException because the simulator cannot recompute recommendations for another architecture. maxResults is 0 to 1,000 as modeled; 0 or no value means 100, the simulator's choice of default page size. A nextToken is bound to the operation, Region, filters and the loaded file.",
		"IAM actions are compute-optimizer:GetEnrollmentStatus, compute-optimizer:UpdateEnrollmentStatus and compute-optimizer:GetEC2InstanceRecommendations on resource *, as the service authorization reference lists them without resource types or dependent actions; the condition key compute-optimizer:ResourceType is not evaluated. Authorization precedes the enrollment check, so a denied caller cannot learn whether the Region is opted in. The file holds at most 200 instance recommendations, 3 options per instance (the user guide's instance details page lists up to three), 2,232 samples per metric and 1 MiB (local limits). Every other operation of the official model (Auto Scaling group, EBS, Lambda, ECS, license, RDS and idle recommendations, projected metrics, summaries, recommendation preferences, exports and organization enrollment statuses) answers HTTP 501 UnknownOperationException.",
	},
}

func (e *Engine) initComputeOptimizer() error {
	if fixture := e.cfg.ComputeOptimizer; fixture != nil {
		if err := fixture.validate(); err != nil {
			return fmt.Errorf("Compute Optimizer recommendations: %w", err)
		}
		for i, r := range fixture.InstanceRecommendations {
			if r.account != e.cfg.Account || !slices.Contains(e.cfg.Regions, r.region) {
				return fmt.Errorf("Compute Optimizer recommendations: instance recommendation %d must be in account %s and a Region the simulator serves", i+1, e.cfg.Account)
			}
		}
	}
	_, err := e.store.db.Exec(coSchema)
	return err
}

func coInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidParameterValueException", message: fmt.Sprintf(format, args...)}
}

func coCheckEnrollment(input map[string]any) error {
	status, _ := input["status"].(string)
	if status != "Active" && status != "Inactive" {
		return coInvalid("status must be Active or Inactive; Pending and Failed cannot be used to update the enrollment status.")
	}
	if include, _ := input["includeMemberAccounts"].(bool); include {
		if status == "Inactive" {
			return coInvalid("includeMemberAccounts cannot be specified when opting out.")
		}
		return coInvalid("The simulator enrolls no organization member accounts; includeMemberAccounts must be false.")
	}
	return nil
}

// coFilterValues are the values each filter name accepts.
var coFilterValues = map[string][]string{
	"Finding":                  {"Underprovisioned", "Overprovisioned", "Optimized", "NotOptimized"},
	"RecommendationSourceType": {"Ec2Instance", "AutoScalingGroup"},
	"FindingReasonCodes":       coReasonCodes,
	"InferredWorkloadTypes":    coWorkloads,
}

type coFilter struct {
	name   string
	values []string
}

func coFilters(input map[string]any) ([]coFilter, error) {
	items, _ := input["filters"].([]any)
	out := make([]coFilter, 0, len(items))
	for _, item := range items {
		entry, _ := item.(map[string]any)
		name, _ := entry["name"].(string)
		values := spStrings(entry["values"])
		if name == "" || len(values) == 0 {
			return nil, coInvalid("Each filter needs a name and at least one value.")
		}
		for _, value := range values {
			if !slices.Contains(coFilterValues[name], value) {
				return nil, coInvalid("%s is not a value of the %s filter.", value, name)
			}
		}
		out = append(out, coFilter{name, values})
	}
	return out, nil
}

func coCheckRecommendations(input map[string]any) error {
	if _, err := coFilters(input); err != nil {
		return err
	}
	if accounts, _ := input["accountIds"].([]any); len(accounts) > 1 {
		return coInvalid("Only one account ID can be specified per request.")
	}
	preferences, _ := input["recommendationPreferences"].(map[string]any)
	if architectures, _ := preferences["cpuVendorArchitectures"].([]any); len(architectures) > 0 {
		return coInvalid("The simulator serves operator-supplied recommendations and cannot recompute them for cpuVendorArchitectures.")
	}
	return nil
}

func (f coFilter) matches(r *ComputeOptimizerInstance) bool {
	switch f.name {
	case "Finding":
		return slices.Contains(f.values, r.Finding)
	case "RecommendationSourceType":
		return slices.Contains(f.values, "Ec2Instance")
	case "FindingReasonCodes":
		return slices.ContainsFunc(r.FindingReasonCodes, func(code string) bool { return slices.Contains(f.values, code) })
	}
	return slices.ContainsFunc(r.InferredWorkloadTypes, func(kind string) bool { return slices.Contains(f.values, kind) })
}

// coReader is satisfied by both a database handle and a transaction.
type coReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// coEnrollment reads the Region's stored status. A Region without a row never
// opted in. A stored status the service never writes is reported, not repaired.
func (q *request) coEnrollment(db coReader) (status string, updated *time.Time, err error) {
	var ms int64
	err = db.QueryRowContext(q.ctx, "SELECT status,updated_ms FROM aws_co_enrollment WHERE region=?", q.region).Scan(&status, &ms)
	if errors.Is(err, sql.ErrNoRows) {
		return "Inactive", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if status != "Active" && status != "Inactive" {
		return "", nil, errors.New("invalid stored Compute Optimizer enrollment status")
	}
	t := time.UnixMilli(ms).UTC()
	return status, &t, nil
}

func coHandle(q *request) (map[string]any, error) {
	// The service authorization reference lists no resource type for any
	// Compute Optimizer action.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	var err error
	switch q.op.Name {
	case "GetEnrollmentStatus":
		var status string
		var updated *time.Time
		if status, updated, err = q.coEnrollment(q.e.store.db); err == nil {
			out = map[string]any{"status": status, "memberAccountsEnrolled": false}
			if updated != nil {
				out["lastUpdatedTimestamp"] = *updated
			}
		}
	case "UpdateEnrollmentStatus":
		out, err = q.coUpdateEnrollment()
	default:
		out, err = q.coInstanceRecommendations()
	}
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, _ := enc.project(q.official.Output, out, 0)
	return value.(map[string]any), nil
}

func (q *request) coUpdateEnrollment() (map[string]any, error) {
	status := q.input["status"].(string)
	// The current status is read inside the write transaction, so two
	// concurrent updates cannot both decide from the same earlier value.
	err := q.commit(func(tx *sql.Tx) error {
		current, updated, err := q.coEnrollment(tx)
		if err != nil {
			return err
		}
		if current == status && (updated != nil || status == "Inactive") {
			return nil
		}
		return exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_co_enrollment(region,status,updated_ms) VALUES(?,?,?)
			ON CONFLICT(region) DO UPDATE SET status=excluded.status, updated_ms=excluded.updated_ms`, q.region, status, q.now().UnixMilli()))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"status": status}, nil
}

func (q *request) coInstanceRecommendations() (map[string]any, error) {
	status, _, err := q.coEnrollment(q.e.store.db)
	if err != nil {
		return nil, err
	}
	if status != "Active" {
		return nil, &fault{kind: "validation", code: "OptInRequiredException", message: "The account is not opted in to AWS Compute Optimizer in this Region."}
	}
	for _, account := range spStrings(q.input["accountIds"]) {
		if account != q.e.cfg.Account {
			return nil, coInvalid("The simulator holds recommendations for its own account %s only.", q.e.cfg.Account)
		}
	}
	filters, _ := coFilters(q.input)
	wanted := spStrings(q.input["instanceArns"])
	digest := ""
	var entries []ComputeOptimizerInstance
	if fixture := q.e.cfg.ComputeOptimizer; fixture != nil {
		digest, entries = fixture.digest, fixture.InstanceRecommendations
	}
	scope := digest + "\x00" + fingerprint(q.input, "nextToken", "maxResults")
	limit := int64(coDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok && n > 0 {
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, coInvalid("The next token does not match this request.")
		}
	}
	page := []any{}
	next := int64(0)
	more := false
entries:
	for i := range entries {
		r := &entries[i]
		seq := int64(i + 1)
		if seq <= after || r.region != q.region || len(wanted) > 0 && !slices.Contains(wanted, r.InstanceArn) {
			continue
		}
		for _, filter := range filters {
			if !filter.matches(r) {
				continue entries
			}
		}
		if int64(len(page)) == limit {
			more = true
			break
		}
		page = append(page, r.view())
		next = seq
	}
	out := map[string]any{"instanceRecommendations": page, "errors": []any{}}
	if more {
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, next)
	}
	return out, nil
}
