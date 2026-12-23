package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Aurora DSQL keeps cluster records in the shared catalog table, so records
// written before the lifecycle existed keep working. Resource policies and
// client-token receipts have their own tables.
const dsqlSchema = `
CREATE TABLE IF NOT EXISTS aws_dsql_policies(
 region TEXT NOT NULL, cluster TEXT NOT NULL, policy TEXT NOT NULL,
 version INTEGER NOT NULL CHECK(version>=1), present INTEGER NOT NULL CHECK(present IN (0,1)),
 PRIMARY KEY(region,cluster));
CREATE TABLE IF NOT EXISTS aws_dsql_receipts(
 region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, result TEXT NOT NULL, created INTEGER NOT NULL,
 PRIMARY KEY(region,operation,token));`

const (
	// dsqlSettleInterval is how long one asynchronous step takes on the engine
	// clock. AWS documents no duration; two seconds is the official waiter delay.
	dsqlSettleInterval = 2 * time.Second
	// Private document members. Outputs are projected through the official
	// shapes, which have neither member, so they never reach a client.
	dsqlSettleAt = "simulatorSettleAt"
	dsqlSettleTo = "simulatorSettleTo"
)

// dsqlError carries the members the official error shapes require besides the
// message: a validation reason, or the missing or conflicting resource.
type dsqlError struct {
	*fault
	reason, resourceID, resourceType string
}

func (e *dsqlError) Unwrap() error { return e.fault }

func dsqlInvalid(format string, args ...any) error {
	return &dsqlError{fault: invalid(format, args...), reason: "fieldValidationFailed"}
}

func dsqlMissing(id, resourceType, message string) error {
	return &dsqlError{fault: &fault{kind: "notfound", message: message}, resourceID: id, resourceType: resourceType}
}

func dsqlConflict(id, format string, args ...any) error {
	return &dsqlError{fault: &fault{kind: "conflict", message: fmt.Sprintf(format, args...)}, resourceID: id, resourceType: "cluster"}
}

// writeDSQLError adds the modeled members to the three errors that have them.
func writeDSQLError(w http.ResponseWriter, model *Model, code string, status int, message string, err error) bool {
	body := map[string]any{"message": message}
	var detail *dsqlError
	errors.As(err, &detail)
	switch {
	case code == "ValidationException":
		// other is the modeled general reason for refusals of the shared engine.
		body["reason"] = "other"
		if detail != nil && detail.reason != "" {
			body["reason"] = detail.reason
		}
	case detail != nil && detail.resourceID != "" && (code == "ResourceNotFoundException" || code == "ConflictException"):
		body["resourceId"], body["resourceType"] = detail.resourceID, detail.resourceType
	default:
		return false
	}
	w.Header().Set("X-Amzn-ErrorType", code)
	w.Header().Set("Content-Type", contentType(model))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
	return true
}

// dsqlWorkflow serves every Aurora DSQL operation. Due lifecycle steps are
// applied first, so each request sees the state the engine clock implies.
func (q *request) dsqlWorkflow() (map[string]any, error) {
	if err := q.dsqlSettleDue(); err != nil {
		return nil, err
	}
	out, err := q.dsqlDispatch()
	var f *fault
	var detail *dsqlError
	if errors.As(err, &f) && f.kind == "notfound" && !errors.As(err, &detail) {
		// Reads and tag operations of the shared engine name no resource.
		return nil, &dsqlError{fault: f, resourceID: q.identifier(), resourceType: "cluster"}
	}
	return out, err
}

func (q *request) dsqlDispatch() (map[string]any, error) {
	switch q.op.Name {
	case "CreateCluster":
		return q.dsqlCreate()
	case "UpdateCluster":
		return q.dsqlUpdate()
	case "DeleteCluster":
		return q.dsqlDelete()
	case "PutClusterPolicy":
		return q.dsqlPutPolicy()
	case "GetClusterPolicy":
		return q.dsqlGetPolicy()
	case "DeleteClusterPolicy":
		return q.dsqlDeletePolicy()
	case "GetCluster":
		return q.read()
	case "ListClusters":
		return q.list()
	case "ListTagsForResource":
		return q.listTags()
	}
	return q.tag()
}

