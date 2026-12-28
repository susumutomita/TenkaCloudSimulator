package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// openSearchOptions are the options of a domain that CreateDomain and
// UpdateDomainConfig store. AccessPolicies decides requests to the domain
// endpoint; the others describe a cluster that does not exist and are only
// stored and returned.
var openSearchOptions = []string{"AccessPolicies", "AdvancedOptions", "ClusterConfig", "DomainEndpointOptions", "EBSOptions", "EncryptionAtRestOptions",
	"IPAddressType", "LogPublishingOptions", "NodeToNodeEncryptionOptions", "OffPeakWindowOptions", "SnapshotOptions", "SoftwareUpdateOptions"}

// Two members beside the official document of a domain hold what
// DescribeDomainConfig reports: when the domain was created, which a domain of
// an earlier release does not have, and the status of every changed option.
const (
	openSearchCreatedKey = "simulatorCreated"
	openSearchChangesKey = "simulatorChanges"
)

// openSearchMaxPathBytes bounds the text an access policy is matched against.
// The longest path the endpoint serves has 255 bytes of index and 512 of id.
const openSearchMaxPathBytes = 1024

// openSearchConditionKeys are the condition keys the developer guide names for
// access policies and a local request has a value for.
var openSearchConditionKeys = map[string]string{"aws:securetransport": "Bool", "aws:sourceip": "IpAddress"}

// openSearchAdvanced are the advanced options the API reference and the
// developer guide list, with the values they take.
var openSearchAdvanced = map[string]*regexp.Regexp{
	"rest.action.multi.allow_explicit_index": regexp.MustCompile(`^(true|false)$`),
	"indices.fielddata.cache.size":           regexp.MustCompile(`^([0-9]{1,2}|100)$`),
	"indices.query.bool.max_clause_count":    regexp.MustCompile(`^[1-9][0-9]{0,9}$`),
}

// openSearchPolicy reads the access policy of the domain arn as the statements
// that decide requests to its endpoint. An empty document is no policy.
func openSearchPolicy(text, arn string) ([]latticeStatement, error) {
	if text == "" {
		return nil, nil
	}
	if len(text) > 100<<10 {
		return nil, invalid("AccessPolicies is larger than the domain policy quota of 100 KiB.")
	}
	statements, err := accountPolicyStatements(text, arn+"/*", strings.Split(arn, ":")[4], openSearchConditionKeys, func(statement latticeStatement) error {
		blocks := statement.conditions["aws:sourceip"]
		everywhere := len(blocks) == 0 || slices.ContainsFunc(blocks, func(block string) bool { return addressBlock(block).Bits() == 0 })
		if !statement.deny && everywhere && slices.Contains(statement.principals, "*") {
			return errors.New("a domain without a VPC and fine-grained access control needs a restriction, by principal or by aws:SourceIp, in every Allow statement.")
		}
		for _, resource := range statement.resources {
			if !openSearchReaches(resource, arn+"/") {
				return errors.New("it decides requests to the endpoint of this domain, so every Resource must match a path below it, such as " + arn + "/*, and " + resource + " does not.")
			}
		}
		for _, action := range statement.actions {
			served := false
			for _, name := range openSearchActions {
				served = served || latticeGlob(strings.ToLower(action), strings.ToLower("es:"+name))
			}
			if !served {
				return errors.New("it decides requests to the domain endpoint only, so every Action must match one of es:ESHttpGet, ESHttpPut, ESHttpPost, ESHttpDelete, ESHttpHead and ESHttpPatch, and " + action + " does not.")
			}
		}
		return nil
	})
	if err != nil {
		return nil, invalid("AccessPolicies is not valid: %s", err)
	}
	return statements, nil
}

// openSearchReaches reports whether an IAM pattern matches a value that begins
// with prefix: a * can take the rest of any such value.
func openSearchReaches(pattern, prefix string) bool {
	for i := range len(prefix) {
		switch {
		case i == len(pattern):
			return false
		case pattern[i] == '*':
			return true
		case pattern[i] != '?' && pattern[i] != prefix[i]:
			return false
		}
	}
	return true
}

// openSearchCheckPolicy refuses an access policy in the request that could not
// be evaluated for the domain it names.
func (q *request) openSearchCheckPolicy() error {
	text, _ := q.input["AccessPolicies"].(string)
	name, _ := q.input["DomainName"].(string)
	_, err := openSearchPolicy(text, openSearchDomainARN(q.region, q.e.cfg.Account, name))
	return err
}

