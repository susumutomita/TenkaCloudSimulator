package catalog

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

var pcsClusterPhysicalID = regexp.MustCompile(`^pcs_[A-Za-z0-9]{10}$`)

func (q *request) pcsTaggedClusterCreate() bool {
	if q.b.spec.Model != "pcs" || q.op == nil || q.op.Name != "CreateCluster" {
		return false
	}
	tags, _ := q.input["tags"].(map[string]any)
	return len(tags) > 0
}

// authorizeCreateTarget preserves the normal single-target path. Tagged PCS
// creation instead captures one policy before any transaction, checks the
// wildcard primary action, and returns the pure dependent-resource evaluator.
func (q *request) authorizeCreateTarget(candidate row, parent *row) (func(string) error, error) {
	if !q.pcsTaggedClusterCreate() {
		return nil, q.authorizeTarget(candidate.ARN, parent)
	}
	if len(candidate.Tags) == 0 || q.e.cfg.AuthorizeSnapshot == nil {
		return nil, fmt.Errorf("PCS tagged creation requires a captured policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, fmt.Errorf("PCS tagged creation received an empty policy snapshot")
	}
	if err = q.checkDecision(decide("pcs:CreateCluster", "*")); err != nil {
		return nil, err
	}
	return func(arn string) error {
		if err := q.pcsClusterAuthorizationTarget(arn); err != nil {
			return err
		}
		return q.checkDecision(decide("pcs:TagResource", arn))
	}, nil
}

func (q *request) pcsClusterAuthorizationTarget(arn string) error {
	id := arn[strings.LastIndexByte(arn, '/')+1:]
	if !pcsClusterPhysicalID.MatchString(id) || q.formatARN(q.b.spec.resource("cluster"), id, id, nil) != arn {
		return fmt.Errorf("PCS saved cluster authorization identity is inconsistent")
	}
	return nil
}

// These replay failures use the operation's modeled ConflictException. The
// dependent grant already authorized this saved physical cluster identity.
func (q *request) pcsTaggedClusterConflict(kind, message, arn string) error {
	if err := q.pcsClusterAuthorizationTarget(arn); err != nil {
		return err
	}
	return &pcsResourceError{fault: &fault{kind: kind, message: message},
		resourceID: arn[strings.LastIndexByte(arn, '/')+1:], resourceType: "cluster"}
}

func (q *request) pcsTaggedClusterReplay(saved row, arn string) error {
	if saved.Service != "pcs" || saved.Region != q.region || saved.Kind != "cluster" || saved.Parent != "" || saved.ARN != arn {
		return fmt.Errorf("PCS saved cluster receipt targets a different resource")
	}
	requestedName, _ := q.input["clusterName"].(string)
	savedName, _ := saved.Document["name"].(string)
	if requestedName == "" || saved.Name != requestedName || savedName != requestedName {
		return fmt.Errorf("PCS saved cluster receipt has a different immutable name")
	}
	canonical, err := q.pcsStoredARN(saved)
	if err != nil {
		return err
	}
	if canonical != arn {
		return fmt.Errorf("PCS saved cluster receipt identity is inconsistent")
	}
	return nil
}

// pcsTaggedClusterReadback refuses successful acknowledgement if SQLite did
// not retain the intended row, or a trigger added unaccounted writes. This is
// scoped to the new tagged-create boundary, not a generic catalog guarantee.
func (q *request) pcsTaggedClusterReadback(tx *sql.Tx, want row, before, expected int64, token, fingerprint string) error {
	var after int64
	if err := tx.QueryRow("SELECT total_changes()").Scan(&after); err != nil {
		return err
	}
	if after-before != expected {
		return fmt.Errorf("PCS tagged creation has unexpected storage changes")
	}
	if token != "" {
		var savedFingerprint, savedARN string
		if err := tx.QueryRow("SELECT fingerprint,arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=?", want.Service, want.Region, q.op.Name, token).Scan(&savedFingerprint, &savedARN); err != nil {
			return err
		}
		if savedFingerprint != fingerprint || savedARN != want.ARN {
			return fmt.Errorf("PCS tagged creation receipt differs from its request")
		}
	}
	var next int64
	if err := tx.QueryRow("SELECT next FROM aws_catalog_sequence WHERE id=1").Scan(&next); err != nil {
		return err
	}
	if want.Seq < 1 || next <= want.Seq || next != want.Seq+1 {
		return fmt.Errorf("PCS tagged creation sequence is inconsistent")
	}
	saved, err := find(tx, want.Service, want.Region, want.Kind, want.Parent, want.ID)
	if err != nil {
		return err
	}
	if err = q.pcsTaggedClusterReplay(saved, want.ARN); err != nil {
		return err
	}
	actualDoc, actualTags, err := encodeRow(saved)
	if err != nil {
		return err
	}
	wantedDoc, wantedTags, err := encodeRow(want)
	if err != nil {
		return err
	}
	if saved.Name != want.Name || saved.Seq != want.Seq || saved.Generation != 1 || actualDoc != wantedDoc || actualTags != wantedTags {
		return fmt.Errorf("PCS tagged creation readback differs from its request")
	}
	return nil
}