func dsqlSchedule(doc map[string]any, at time.Time, to string) {
	doc[dsqlSettleAt], doc[dsqlSettleTo] = at.Format(time.RFC3339Nano), to
}

// dsqlAdvance applies every step of one cluster document that is due at now.
// It reports whether the document changed and whether the record has ended.
func dsqlAdvance(doc map[string]any, now time.Time) (changed, gone bool) {
	for {
		text, _ := doc[dsqlSettleAt].(string)
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			// A record written before the lifecycle existed is CREATING with no
			// scheduled step; its creation finished long ago.
			if doc["status"] != "CREATING" {
				return changed, false
			}
			doc["status"] = "ACTIVE"
			return true, false
		}
		if now.Before(at) {
			return changed, false
		}
		to, _ := doc[dsqlSettleTo].(string)
		if to == "DELETED" {
			return true, true
		}
		delete(doc, dsqlSettleAt)
		delete(doc, dsqlSettleTo)
		if enc, ok := doc["encryptionDetails"].(map[string]any); ok && enc["encryptionStatus"] == "UPDATING" {
			enc["encryptionStatus"] = "ENABLED"
		}
		if to != "" {
			doc["status"] = to
		}
		if to == "DELETING" {
			dsqlSchedule(doc, at.Add(dsqlSettleInterval), "DELETED")
		}
		changed = true
	}
}

func dsqlGone(q *request, _ querier, r row) (bool, error) {
	_, gone := dsqlAdvance(cloneDocument(r.Document), q.now())
	return gone, nil
}

