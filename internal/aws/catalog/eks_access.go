package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// eksAccessPolicies are the access policies of "Review access policy
// permissions" as read on 2026-12-13, in the page's order. The page marks the
// policies in eksServiceLinkedPolicies as designated for AWS service-linked
// roles only; access entries cannot hold service-linked roles.
var eksAccessPolicies = []string{
	"AmazonEKSAdminPolicy", "AmazonEKSClusterAdminPolicy", "AmazonEKSAdminViewPolicy", "AmazonEKSEditPolicy",
	"AmazonEKSViewPolicy", "AmazonEKSPodIdentityPolicy", "AmazonEKSSecretAdminPolicy", "AmazonEKSSecretReaderPolicy",
	"AmazonEKSAutoNodePolicy", "AmazonEKSBlockStoragePolicy", "AmazonEKSLoadBalancingPolicy", "AmazonEKSNetworkingPolicy",
	"AmazonEKSComputePolicy", "AmazonEKSBlockStorageClusterPolicy", "AmazonEKSComputeClusterPolicy",
	"AmazonEKSLoadBalancingClusterPolicy", "AmazonEKSNetworkingClusterPolicy", "AmazonEKSHybridPolicy",
	"AmazonEKSClusterInsightsPolicy", "AWSBackupFullAccessPolicyForBackup", "AWSBackupFullAccessPolicyForRestore",
	"AmazonEKSACKPolicy", "AmazonEKSArgoCDClusterPolicy", "AmazonEKSArgoCDPolicy", "AmazonEKSKROPolicy",
}

var eksServiceLinkedPolicies = []string{
	"AmazonEKSPodIdentityPolicy", "AmazonEKSBlockStoragePolicy", "AmazonEKSBlockStorageClusterPolicy",
	"AmazonEKSComputePolicy", "AmazonEKSComputeClusterPolicy", "AmazonEKSHybridPolicy", "AmazonEKSClusterInsightsPolicy",
}

// eksScopeNamespaces is a limit of the simulator. AWS documents none. Every
// request to the Kubernetes API of a cluster matches these patterns.
const eksScopeNamespaces = 100

const eksPolicyPrefix = "arn:aws:eks::aws:cluster-access-policy/"

// eksNamespace is a Kubernetes namespace name (an RFC 1123 label of at most
// 63 characters) in which "Associate access policies with access entries"
// allows wildcard characters, as in dev-*.
var eksNamespace = regexp.MustCompile(`^[a-z0-9*]([-a-z0-9*]{0,61}[a-z0-9*])?$`)

// eksReservedPrefixes may not start an access entry username or Kubernetes
// group ("Migrating existing aws-auth ConfigMap entries to access entries").
var eksReservedPrefixes = []string{"system:", "amazon:", "aws:", "eks:", "iam:"}

func eksReserved(cluster, member, value string) error {
	if value == "" {
		return eksInvalid(cluster, "%s must not be empty.", member)
	}
	if err := eksText(cluster, member, value); err != nil {
		return err
	}
	for _, prefix := range eksReservedPrefixes {
		if strings.HasPrefix(value, prefix) {
			return eksInvalid(cluster, "%s can't start with system:, amazon:, aws:, eks: or iam:.", member)
		}
	}
	return nil
}

func (q *request) eksEntryARN(cluster, principal, id string) string {
	m := eksPrincipal.FindStringSubmatch(principal)
	if m == nil {
		return fmt.Sprintf("arn:aws:eks:%s:%s:access-entry/%s/*", q.region, q.e.cfg.Account, cluster)
	}
	return fmt.Sprintf("arn:aws:eks:%s:%s:access-entry/%s/%s/%s/%s/%s", q.region, q.e.cfg.Account, cluster, m[2], m[1], m[3], id)
}

