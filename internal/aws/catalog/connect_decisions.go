package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// This is an exercise in the Connect Decisions web application. The official
// Supply Chain API is the only way to create or change its input data.
const stockPath = "/namespaces/default/datasets/stock_risks"

var (
	ErrDecisionDenied   = errors.New("the local operator account is required")
	ErrDecisionInvalid  = errors.New("invalid decision action, region or request")
	ErrDecisionMissing  = errors.New("instance, stock dataset or insight not found")
	ErrDecisionFixture  = errors.New("expected up to 100 unique inventory records matching the stock_risks schema and limits")
	ErrDecisionConflict = errors.New("the insight has changed or this action is unavailable")
	stockSKU            = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
)

type DecisionRequest struct {
	Operation, Region, InstanceID, SKU, Action, Revision string
}

type decisionInstance struct {
	ID         string `json:"instanceId"`
	Name       string `json:"instanceName"`
	HasDataset bool   `json:"hasDataset"`
}

type stockInsight struct {
	SKU       string `json:"sku"`
	Stock     int    `json:"stock"`
	Target    int    `json:"target"`
	Shortfall int    `json:"shortfall"`
	Status    string `json:"status"`
	Revision  string `json:"revision"`
	seq       int64
}

func stockDataset(d scnDataset) bool {
	return strings.HasSuffix(d.arn, stockPath) && len(d.partitions) == 0 &&
		len(d.keys) == 1 && d.keys[0] == "sku" && len(d.fields) == 3 &&
		d.fields["sku"] == (scnField{"STRING", true}) && d.fields["stock"] == (scnField{"INT", true}) &&
		d.fields["target"] == (scnField{"INT", true})
}