// dsqlSettleDue writes the due steps of every cluster in every Region, because
// peered clusters move together. It opens no transaction when nothing is due.
func (q *request) dsqlSettleDue() error {
	now := q.now()
	rows, err := listKind(q.e.store.db, "dsql", "cluster")
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(rows, func(r row) bool { changed, _ := dsqlAdvance(r.Document, now); return changed }) {
		return nil
	}
	return q.commit(func(tx *sql.Tx) error {
		rows, err := listKind(tx, "dsql", "cluster")
		if err != nil {
			return err
		}
		for _, r := range rows {
			changed, gone := dsqlAdvance(r.Document, now)
			switch {
			case gone:
				if err := deleteRow(tx, r); err != nil {
					return err
				}
				if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_dsql_policies WHERE region=? AND cluster=?", r.Region, r.ID); err != nil {
					return err
				}
			case changed:
				if err := updateRow(tx, r); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// dsqlChange runs one state change in a transaction. A client token replays
// the stored result of the same request and conflicts with a different one.
func (q *request) dsqlChange(change func(*sql.Tx) (map[string]any, error)) (map[string]any, error) {
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) (err error) {
		out, err = q.dsqlOnce(tx, change)
		return err
	})
	return out, err
}

// dsqlOnce applies the client token of the request inside its transaction.
func (q *request) dsqlOnce(tx *sql.Tx, change func(*sql.Tx) (map[string]any, error)) (map[string]any, error) {
	token, _ := q.input["clientToken"].(string)
	digest := fingerprint(q.input, "clientToken")
	created := q.now().Unix()
	if token != "" {
		var saved, raw string
		err := tx.QueryRowContext(q.ctx, "SELECT fingerprint,result FROM aws_dsql_receipts WHERE region=? AND operation=? AND token=? AND created>?", q.region, q.op.Name, token, created-idempotencyLifetime).Scan(&saved, &raw)
		if err == nil && saved != digest {
			return nil, dsqlConflict("", "The client token was already used with different parameters.")
		}
		if err == nil {
			var replayed map[string]any
			err = json.Unmarshal([]byte(raw), &replayed)
			return replayed, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	out, err := change(tx)
	if err != nil || token == "" {
		return out, err
	}
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_dsql_receipts WHERE created<=?", created-idempotencyLifetime); err != nil {
		return nil, err
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_dsql_receipts").Scan(&n); err != nil {
		return nil, err
	}
	if n >= maxIdempotencyRows {
		return nil, &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return out, exactlyOne(tx.ExecContext(q.ctx, "INSERT OR REPLACE INTO aws_dsql_receipts VALUES(?,?,?,?,?,?)", q.region, q.op.Name, token, digest, string(raw), created))
}

func (q *request) dsqlARN(id string) string { return q.formatARN(q.resource(), id, id, nil) }

// dsqlPermit evaluates further actions the official model documents for the
// request. Each is evaluated before the state it concerns is read.
func (q *request) dsqlPermit(action string, arns ...string) error {
	for _, arn := range arns {
		if err := q.authorizeAction("dsql:"+action, arn); err != nil {
			return err
		}
	}
	return nil
}

// dsqlTarget authorizes the operation on the identifier's ARN and only then
// reads the record, so a denied caller cannot learn whether it exists.
func (q *request) dsqlTarget() (row, error) {
	id, _ := q.input["identifier"].(string)
	if err := q.dsqlPermit(q.op.Name, q.dsqlARN(id)); err != nil {
		return row{}, err
	}
	return q.dsqlFind(q.e.store.db, id)
}

func (q *request) dsqlFind(db querier, id string) (row, error) {
	r, err := find(db, "dsql", q.region, "cluster", "", id)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, dsqlMissing(id, "cluster", "The cluster "+id+" does not exist.")
	}
	return r, err
}

// dsqlInCluster authorizes the operation and then reads the cluster inside the
// transaction of the change. The resource policy lies outside the cluster
// record, so the record's generation does not guard it: read before the
// transaction, the cluster could be removed by the lifecycle step of a
// concurrent request, and a policy would be stored for a cluster that is gone.
func (q *request) dsqlInCluster(change func(*sql.Tx, row) (map[string]any, error)) (map[string]any, error) {
	id, _ := q.input["identifier"].(string)
	if err := q.dsqlPermit(q.op.Name, q.dsqlARN(id)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.dsqlFind(tx, id)
		if err != nil {
			return err
		}
		out, err = change(tx, r)
		return err
	})
	return out, err
}

func (q *request) dsqlOutput(r row) map[string]any {
	r.Document["identifier"], r.Document["arn"] = r.ID, r.ARN
	return q.output(r, nil)
}

// dsqlEncryption resolves kmsEncryptionKey. A customer managed key must be an
// enabled key of this account and Region in the native KMS service.
func (q *request) dsqlEncryption(tx *sql.Tx, key, status string) (map[string]any, error) {
	if key == "AWS_OWNED_KMS_KEY" {
		return map[string]any{"encryptionType": key, "encryptionStatus": "ENABLED"}, nil
	}
	if strings.Contains(key, "alias/") {
		return nil, dsqlInvalid("The simulator does not resolve KMS aliases for kmsEncryptionKey; pass a key ID or a key ARN.")
	}
	if q.e.cfg.KMSKey == nil {
		return nil, dsqlInvalid("Customer managed keys need the native KMS service, which is not connected; use AWS_OWNED_KMS_KEY.")
	}
	arn, exists, enabled, err := q.e.cfg.KMSKey(q.ctx, tx, q.region, key)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, dsqlInvalid("The KMS key %s does not exist in account %s and Region %s.", key, q.e.cfg.Account, q.region)
	}
	if !enabled {
		return nil, dsqlInvalid("The KMS key %s is disabled or pending deletion.", key)
	}
	return map[string]any{"encryptionType": "CUSTOMER_MANAGED_KMS_KEY", "kmsKeyArn": arn, "encryptionStatus": status}, nil
}

// dsqlRegional is the multiRegionProperties member of a request. peers holds
// the named cluster ARNs other than the cluster itself.
type dsqlRegional struct {
	set, witnessSet, peersSet bool
	witness                   string
	peers                     []string
}

func (q *request) dsqlRegionalInput(own string) (dsqlRegional, error) {
	raw, ok := q.input["multiRegionProperties"].(map[string]any)
	if !ok {
		return dsqlRegional{}, nil
	}
	m := dsqlRegional{set: true}
	if m.witness, m.witnessSet = raw["witnessRegion"].(string); m.witnessSet {
		if !slices.Contains(q.e.cfg.Regions, m.witness) {
			return m, dsqlInvalid("witnessRegion %s is not a simulator Region (%s).", m.witness, strings.Join(q.e.cfg.Regions, ", "))
		}
		if m.witness == q.region {
			return m, dsqlInvalid("witnessRegion cannot be the cluster's own Region %s.", q.region)
		}
	}
	list, ok := raw["clusters"].([]any)
	m.peersSet = ok
	for _, item := range list {
		arn, _ := item.(string)
		if arn == own {
			continue
		}
		parts := strings.Split(arn, ":")
		if len(parts) != 6 || parts[1] != "aws" || parts[4] != q.e.cfg.Account || !slices.Contains(q.e.cfg.Regions, parts[3]) {
			return m, dsqlInvalid("The peer %s must be a cluster ARN of account %s in a simulator Region.", arn, q.e.cfg.Account)
		}
		if parts[3] == q.region {
			return m, dsqlInvalid("The peer %s must be in another Region than %s.", arn, q.region)
		}
		if !slices.Contains(m.peers, arn) {
			m.peers = append(m.peers, arn)
		}
	}
	if len(m.peers) > 1 {
		return m, dsqlInvalid("The simulator peers exactly two clusters; name one peer cluster.")
	}
	if !m.witnessSet && !m.peersSet {
		return m, dsqlInvalid("multiRegionProperties needs witnessRegion or clusters.")
	}
	return m, nil
}

// dsqlNamedPeers returns the peer ARNs a stored cluster names and its witness.
func dsqlNamedPeers(r row) (string, []string) {
	stored, _ := r.Document["multiRegionProperties"].(map[string]any)
	witness, _ := stored["witnessRegion"].(string)
	var peers []string
	list, _ := stored["clusters"].([]any)
	for _, item := range list {
		if arn, _ := item.(string); arn != r.ARN {
			peers = append(peers, arn)
		}
	}
	return witness, peers
}

func dsqlSetRegional(r row, witness string, peers []string) {
	clusters := []any{r.ARN}
	for _, peer := range peers {
		clusters = append(clusters, peer)
	}
	r.Document["multiRegionProperties"] = map[string]any{"witnessRegion": witness, "clusters": clusters}
}

// dsqlPeer reads a named peer inside the transaction and applies the peering
// rules: it exists, waits for setup, shares the witness and names nobody but
// this cluster. No cluster lies in its own witness Region, so a shared witness
// also makes the two peer Regions and the witness three different Regions.
func dsqlPeer(tx *sql.Tx, own, witness, peerARN string) (row, error) {
	peer, err := findARN(tx, "dsql", peerARN)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, dsqlMissing(peerARN, "cluster", "The peer cluster "+peerARN+" does not exist.")
	}
	if err != nil {
		return row{}, err
	}
	peerWitness, named := dsqlNamedPeers(peer)
	switch {
	case peer.Document["status"] != "PENDING_SETUP":
		return row{}, dsqlInvalid("The peer cluster %s is not in PENDING_SETUP.", peerARN)
	case peerWitness != witness:
		return row{}, dsqlInvalid("The peer cluster %s uses witness Region %s, not %s.", peerARN, peerWitness, witness)
	case len(named) > 0 && named[0] != own:
		return row{}, dsqlInvalid("The peer cluster %s already names another peer.", peerARN)
	}
	return peer, nil
}