// openSearchDecide evaluates a request to the domain endpoint as the developer
// guide describes under "When policies collide": the identity policy of the
// caller and the access policy of the domain are joined. The guide writes the
// resource as the domain ARN followed by the OpenSearch path. source names the
// policy that decided. A missing domain has no policy, so a caller that IAM
// alone does not allow cannot tell it from a domain that refuses.
func (e *Engine) openSearchDecide(r *http.Request, target openSearchTarget, principal, action string) (decision, source string, err error) {
	arn := openSearchDomainARN(target.region, e.cfg.Account, target.domain)
	resource := arn + "/" + strings.Join(target.path, "/")
	identity, err := e.cfg.Authorize(r.Context(), principal, action, resource)
	if err != nil || identity != "allowed" && !identityOpen(identity) {
		return identity, "IAM", err // a denied caller learns nothing about the domain
	}
	seq, stored, err := openSearchDomainRecord(e.store.db, target.region, target.domain)
	var missing *fault
	if err != nil && !errors.As(err, &missing) {
		return "", "", err
	}
	var statements []latticeStatement
	if seq == target.seq {
		// An earlier release stored any text and never read it. A policy that
		// is refused today still decides nothing, as it did then.
		text, _ := stored["AccessPolicies"].(string)
		statements, _ = openSearchPolicy(text, arn)
	}
	address, _, _ := net.SplitHostPort(r.RemoteAddr)
	policy := latticeDecide(beyondBoundary(identity, statements), e.cfg.Account, principal, action, resource, map[string]string{
		"aws:securetransport": strconv.FormatBool(r.TLS != nil), "aws:sourceip": address})
	decision, source = combinedDecision(identity, policy), "IAM"
	if decision != identity {
		source = "Domain access policy"
	}
	return decision, source, nil
}

// openSearchUpdate refuses values of UpdateDomainConfig that the shapes allow
// and the official pages do not, and a dry run the simulator cannot answer.
func openSearchUpdate(input map[string]any) error {
	if err := openSearchDomain(input); err != nil {
		return err
	}
	if input["DryRunMode"] == "Verbose" {
		return invalid("DryRunMode Verbose starts a validation that DescribeDryRunProgress reports; the simulator implements Basic only.")
	}
	advanced, _ := input["AdvancedOptions"].(map[string]any)
	for name, value := range advanced {
		text, _ := value.(string)
		if values := openSearchAdvanced[name]; values == nil || !values.MatchString(text) {
			return invalid("AdvancedOptions accepts rest.action.multi.allow_explicit_index (true or false), indices.fielddata.cache.size (a percentage) and indices.query.bool.max_clause_count (a positive number).")
		}
	}
	if hour, sent := Number(lookupPath(input, "SnapshotOptions.AutomatedSnapshotStartHour")); sent && (hour < 0 || hour > 23) {
		return invalid("AutomatedSnapshotStartHour is an hour of the day, 0 to 23.")
	}
	if count, sent := Number(lookupPath(input, "ClusterConfig.InstanceCount")); sent && count < 1 {
		return invalid("InstanceCount must be at least 1.")
	}
	if count, sent := Number(lookupPath(input, "ClusterConfig.DedicatedMasterCount")); sent && (count < 3 || count == 4) {
		return invalid("DedicatedMasterCount must be greater than 2 and not 4.")
	}
	return nil
}

// openSearchConfiguration serves DescribeDomainConfig and UpdateDomainConfig.
// A change is complete when the request returns, because no node applies it.
func openSearchConfiguration(q *request) (map[string]any, error) {
	if err := q.openSearchCheckPolicy(); err != nil {
		return nil, err
	}
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if q.op.Kind == Update {
		err := q.commit(func(tx *sql.Tx) error {
			current, err := findARN(tx, r.Service, r.ARN)
			if errors.Is(err, sql.ErrNoRows) {
				return openSearchMissing("The domain %s does not exist.", r.Name)
			}
			if err != nil {
				return err
			}
			r = current
			next, changed, err := openSearchChange(r.Document, q.input, q.now())
			if err != nil {
				return err
			}
			if dry, _ := q.input["DryRun"].(bool); dry {
				out["DryRunResults"] = openSearchDryRun(changed)
				return nil
			}
			if len(changed) == 0 {
				return nil
			}
			r.Document = next
			return updateRow(tx, r)
		})
		if err != nil {
			return nil, err
		}
	}
	config := map[string]any{}
	for _, option := range append([]string{"EngineVersion"}, openSearchOptions...) {
		if value, set := r.Document[option]; set {
			config[option] = map[string]any{"Options": value, "Status": openSearchOptionStatus(r.Document, option)}
		}
	}
	out["DomainConfig"] = config
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode the OpenSearch domain configuration")
	}
	return projected.(map[string]any), nil
}

