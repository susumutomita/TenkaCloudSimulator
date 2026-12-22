package aws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// A stack-owned CloudFront control-plane record. No request evaluation is
// provided by this group, and no regional WebACL can use this path.
type stackEdgeACL struct {
	summary WAFSummary
	config  map[string]any
	logging map[string]any
}

func edgeNumbers(v any) error {
	switch value := v.(type) {
	case map[string]any:
		for field, child := range value {
			switch field {
			case "Priority", "EvaluationWindowSec", "Limit":
				n, err := strconv.ParseUint(stringValue(child), 10, 64)
				if err != nil {
					return errors.New("invalid numeric WAF field")
				}
				value[field] = json.Number(strconv.FormatUint(n, 10))
			default:
				if err := edgeNumbers(child); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, child := range value {
			if err := edgeNumbers(child); err != nil {
				return err
			}
		}
	}
	return nil
}

// The stack mutex owns admission, name uniqueness and publication of native
// resources. Until all providers commit, the plan is invisible to WAF reads.
func (rs *routedStacks) prepareEdge(p *routedPlan, refs, attrs map[string]string) error {
	p.acls = make(map[string]*stackEdgeACL)
	for _, leaf := range p.aclSpecs {
		v, err := resolve(leaf.Properties, refs, attrs)
		config := object(v)
		if err != nil || config == nil {
			return errors.New("cannot resolve edge policy")
		}
		capacity, err := validateEdgeWebACL(config)
		if err != nil || edgeNumbers(config) != nil {
			return errors.New("invalid edge policy or unsupported rule version")
		}
		name := stringValue(config["Name"])
		if name == "" {
			suffix, err := wafNewID()
			if err != nil {
				return errors.New("cannot allocate policy name")
			}
			name = "acl-" + suffix
			config["Name"] = name
		}
		for _, other := range rs.plans {
			if _, ok := other.acls[name]; ok {
				return errors.New("edge policy already exists")
			}
		}
		id, err := wafNewID()
		if err != nil {
			return errors.New("unable to allocate edge policy")
		}
		token, err := wafNewID()
		if err != nil {
			return errors.New("unable to allocate edge policy lock")
		}
		arn := fmt.Sprintf("arn:aws:wafv2:us-east-1:%s:global/webacl/%s/%s", refs["AWS::AccountId"], name, id)
		summary := WAFSummary{Name: name, ID: id, ARN: arn, Description: stringValue(config["Description"]), LockToken: token}
		delete(config, "Scope")
		config["Id"], config["ARN"], config["Capacity"] = id, arn, capacity
		p.acls[name] = &stackEdgeACL{summary: summary, config: config}
		refs[leaf.LogicalID] = name + "|" + id + "|CLOUDFRONT"
		attrs[leaf.LogicalID+".Arn"] = arn
		p.physical[leaf.LogicalID] = refs[leaf.LogicalID]
	}
	p.outputs = make(map[string]string)
	for key, expression := range p.outputSpecs {
		v, err := resolve(expression, refs, attrs)
		if err != nil || stringValue(v) == "" {
			return errors.New("cannot resolve edge stack output")
		}
		p.outputs[key] = stringValue(v)
	}
	return nil
}

func (p *routedPlan) edgeOwner(arn string) *stackEdgeACL {
	for _, acl := range p.acls {
		if acl.summary.ARN == arn {
			return acl
		}
	}
	return nil
}

func (rs *routedStacks) serveEdge(ctx context.Context, w http.ResponseWriter, region, op string, body []byte) bool {
	var req map[string]any
	if wafDecode(body, &req) != nil || req == nil {
		wafHTTPError(w, wafInvalid("Invalid WAF request."))
		return true
	}
	arn := stringValue(req["ResourceArn"])
	// All global control-plane calls have one owner. Never forward unsupported
	// mutations to another WAF store. Regional requests stay delegated.
	if req["Scope"] != "CLOUDFRONT" && !strings.Contains(arn, ":global/") &&
		!strings.Contains(stringValue(req["WebACLArn"]), ":global/") &&
		!strings.Contains(stringValue(req["RuleGroupArn"]), ":global/") &&
		!strings.Contains(stringValue(req["ResourceARN"]), ":global/") &&
		!strings.Contains(stringValue(object(req["LoggingConfiguration"])["ResourceArn"]), ":global/") {
		return false
	}
	w.Header().Set("X-Simulator-AWS-Backend", "tenka")
	if region != "us-east-1" {
		wafHTTPError(w, wafInvalid("CLOUDFRONT requires us-east-1."))
		return true
	}
	release, err := rs.mu.read(ctx)
	if err != nil {
		wafHTTPError(w, ssmFailure{"WAFUnavailableEntityException", "A stack with web ACLs is still changing. Retry later."})
		return true
	}
	defer release()
	available := map[string]*stackEdgeACL{}
	for _, p := range rs.plans {
		if p.created != "" && !p.failed {
			maps.Copy(available, p.acls)
		}
	}
	missing := ssmFailure{"WAFNonexistentItemException", "Web ACL or logging configuration does not exist."}
	switch op {
	case "ListWebACLs":
		if req["Scope"] != "CLOUDFRONT" || len(req) != 1 || len(available) > 100 {
			wafHTTPError(w, wafInvalid("Only a single unfiltered page is supported."))
			break
		}
		entries := make([]WAFSummary, 0, len(available))
		for _, key := range slices.Sorted(maps.Keys(available)) {
			entries = append(entries, available[key].summary)
		}
		ssmJSON(w, 200, map[string]any{"WebACLs": entries})
	case "GetWebACL":
		if req["Scope"] != "CLOUDFRONT" || len(req) != 3 || stringValue(req["Name"]) == "" || stringValue(req["Id"]) == "" {
			wafHTTPError(w, wafInvalid("Specify Name, Id and Scope."))
			break
		}
		acl := available[stringValue(req["Name"])]
		if acl == nil || acl.summary.ID != req["Id"] {
			wafHTTPError(w, missing)
			break
		}
		config := maps.Clone(acl.config)
		delete(config, "Tags")
		ssmJSON(w, 200, map[string]any{"WebACL": config, "LockToken": acl.summary.LockToken})
	case "GetLoggingConfiguration":
		if len(req) != 1 || arn == "" {
			wafHTTPError(w, wafInvalid("Specify the resource ARN."))
			break
		}
		for _, acl := range available {
			if acl.summary.ARN == arn && acl.logging != nil {
				ssmJSON(w, 200, map[string]any{"LoggingConfiguration": acl.logging})
				return true
			}
		}
		wafHTTPError(w, missing)
	default:
		wafHTTPError(w, ssmFailure{"UnknownOperationException", "This control plane accepts mutations only through supported CloudFormation change sets."})
	}
	return true
}

func (p *routedPlan) includeOutputs(data []byte) ([]byte, error) {
	if p.created == "" || len(p.outputs) == 0 {
		return data, nil
	}
	var added strings.Builder
	for _, key := range slices.Sorted(maps.Keys(p.outputs)) {
		added.WriteString("<member><OutputKey>" + xmlText(key) + "</OutputKey><OutputValue>" + xmlText(p.outputs[key]) + "</OutputValue></member>")
	}
	return appendRoutedCollection(data, "Outputs", added.String(), "<StackId>")
}