// eksEntryIdentity validates kubernetesGroups and username for an access
// entry of a type, as CreateAccessEntry and UpdateAccessEntry accept them.
func (q *request) eksEntryIdentity(cluster, kind string) error {
	if _, given := q.input["kubernetesGroups"]; given && kind != "STANDARD" {
		return eksInvalid(cluster, "kubernetesGroups can be set only on STANDARD access entries.")
	}
	if _, given := q.input["username"]; given && kind != "STANDARD" {
		return eksInvalid(cluster, "username can be set only on STANDARD access entries.")
	}
	for _, group := range eksStrings(q.input["kubernetesGroups"]) {
		if err := eksReserved(cluster, "A Kubernetes group", group); err != nil {
			return err
		}
	}
	if name, ok := q.input["username"].(string); ok {
		return eksReserved(cluster, "username", name)
	}
	return nil
}

func eksCreateAccessEntry(q *request) (map[string]any, error) {
	cluster, _ := q.input["clusterName"].(string)
	if err := eksReservedTags(cluster, q.input); err != nil {
		return nil, err
	}
	principal, _ := q.input["principalArn"].(string)
	m := eksPrincipal.FindStringSubmatch(principal)
	if m == nil {
		return nil, eksInvalid(cluster, "principalArn must be the ARN of an IAM user or role; STS session principals are not accepted.")
	}
	account, identity, roleName := m[1], m[2], m[3]
	kind, ok := q.input["type"].(string)
	if !ok {
		kind = "STANDARD"
	}
	if err := eksOneOf(cluster, "type (as simulated)", kind, "STANDARD", "EC2_LINUX", "EC2_WINDOWS"); err != nil {
		return nil, err
	}
	if kind != "STANDARD" && (identity != "role" || account != q.e.cfg.Account) {
		return nil, eksInvalid(cluster, "An access entry of type %s needs an IAM role of the cluster's account.", kind)
	}
	if strings.Contains(principal, ":role/aws-service-role/") {
		return nil, eksInvalid(cluster, "Service-linked roles are not supported for access entries.")
	}
	if err := q.eksEntryIdentity(cluster, kind); err != nil {
		return nil, err
	}
	username, ok := q.input["username"].(string)
	if !ok {
		switch {
		case kind != "STANDARD":
			username = "system:node:{{EC2PrivateDNSName}}"
		case identity == "user":
			username = principal
		default:
			username = fmt.Sprintf("arn:aws:sts::%s:assumed-role/%s/{{SessionName}}", account, roleName)
		}
	}
	id := newID("uuid", "")
	arn := q.eksEntryARN(cluster, principal, id)
	if err := q.authorize(q.eksClusterARN(cluster)); err != nil {
		return nil, err
	}
	tags, err := q.eksTagsOnCreate(arn)
	if err != nil {
		return nil, err
	}
	if kind != "STANDARD" {
		// "Create access entries": the creator of an EC2_LINUX or EC2_WINDOWS
		// entry needs iam:PassRole on the node role.
		if err := q.authorizeAction("iam:PassRole", principal); err != nil {
			return nil, err
		}
	}
	now := eksStamp(q.now())
	groups := eksAnyStrings(eksStrings(q.input["kubernetesGroups"]))
	doc := map[string]any{"clusterName": cluster, "principalArn": principal, "kubernetesGroups": groups, "accessEntryArn": arn,
		"createdAt": now, "modifiedAt": now, "username": username, "type": kind}
	var out row
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.eksPurge(tx); err != nil {
			return err
		}
		if replay, ok, err := q.eksTokenReplay(tx, cluster); err != nil || ok {
			out = replay
			return err
		}
		if err := q.eksAccessCluster(tx, cluster, true); err != nil {
			return err
		}
		if _, err := findBy(tx, "eks", q.region, "accessEntry", cluster, principal, "name"); err == nil {
			return eksInUse(cluster, "", "The specified access entry resource is already in use on this cluster.")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := countKind(tx, "eks", q.region, "accessEntry", cluster)
		if err != nil {
			return err
		}
		if n >= eksAccessEntryQuota {
			return eksLimit(cluster, "Cluster %s already has %d access entries, the Amazon EKS quota.", cluster, eksAccessEntryQuota)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		out = row{Service: "eks", Region: q.region, Kind: "accessEntry", Parent: cluster, ID: id, Name: principal, ARN: arn, Document: doc, Tags: tags, Seq: seq}
		if err := insertRow(tx, out); err != nil {
			return err
		}
		return q.eksRecordToken(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("accessEntry", out), nil
}

// eksAccessCluster requires a live cluster whose authentication mode serves
// access entries. Creation also requires it to be ACTIVE.
func (q *request) eksAccessCluster(db querier, cluster string, active bool) error {
	r, err := q.eksCluster(db, cluster)
	if err != nil {
		return err
	}
	status, _ := eksPhase(r.Document, q.now())
	if status == "DELETING" || active && status != "ACTIVE" {
		return eksState(cluster, "Cluster %s is %s; access entries need an ACTIVE cluster.", cluster, status)
	}
	access, _ := r.Document["accessConfig"].(map[string]any)
	if mode, _ := access["authenticationMode"].(string); mode != "API" && mode != "API_AND_CONFIG_MAP" {
		return eksState(cluster, "The cluster's authentication mode must be set to one of [API, API_AND_CONFIG_MAP] to perform this operation.")
	}
	return nil
}

// eksFindEntry reads an access entry by its principal ARN and authorizes the
// caller on its ARN, or on the ARN pattern of the principal when it does not
// exist, before saying whether it exists.
func (q *request) eksFindEntry(db querier) (row, error) {
	cluster, _ := q.input["clusterName"].(string)
	principal, _ := q.input["principalArn"].(string)
	r, err := findBy(db, "eks", q.region, "accessEntry", cluster, principal, "name")
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(q.eksEntryARN(cluster, principal, "*")); err != nil {
			return row{}, err
		}
		if err := q.eksAccessCluster(db, cluster, false); err != nil {
			return row{}, err
		}
		return row{}, eksMissing(cluster, "", "The specified access entry resource could not be found.")
	}
	if err != nil {
		return row{}, err
	}
	return r, q.authorize(r.ARN)
}

func eksDescribeAccessEntry(q *request) (map[string]any, error) {
	r, err := q.eksFindEntry(q.e.store.db)
	if err != nil {
		return nil, err
	}
	return q.eksOutput("accessEntry", r), nil
}

// eksEntryChange applies change to the authorized entry inside a write
// transaction, after checking that the entry was not replaced meanwhile.
func (q *request) eksEntryChange(change func(tx *sql.Tx, r *row) error) (row, error) {
	found, err := q.eksFindEntry(q.e.store.db)
	if err != nil {
		return row{}, err
	}
	var out row
	err = q.commit(func(tx *sql.Tx) error {
		r, err := findBy(tx, "eks", q.region, "accessEntry", found.Parent, found.Name, "name")
		if errors.Is(err, sql.ErrNoRows) || err == nil && r.ID != found.ID {
			return eksMissing(found.Parent, "", "The specified access entry resource could not be found.")
		}
		if err != nil {
			return err
		}
		if err := change(tx, &r); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

func eksUpdateAccessEntry(q *request) (map[string]any, error) {
	r, err := q.eksEntryChange(func(tx *sql.Tx, r *row) error {
		replay, ok, err := q.eksTokenReplay(tx, r.Parent)
		if err != nil {
			return err
		}
		if ok {
			// The same request was applied before; answer the entry as it is.
			// The fingerprint covers clusterName and principalArn, so a token
			// used for another entry was refused above as a different request.
			*r = replay
			return nil
		}
		kind, _ := r.Document["type"].(string)
		if err := q.eksEntryIdentity(r.Parent, kind); err != nil {
			return err
		}
		if _, given := q.input["kubernetesGroups"]; given {
			r.Document["kubernetesGroups"] = eksAnyStrings(eksStrings(q.input["kubernetesGroups"]))
		}
		if name, ok := q.input["username"].(string); ok {
			r.Document["username"] = name
		}
		r.Document["modifiedAt"] = eksStamp(q.now())
		if err := updateRow(tx, *r); err != nil {
			return err
		}
		r.Generation++
		return q.eksRecordToken(tx, r.ARN)
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("accessEntry", r), nil
}

func eksDeleteAccessEntry(q *request) (map[string]any, error) {
	if _, err := q.eksEntryChange(func(tx *sql.Tx, r *row) error { return deleteRow(tx, *r) }); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func eksListAccessEntries(q *request) (map[string]any, error) {
	cluster, _ := q.input["clusterName"].(string)
	policy, filtered := q.input["associatedPolicyArn"].(string)
	if filtered && !slices.Contains(eksAccessPolicies, strings.TrimPrefix(policy, eksPolicyPrefix)) {
		return nil, eksInvalid(cluster, "associatedPolicyArn must be the ARN of an access policy that ListAccessPolicies returns.")
	}
	if err := q.authorize(q.eksClusterARN(cluster)); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := q.eksAccessCluster(tx, cluster, false); err != nil {
		return nil, err
	}
	rows, err := list(tx, "eks", q.region, "accessEntry", cluster)
	if err != nil {
		return nil, err
	}
	var kept []row
	var seqs []int64
	for _, r := range rows {
		if filtered {
			var n int
			if err := tx.QueryRow("SELECT count(*) FROM aws_eks_access_policies WHERE entry=? AND policy=?", r.ARN, policy).Scan(&n); err != nil {
				return nil, err
			}
			if n == 0 {
				continue
			}
		}
		kept, seqs = append(kept, r), append(seqs, r.Seq)
	}
	from, to, next, err := q.eksPage(seqs, cluster+"\x00"+policy)
	if err != nil {
		return nil, err
	}
	principals := []any{}
	for _, r := range kept[from:to] {
		principals = append(principals, r.Name)
	}
	out := map[string]any{"accessEntries": principals}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

func eksListAccessPolicies(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	seqs := make([]int64, len(eksAccessPolicies))
	for i := range seqs {
		seqs[i] = int64(i + 1)
	}
	from, to, next, err := q.eksPage(seqs, "")
	if err != nil {
		return nil, err
	}
	policies := []any{}
	for _, name := range eksAccessPolicies[from:to] {
		policies = append(policies, map[string]any{"name": name, "arn": eksPolicyPrefix + name})
	}
	out := map[string]any{"accessPolicies": policies}
	if next != "" {
		out["nextToken"] = next
	}
	return out, nil
}

// eksScope validates an access scope as AssociateAccessPolicy documents it.
func eksScope(cluster string, scope map[string]any) (map[string]any, error) {
	kind, _ := scope["type"].(string)
	namespaces := eksStrings(scope["namespaces"])
	switch kind {
	case "cluster":
		if len(namespaces) > 0 {
			return nil, eksInvalid(cluster, "namespaces can be given only with the namespace scope type.")
		}
		return map[string]any{"type": "cluster", "namespaces": []any{}}, nil
	case "namespace":
		if len(namespaces) == 0 {
			return nil, eksInvalid(cluster, "A namespace scope needs at least one namespace.")
		}
		if len(namespaces) > eksScopeNamespaces {
			return nil, eksInvalid(cluster, "The simulator allows at most %d namespaces in an access scope.", eksScopeNamespaces)
		}
		for _, name := range namespaces {
			if !eksNamespace.MatchString(name) {
				return nil, eksInvalid(cluster, "%q is not a Kubernetes namespace name (lowercase letters, digits and hyphens, at most 63 characters, with * as a wildcard).", name)
			}
		}
		return map[string]any{"type": "namespace", "namespaces": eksAnyStrings(namespaces)}, nil
	}
	return nil, eksInvalid(cluster, "accessScope type must be cluster or namespace.")
}

func eksAssociateAccessPolicy(q *request) (map[string]any, error) {
	cluster, _ := q.input["clusterName"].(string)
	policy, _ := q.input["policyArn"].(string)
	name, known := strings.CutPrefix(policy, eksPolicyPrefix)
	if !known || !slices.Contains(eksAccessPolicies, name) {
		return nil, eksInvalid(cluster, "policyArn must be the ARN of an access policy that ListAccessPolicies returns.")
	}
	if slices.Contains(eksServiceLinkedPolicies, name) {
		return nil, eksInvalid(cluster, "%s is designated for AWS service-linked roles only.", name)
	}
	given, _ := q.input["accessScope"].(map[string]any)
	scope, err := eksScope(cluster, given)
	if err != nil {
		return nil, err
	}
	text, err := json.Marshal(scope)
	if err != nil {
		return nil, err
	}
	var associated, modified int64
	r, err := q.eksEntryChange(func(tx *sql.Tx, r *row) error {
		if r.Document["type"] != "STANDARD" {
			return eksInvalid(r.Parent, "Access policies can be associated only with STANDARD access entries.")
		}
		now := q.now().UnixMilli()
		// Associating a policy again changes its scope ("Associate access
		// policies with access entries"); associatedAt stays.
		return tx.QueryRow(`INSERT INTO aws_eks_access_policies(entry,policy,scope,associated,modified) VALUES(?,?,?,?,?)
			ON CONFLICT(entry,policy) DO UPDATE SET scope=excluded.scope, modified=excluded.modified
			RETURNING associated, modified`, r.ARN, policy, string(text), now, now).Scan(&associated, &modified)
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"clusterName": cluster, "principalArn": r.Name,
		"associatedAccessPolicy": eksAssociation(policy, scope, associated, modified)}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	return projected.(map[string]any), nil
}

func eksAssociation(policy string, scope map[string]any, associated, modified int64) map[string]any {
	return map[string]any{"policyArn": policy, "accessScope": scope,
		"associatedAt": eksStamp(time.UnixMilli(associated)), "modifiedAt": eksStamp(time.UnixMilli(modified))}
}

func eksDisassociateAccessPolicy(q *request) (map[string]any, error) {
	policy, _ := q.input["policyArn"].(string)
	_, err := q.eksEntryChange(func(tx *sql.Tx, r *row) error {
		result, err := tx.Exec("DELETE FROM aws_eks_access_policies WHERE entry=? AND policy=?", r.ARN, policy)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return eksMissing(r.Parent, "", "The access policy %s is not associated with this access entry.", policy)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func eksListAssociatedAccessPolicies(q *request) (map[string]any, error) {
	r, err := q.eksFindEntry(q.e.store.db)
	if err != nil {
		return nil, err
	}
	// An entry deleted after this read has no associations left: the list is
	// then empty, never an error.
	rows, err := q.e.store.db.Query("SELECT rowid, policy, scope, associated, modified FROM aws_eks_access_policies WHERE entry=? ORDER BY rowid", r.ARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seqs []int64
	var items []any
	for rows.Next() {
		var seq, associated, modified int64
		var policy, text string
		if err := rows.Scan(&seq, &policy, &text, &associated, &modified); err != nil {
			return nil, err
		}
		var scope map[string]any
		if err := json.Unmarshal([]byte(text), &scope); err != nil {
			return nil, errors.New("stored EKS access scope is corrupt; preserved for explicit repair")
		}
		seqs, items = append(seqs, seq), append(items, eksAssociation(policy, scope, associated, modified))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	from, to, next, err := q.eksPage(seqs, r.ARN)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"clusterName": r.Parent, "principalArn": r.Name, "associatedAccessPolicies": append([]any{}, items[from:to]...)}
	if next != "" {
		out["nextToken"] = next
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	return projected.(map[string]any), nil
}