// openSearchOptionStatus is the official OptionStatus of a stored option. One
// that never changed is as old as the domain.
func openSearchOptionStatus(document map[string]any, option string) map[string]any {
	changes, _ := document[openSearchChangesKey].(map[string]any)
	if status, changed := changes[option].(map[string]any); changed {
		return status
	}
	created := document[openSearchCreatedKey]
	return map[string]any{"CreationDate": created, "UpdateDate": created, "UpdateVersion": int64(1), "State": "Active", "PendingDeletion": false}
}

// openSearchChange returns the document of a domain after UpdateDomainConfig,
// and the names of the options whose value differs afterwards. The input names
// the changes: members of an option that it leaves out keep their value.
func openSearchChange(document, input map[string]any, now time.Time) (map[string]any, []string, error) {
	next, statuses, changed := maps.Clone(document), map[string]any{}, []string{}
	before, _ := document[openSearchChangesKey].(map[string]any)
	maps.Copy(statuses, before)
	for _, option := range openSearchOptions {
		sent, present := input[option]
		if !present {
			continue
		}
		previous, set := document[option]
		value := openSearchMerged(previous, stored(sent))
		if set && openSearchText(previous) == openSearchText(value) {
			continue
		}
		at := now.Format(time.RFC3339Nano)
		status := map[string]any{"CreationDate": at, "UpdateDate": at, "UpdateVersion": int64(1), "State": "Active", "PendingDeletion": false}
		if set {
			status = maps.Clone(openSearchOptionStatus(document, option))
			version, _ := Number(status["UpdateVersion"])
			status["UpdateDate"], status["UpdateVersion"] = at, int64(version)+1
		}
		next[option], statuses[option] = value, status
		changed = append(changed, option)
	}
	next[openSearchChangesKey] = statuses
	return next, changed, openSearchKept(document, next, changed)
}

// openSearchKept refuses to undo what the official pages call final.
func openSearchKept(document, next map[string]any, changed []string) error {
	if lookupPath(document, "EncryptionAtRestOptions.Enabled") == true && slices.Contains(changed, "EncryptionAtRestOptions") {
		return invalid("EncryptionAtRestOptions cannot be modified after encryption at rest is enabled.")
	}
	for _, final := range []struct {
		path  string
		value any
	}{{"NodeToNodeEncryptionOptions.Enabled", true}, {"OffPeakWindowOptions.Enabled", true}, {"IPAddressType", "dualstack"}} {
		if lookupPath(document, final.path) == final.value && lookupPath(next, final.path) != final.value {
			return invalid("%s cannot be changed from %v.", final.path, final.value)
		}
	}
	return nil
}

func openSearchMerged(previous, sent any) any {
	before, _ := previous.(map[string]any)
	after, object := sent.(map[string]any)
	if !object {
		return sent
	}
	merged := map[string]any{}
	maps.Copy(merged, before)
	for name, value := range after {
		merged[name] = openSearchMerged(before[name], value)
	}
	return merged
}

func openSearchText(value any) string {
	raw, _ := json.Marshal(value) // stored values are JSON
	return string(raw)
}

// openSearchDryRun answers a dry run. Only what the developer guide page
// "Making configuration changes in Amazon OpenSearch Service" says about a
// single change is repeated; the deployment type of any other change is not
// predicted, because it depends on a cluster that does not exist.
func openSearchDryRun(changed []string) map[string]any {
	names := strings.Join(changed, ", ")
	switch {
	case len(changed) == 0:
		return map[string]any{"DeploymentType": "None", "Message": "The request changes no option of the domain."}
	case names == "AccessPolicies" || names == "DomainEndpointOptions" || names == "SnapshotOptions":
		return map[string]any{"DeploymentType": "DynamicUpdate", "Message": "The developer guide lists a change of " + names + " among those that usually do not cause a blue/green deployment."}
	}
	return map[string]any{"Message": "The simulator does not predict whether AWS would use a blue/green deployment to change " + names + ". Here the change is applied at once, without a deployment."}
}
