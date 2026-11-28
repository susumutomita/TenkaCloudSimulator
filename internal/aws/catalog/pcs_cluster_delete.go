package catalog

import (
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

func (q *request) pcsClusterDelete() bool {
	return q.b.spec.Model == "pcs" && q.op != nil && q.op.Name == "DeleteCluster"
}

// deletePCSCluster retires saved local configuration, without provisioning a
// scheduler or fabricating an asynchronous cloud deletion state.
func (q *request) deletePCSCluster() (map[string]any, error) {
	if err := q.rejectUnconsumed(nil); err != nil {
		return nil, err
	}
	identifier := q.identifier()
	token, _ := q.input["clientToken"].(string)
	decide, legacy, err := q.pcsClusterDeleteDecision(token)
	if err != nil {
		return nil, err
	}
	tx, err := q.beginMutation()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := q.now().Unix()
	var intent string
	if token != "" {
		var prior, arn string
		var created int64
		err := tx.QueryRow("SELECT fingerprint,arn,created FROM aws_catalog_idempotency WHERE service='pcs' AND region=? AND operation='DeleteCluster' AND token=? AND created>?", q.region, token, now-idempotencyLifetime).Scan(&prior, &arn, &created)
		if err == nil {
			if err := q.pcsDeleteClusterARN(arn); err != nil {
				return nil, err
			}
			if err := q.checkDecision(decide("pcs:DeleteCluster", arn)); err != nil {
				return nil, err
			}
			digest, err := hex.DecodeString(prior)
			if err != nil || len(digest) != 32 || created <= now-idempotencyLifetime {
				return nil, fmt.Errorf("PCS retained delete receipt is inconsistent")
			}
			if prior != q.pcsClusterDeleteIntent(arn) {
				return nil, pcsDeleteClusterFault("mismatch", "The client token was already used with different parameters.", arn)
			}
			var remaining int
			if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='pcs' AND arn=?", arn).Scan(&remaining); err != nil {
				return nil, err
			}
			if remaining != 0 {
				return nil, fmt.Errorf("PCS deleted cluster is still present despite its retained receipt")
			}
			if err := q.pcsAssociationContext(); err != nil {
				return nil, err
			}
			return map[string]any{}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	r, err := find(tx, "pcs", q.region, "cluster", "", identifier)
	if errors.Is(err, sql.ErrNoRows) {
		guess := q.formatARN(q.resource(), identifier, identifier, nil)
		if err := q.checkDecision(decide("pcs:DeleteCluster", guess)); err != nil {
			return nil, err
		}
		return nil, q.missingResource("cluster", identifier, "The cluster does not exist.")
	}
	if err != nil {
		return nil, err
	}
	arn, err := q.pcsParentARN(&r)
	if err != nil {
		return nil, err
	}
	if err := q.pcsDeleteClusterARN(arn); err != nil {
		return nil, err
	}
	if err := q.checkDecision(decide("pcs:DeleteCluster", arn)); err != nil {
		return nil, err
	}
	if r.Seq < 1 || r.Generation < 1 || r.Name == "" || r.Document["name"] != r.Name {
		return nil, fmt.Errorf("PCS cluster retirement identity is inconsistent")
	}
	if legacy != nil && (legacy.ID != r.ID || legacy.Seq != r.Seq || legacy.Generation != r.Generation) {
		return nil, pcsDeleteClusterFault("conflict", "The cluster changed; read it again before retrying.", arn)
	}
	children, err := countChildren(tx, "pcs", q.region, r.ID, []string{"queue", "computeNodeGroup"})
	if err != nil {
		return nil, err
	}
	if children != 0 {
		return nil, pcsDeleteClusterFault("conflict", "Delete all queues and compute node groups before deleting the cluster.", arn)
	}
	intent = q.pcsClusterDeleteIntent(arn)
	var before, sequence int64
	if err := tx.QueryRow("SELECT total_changes()").Scan(&before); err != nil {
		return nil, err
	}
	if err := tx.QueryRow("SELECT next FROM aws_catalog_sequence WHERE id=1").Scan(&sequence); err != nil {
		return nil, err
	}
	expected := int64(1)
	if token != "" {
		// Existing per-DB local retention/budget, not an AWS or everlasting promise.
		removed, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", now-idempotencyLifetime)
		if err != nil {
			return nil, err
		}
		n, err := removed.RowsAffected()
		if err != nil || n < 0 || n > maxIdempotencyRows {
			return nil, fmt.Errorf("PCS expired receipt cleanup is inconsistent")
		}
		expected += n + 1
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&count); err != nil {
			return nil, err
		}
		if count >= maxIdempotencyRows {
			return nil, invalid("The simulator's retained idempotency receipt budget is full.")
		}
	}
	if err := deleteRow(tx, r); err != nil {
		return nil, err
	}
	if token != "" {
		if err := exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency(service,region,operation,token,fingerprint,arn,created) VALUES('pcs',?,'DeleteCluster',?,?,?,?)", q.region, token, intent, arn, now)); err != nil {
			return nil, err
		}
	}
	if err := q.pcsClusterDeleteReadback(tx, r, token, intent, now, before, expected, sequence); err != nil {
		return nil, err
	}
	if err := q.pcsAssociationContext(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// Capture policy outside the sole SQLite connection. Raw omitted-token calls
// retain the original single-action adapter; a token is never a bearer grant.
func (q *request) pcsClusterDeleteDecision(token string) (func(string, string) string, *row, error) {
	if token == "" {
		// Raw omission retains exactly the original one-resource authorizer,
		// including adapters that do not supply a snapshot at all.
		r, _, err := q.lookup()
		if err != nil {
			return nil, nil, err
		}
		return func(action, arn string) string {
			if action == "pcs:DeleteCluster" && arn == r.ARN {
				return "allowed"
			}
			return "implicitDeny"
		}, &r, nil
	}
	if q.e.cfg.AuthorizeSnapshot != nil {
		decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
		if err != nil {
			return nil, nil, err
		}
		if decide == nil {
			return nil, nil, fmt.Errorf("PCS deletion received an empty policy snapshot")
		}
		return decide, nil, nil
	}
	return nil, nil, fmt.Errorf("PCS token deletion requires a policy snapshot")
}

// Bind the retained physical target as well as the normalized requested
// identifier. This is redundant corruption detection, not signed storage.
func (q *request) pcsClusterDeleteIntent(arn string) string {
	input := map[string]any{}
	for key, value := range q.input {
		if key != "clientToken" {
			input[key] = value
		}
	}
	return fingerprint(map[string]any{"request": input, "physicalARN": arn})
}

// A retained target must be a physical PCS ID in this exact native scope.
// Unlike generated local IDs, unknown official IDs are not limited to ten bytes.
func (q *request) pcsDeleteClusterARN(arn string) error {
	id := arn[strings.LastIndexByte(arn, '/')+1:]
	shape := q.b.model.shape(q.b.model.shape(q.official.Input).Members["clusterIdentifier"].Shape)
	pattern := compiledPattern(shape.Pattern)
	if !strings.HasPrefix(id, "pcs_") || pattern == nil || !pattern.MatchString(id) || q.formatARN(q.resource(), id, id, nil) != arn {
		return fmt.Errorf("PCS retained delete target is outside its physical cluster scope")
	}
	return nil
}

func pcsDeleteClusterFault(kind, message, arn string) error {
	return &pcsResourceError{fault: &fault{kind: kind, message: message}, resourceID: arn[strings.LastIndexByte(arn, '/')+1:], resourceType: "cluster"}
}

func (q *request) pcsClusterDeleteReadback(tx *sql.Tx, r row, token, intent string, now, before, expected, sequence int64) error {
	var after, current int64
	if err := tx.QueryRow("SELECT total_changes()").Scan(&after); err != nil {
		return err
	}
	if after-before != expected {
		return fmt.Errorf("PCS cluster retirement has unexpected storage changes")
	}
	if err := tx.QueryRow("SELECT next FROM aws_catalog_sequence WHERE id=1").Scan(&current); err != nil {
		return err
	}
	if current != sequence {
		return fmt.Errorf("PCS cluster retirement changed its sequence")
	}
	var remaining int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='pcs' AND arn=?", r.ARN).Scan(&remaining); err != nil {
		return err
	}
	if remaining != 0 {
		return fmt.Errorf("PCS cluster retirement retained its resource")
	}
	if token != "" {
		var savedIntent, savedARN string
		var created int64
		if err := tx.QueryRow("SELECT fingerprint,arn,created FROM aws_catalog_idempotency WHERE service='pcs' AND region=? AND operation='DeleteCluster' AND token=?", q.region, token).Scan(&savedIntent, &savedARN, &created); err != nil {
			return err
		}
		if savedIntent != intent || savedARN != r.ARN || created != now {
			return fmt.Errorf("PCS cluster retirement receipt differs from its intent")
		}
	}
	return nil
}