func (q *request) dsqlCreate() (map[string]any, error) {
	res := q.resource()
	id, err := newID(res.ID, "")
	if err != nil {
		return nil, err
	}
	r := row{Service: "dsql", Region: q.region, Kind: res.Kind, ID: id, Name: id, ARN: q.dsqlARN(id), Tags: map[string]string{}}
	if err := q.dsqlPermit("CreateCluster", r.ARN); err != nil {
		return nil, err
	}
	supplied, _ := q.input["tags"].(map[string]any)
	for key, value := range supplied {
		r.Tags[key], _ = value.(string)
	}
	if len(r.Tags) > maxTagsPerResource {
		return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	if len(r.Tags) > 0 {
		if err := q.dsqlPermit("TagResource", r.ARN); err != nil {
			return nil, err
		}
	}
	regional, err := q.dsqlRegionalInput(r.ARN)
	if err != nil {
		return nil, err
	}
	if regional.set {
		if !regional.witnessSet {
			return nil, dsqlInvalid("CreateCluster needs multiRegionProperties.witnessRegion to create a multi-Region cluster.")
		}
		if err := q.dsqlPermit("PutMultiRegionProperties", r.ARN); err != nil {
			return nil, err
		}
		if err := q.dsqlPermit("PutWitnessRegion", r.ARN); err != nil {
			return nil, err
		}
		if len(regional.peers) > 0 {
			if err := q.dsqlPermit("AddPeerCluster", append([]string{r.ARN}, regional.peers...)...); err != nil {
				return nil, err
			}
		}
	}
	policy, hasPolicy := q.input["policy"].(string)
	bypass, hasBypass := q.input["bypassPolicyLockoutSafetyCheck"].(bool)
	if hasBypass && !hasPolicy {
		return nil, dsqlInvalid("bypassPolicyLockoutSafetyCheck needs a policy.")
	}
	if hasPolicy {
		if err := q.dsqlPermit("PutClusterPolicy", r.ARN); err != nil {
			return nil, err
		}
		if err := q.dsqlCheckPolicy(policy, r.ARN, bypass); err != nil {
			return nil, err
		}
	}
	protected, sent := q.input["deletionProtectionEnabled"].(bool)
	now := q.now()
	r.Document = map[string]any{"identifier": id, "arn": r.ARN, "status": "CREATING", "creationTime": now.Format(time.RFC3339Nano),
		// Deletion protection is on unless the request turns it off.
		"deletionProtectionEnabled": protected || !sent}
	return q.dsqlChange(func(tx *sql.Tx) (map[string]any, error) {
		key, ok := q.input["kmsEncryptionKey"].(string)
		if !ok {
			key = "AWS_OWNED_KMS_KEY"
		}
		enc, err := q.dsqlEncryption(tx, key, "ENABLED")
		if err != nil {
			return nil, err
		}
		r.Document["encryptionDetails"] = enc
		if regional.set {
			for _, peer := range regional.peers {
				if _, err := dsqlPeer(tx, r.ARN, regional.witness, peer); err != nil {
					return nil, err
				}
			}
			// The peer cannot name a cluster that did not exist, so the new
			// cluster waits until UpdateCluster on the peer names it.
			r.Document["status"] = "PENDING_SETUP"
			dsqlSetRegional(r, regional.witness, regional.peers)
		} else {
			dsqlSchedule(r.Document, now.Add(dsqlSettleInterval), "ACTIVE")
		}
		if err := insertNewResource(tx, res, &r, nil); err != nil {
			return nil, err
		}
		if hasPolicy {
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_dsql_policies VALUES(?,?,?,1,1)", q.region, id, policy); err != nil {
				return nil, err
			}
		}
		return q.dsqlOutput(r), nil
	})
}