// Read at most one more row than the local view can use. Missing, duplicate
// and out-of-range data have no defined recommendation. They do not prevent
// the data lake accepting a record that satisfies its own, wider schema.
func stockRows(ctx context.Context, tx *sql.Tx, dataset string) ([]stockInsight, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.seq,r.record,coalesce(i.status,'')
        FROM aws_scn_records r LEFT JOIN aws_scn_insights i ON i.record_seq=r.seq
        WHERE r.dataset=? ORDER BY r.seq LIMIT 101`, dataset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []stockInsight{}
	seen := map[string]bool{}
	for rows.Next() {
		var s stockInsight
		var raw string
		if err := rows.Scan(&s.seq, &raw, &s.Status); err != nil {
			return nil, err
		}
		// Only the three required fields of the validated dataset are inputs.
		var data struct {
			SKU    string `json:"sku"`
			Stock  *int   `json:"stock"`
			Target int    `json:"target"`
		}
		if len(out) == 100 || len(raw) > 1024 || json.Unmarshal([]byte(raw), &data) != nil ||
			!stockSKU.MatchString(data.SKU) || seen[data.SKU] || data.Stock == nil || *data.Stock < 0 || *data.Stock > 1_000_000 ||
			data.Target < 1 || data.Target > 1_000_000 {
			return nil, ErrDecisionFixture
		}
		seen[data.SKU] = true
		s.SKU, s.Stock, s.Target = data.SKU, *data.Stock, data.Target
		s.Shortfall = max(0, s.Target-s.Stock)
		if s.Shortfall > 0 && s.Status == "" {
			s.Status = "NotStarted"
		}
		// Native ingestion assigns a fresh AUTOINCREMENT sequence even to a
		// replacement with identical values. Manual transitions are one-way.
		s.Revision = strconv.FormatInt(s.seq, 36) + "_" + s.Status
		out = append(out, s)
	}
	return out, rows.Err()
}

func (s *stockInsight) save(ctx context.Context, tx *sql.Tx, status string) error {
	err := exactlyOne(tx.ExecContext(ctx, `INSERT INTO aws_scn_insights(record_seq,status) VALUES(?,?)
        ON CONFLICT(record_seq) DO UPDATE SET status=excluded.status`, s.seq, status))
	if err != nil {
		return err
	}
	s.Status = status
	s.Revision = strconv.FormatInt(s.seq, 36) + "_" + status
	return nil
}

// Both snapshots and the native UPSERT share the caller's transaction.
// A new target starts a new assessment. Only a fresh measured stock level
// can complete an insight. A later shortage opens a new one.
func replaceStock(ctx context.Context, tx *sql.Tx, batch *scnBatch, source string) error {
	before, err := stockRows(ctx, tx, batch.dataset.arn)
	if err != nil && !errors.Is(err, ErrDecisionFixture) {
		return err
	}
	if err := scnWriteRecords(ctx, tx, batch, "UPSERT", source); err != nil || len(before) == 0 {
		return err
	}
	after, err := stockRows(ctx, tx, batch.dataset.arn)
	if errors.Is(err, ErrDecisionFixture) {
		return nil
	}
	if err != nil {
		return err
	}
	old := map[string]stockInsight{}
	for _, s := range before {
		old[s.SKU] = s
	}
	for _, s := range after {
		last := old[s.SKU]
		if last.Status == "" || last.seq == s.seq || last.Target != s.Target {
			continue
		}
		status := last.Status
		if s.Shortfall == 0 {
			status = "Completed"
		} else if status == "Completed" || status == "NotStarted" {
			continue
		}
		if err := s.save(ctx, tx, status); err != nil {
			return err
		}
	}
	return nil
}

func DecisionOperator(ctx context.Context) bool {
	a, ok := provider.ActorFromContext(ctx)
	return ok && a.CredentialRole == provider.CredentialOperator && a.CredentialIdentity == "simulator-admin" && a.ExerciseIdentity == a.CredentialIdentity
}

func (e *Engine) ConnectDecisions(ctx context.Context, r DecisionRequest) (any, error) {
	if !DecisionOperator(ctx) {
		return nil, ErrDecisionDenied
	}
	if !slices.Contains(e.cfg.Regions, r.Region) {
		return nil, ErrDecisionInvalid
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	result, err := r.apply(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDecisionMissing
	}
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func (r DecisionRequest) apply(ctx context.Context, tx *sql.Tx) (any, error) {
	if r.Operation == "ListInstances" {
		instances, err := list(tx, scnModel, r.Region, "instance", "")
		if err != nil {
			return nil, err
		}
		out := []decisionInstance{}
		for _, in := range instances {
			_, err := findARN(tx, scnModel, in.ARN+stockPath)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			out = append(out, decisionInstance{in.ID, dataText(in.Document["instanceName"]), err == nil})
		}
		return map[string]any{"instances": out}, nil
	}
	in, err := findBy(tx, scnModel, r.Region, "instance", "", r.InstanceID, "id")
	if err != nil {
		return nil, err
	}
	data, err := findARN(tx, scnModel, in.ARN+stockPath)
	if err != nil {
		return nil, err
	}
	if data.Kind != "dataset" || !stockDataset(newSCNDataset(data)) {
		return nil, ErrDecisionFixture
	}
	input, err := stockRows(ctx, tx, data.ARN)
	if err != nil {
		return nil, err
	}
	insights := slices.DeleteFunc(input, func(s stockInsight) bool { return s.Status == "" })
	if r.Operation == "ListInsights" {
		return map[string]any{"insights": insights}, nil
	}
	if r.Operation != "UpdateInsight" || !stockSKU.MatchString(r.SKU) || r.Revision == "" || (r.Action != "Accept" && r.Action != "ActionTaken") {
		return nil, ErrDecisionInvalid
	}
	for _, s := range insights {
		if s.SKU != r.SKU {
			continue
		}
		if r.Revision != s.Revision {
			return nil, ErrDecisionConflict
		}
		var status string
		switch {
		case r.Action == "Accept" && s.Status == "NotStarted":
			status = "InProgress"
		case r.Action == "ActionTaken" && (s.Status == "NotStarted" || s.Status == "InProgress"):
			status = "PendingResolution"
		default:
			return nil, ErrDecisionConflict
		}
		if err := s.save(ctx, tx, status); err != nil {
			return nil, err
		}
		return s, nil
	}
	return nil, ErrDecisionMissing
}