func (q *request) dsqlUpdate() (map[string]any, error) {
	r, err := q.dsqlTarget()
	if err != nil {
		return nil, err
	}
	protected, protectionSent := q.input["deletionProtectionEnabled"].(bool)
	key, keySent := q.input["kmsEncryptionKey"].(string)
	regional, err := q.dsqlRegionalInput(r.ARN)
	if err != nil {
		return nil, err
	}
	if !protectionSent && !keySent && !regional.set {
		return nil, dsqlInvalid("UpdateCluster needs deletionProtectionEnabled, kmsEncryptionKey or multiRegionProperties.")
	}
	witness, named := dsqlNamedPeers(r)
	if regional.set {
		if err := q.dsqlPermit("PutMultiRegionProperties", r.ARN); err != nil {
			return nil, err
		}
		if regional.witnessSet {
			if err := q.dsqlPermit("PutWitnessRegion", r.ARN); err != nil {
				return nil, err
			}
			witness = regional.witness
		}
		if regional.peersSet {
			for _, peer := range regional.peers {
				if !slices.Contains(named, peer) {
					if err := q.dsqlPermit("AddPeerCluster", r.ARN, peer); err != nil {
						return nil, err
					}
				}
			}
			// The official permission list names only the removed peer as the
			// resource of dsql:RemovePeerCluster.
			for _, peer := range named {
				if !slices.Contains(regional.peers, peer) {
					if err := q.dsqlPermit("RemovePeerCluster", peer); err != nil {
						return nil, err
					}
				}
			}
			named = regional.peers
		}
	}
	return q.dsqlChange(func(tx *sql.Tx) (map[string]any, error) {
		status, _ := r.Document["status"].(string)
		switch status {
		case "CREATING", "UPDATING":
			return nil, dsqlConflict(r.ID, "The cluster %s is %s; wait until it is ACTIVE.", r.ID, status)
		case "DELETING", "PENDING_DELETE":
			return nil, dsqlConflict(r.ID, "The cluster %s is being deleted.", r.ID)
		}
		now := q.now()
		if protectionSent {
			r.Document["deletionProtectionEnabled"] = protected
		}
		if keySent {
			enc, err := q.dsqlEncryption(tx, key, "UPDATING")
			if err != nil {
				return nil, err
			}
			r.Document["encryptionDetails"] = enc
			dsqlSchedule(r.Document, now.Add(dsqlSettleInterval), "")
		}
		if status == "ACTIVE" {
			if regional.set {
				return nil, dsqlInvalid("multiRegionProperties can change only while the cluster is in PENDING_SETUP.")
			}
			r.Document["status"] = "UPDATING"
			dsqlSchedule(r.Document, now.Add(dsqlSettleInterval), "ACTIVE")
			return q.dsqlOutput(r), updateRow(tx, r)
		}
		// PENDING_SETUP: the cluster stays there until both clusters name each other.
		if !regional.set {
			return q.dsqlOutput(r), updateRow(tx, r)
		}
		dsqlSetRegional(r, witness, named)
		for _, arn := range named {
			peer, err := dsqlPeer(tx, r.ARN, witness, arn)
			if err != nil {
				return nil, err
			}
			if _, back := dsqlNamedPeers(peer); len(back) == 0 {
				continue
			}
			for _, half := range []row{r, peer} {
				half.Document["status"] = "CREATING"
				dsqlSchedule(half.Document, now.Add(dsqlSettleInterval), "ACTIVE")
			}
			if err := updateRow(tx, peer); err != nil {
				return nil, err
			}
		}
		return q.dsqlOutput(r), updateRow(tx, r)
	})
}

func (q *request) dsqlDelete() (map[string]any, error) {
	r, err := q.dsqlTarget()
	if err != nil {
		return nil, err
	}
	return q.dsqlChange(func(tx *sql.Tx) (map[string]any, error) {
		status, _ := r.Document["status"].(string)
		switch {
		case status == "DELETING" || status == "PENDING_DELETE":
			return q.dsqlOutput(r), nil
		case status == "CREATING" || status == "UPDATING":
			return nil, dsqlConflict(r.ID, "The cluster %s is %s; wait until it is ACTIVE.", r.ID, status)
		case r.Document["deletionProtectionEnabled"] == true:
			return nil, &dsqlError{fault: invalid("The cluster %s has deletion protection enabled; turn it off with UpdateCluster first.", r.ID), reason: "deletionProtectionEnabled"}
		}
		now := q.now()
		r.Document["status"] = "DELETING"
		dsqlSchedule(r.Document, now.Add(dsqlSettleInterval), "DELETED")
		if _, named := dsqlNamedPeers(r); status == "ACTIVE" && len(named) > 0 {
			peer, err := findARN(tx, "dsql", named[0])
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if err == nil {
				// A peered cluster waits for its peer. Both leave together.
				r.Document["status"] = "PENDING_DELETE"
				delete(r.Document, dsqlSettleAt)
				delete(r.Document, dsqlSettleTo)
				if peer.Document["status"] == "PENDING_DELETE" {
					dsqlSchedule(r.Document, now.Add(dsqlSettleInterval), "DELETING")
					dsqlSchedule(peer.Document, now.Add(dsqlSettleInterval), "DELETING")
					if err := updateRow(tx, peer); err != nil {
						return nil, err
					}
				}
			}
		}
		return q.dsqlOutput(r), updateRow(tx, r)
	})
}
