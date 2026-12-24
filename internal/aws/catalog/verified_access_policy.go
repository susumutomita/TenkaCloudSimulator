package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
)

// The Cedar policies of Verified Access groups and endpoints, and the local
// evaluation of one request against them. The policies use the evaluator of
// Amazon Verified Permissions (verifiedpermissions_cedar.go).
// https://docs.aws.amazon.com/verified-access/latest/ug/auth-policies.html

// vaPolicyMembers are stored beside the official shape of a group or endpoint,
// which does not contain its policy.
var vaPolicyMembers = []string{"PolicyEnabled", "PolicyDocument"}

const vaPolicyLimit = 10_000 // Bytes; AWS documents no size.

// vaParse reads a policy document, "a set of one or more policy statements".
// "The policy scope must always be kept undefined": a statement with a scope
// would never apply, so it is refused.
// https://docs.aws.amazon.com/verified-access/latest/ug/auth-policies-policy-statement-struct.html
func vaParse(text string) ([]cedarNamedPolicy, error) {
	if len(text) > vaPolicyLimit {
		return nil, invalid("PolicyDocument has more than %d bytes.", vaPolicyLimit)
	}
	policies, err := cedarParsePolicies(text)
	if err != nil {
		return nil, invalid("The policy is not valid in the supported Cedar subset: %s.", err.Error())
	}
	named := make([]cedarNamedPolicy, len(policies))
	for i, policy := range policies {
		if policy.principal.op+policy.action.op+policy.resource.op != "" {
			return nil, invalid("Statement %d has a scope; a Verified Access policy starts with permit(principal, action, resource) or forbid(principal, action, resource).", i+1)
		}
		named[i] = cedarNamedPolicy{id: fmt.Sprintf("statement %d", i+1), policy: policy}
	}
	return named, nil
}

// vaPolicyInput checks a create request, whose policy is optional.
func vaPolicyInput(input map[string]any) error {
	if text := dataText(input["PolicyDocument"]); text != "" {
		if _, err := vaParse(text); err != nil {
			return err
		}
	}
	return vaKey(input)
}

// vaFirstPolicy enables the policy that a new group or endpoint was created with.
func vaFirstPolicy(document map[string]any) {
	document["PolicyEnabled"] = dataText(document["PolicyDocument"]) != ""
	if document["PolicyEnabled"] == false {
		delete(document, "PolicyDocument")
	}
}

// vaPolicyDocument checks a changed policy. An empty document removes it, and
// only a document can be enabled.
func vaPolicyDocument(document, _ map[string]any) error {
	if text := dataText(document["PolicyDocument"]); text != "" {
		if _, err := vaParse(text); err != nil {
			return err
		}
	} else if delete(document, "PolicyDocument"); document["PolicyEnabled"] == true {
		return vaMissing("PolicyDocument")
	}
	return vaKey(document)
}

// vaRequestMembers is the data about the request itself that a policy finds in
// its context, with the type of each member; "" is a string or a number, because
// the schema and the example of AWS differ.
// https://docs.aws.amazon.com/verified-access/latest/ug/trust-data-default-context.html
var vaRequestMembers = map[string]map[string]string{
	"http_request": {"http_method": "string", "hostname": "string", "path": "string", "query": "string", "x_forwarded_for": "string", "port": "number", "user_agent": "string", "client_ip": "string"},
	"tcp_flow":     {"destination_ip": "string", "destination_port": "", "client_ip": "string"},
}

// VerifiedAccessRequest is a request that the operator describes: the data about
// the request and, by policy reference name, the trust data of the providers.
type VerifiedAccessRequest struct {
	Region     string          `json:"region"`
	EndpointID string          `json:"verifiedAccessEndpointId"`
	Context    json.RawMessage `json:"context"`
}

// VerifiedAccessDecision is what the stored policies say about that request.
type VerifiedAccessDecision struct {
	Decision    string                         `json:"decision"`
	EvaluatedBy string                         `json:"evaluatedBy"`
	Policies    []VerifiedAccessPolicyDecision `json:"policies"`
}

// VerifiedAccessPolicyDecision is the decision of one policy document. Applied
// names the statements that decided, and Errors those that Cedar skipped.
type VerifiedAccessPolicyDecision struct {
	Resource string   `json:"resource"`
	Decision string   `json:"decision"`
	Reason   string   `json:"reason"`
	Applied  []string `json:"applied"`
	Errors   []string `json:"errors"`
}

const vaEvaluator = "The local Cedar evaluator of TenkaCloudSimulator, on the context in this request. No trust provider was contacted and no traffic was served."

// EvaluateVerifiedAccess evaluates one described request against the policies of
// an endpoint and its group. It changes nothing.
func (e *Engine) EvaluateVerifiedAccess(ctx context.Context, in VerifiedAccessRequest) (*VerifiedAccessDecision, error) {
	if !slices.Contains(e.cfg.Regions, in.Region) {
		return nil, controlRefusal(http.StatusBadRequest, "region is not a Region of this simulator.")
	}
	endpoint, group, references, err := e.vaPolicies(ctx, in.Region, in.EndpointID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, controlRefusal(http.StatusNotFound, "The Verified Access endpoint does not exist in this Region.")
	} else if err != nil {
		return nil, err
	}
	about := "http_request"
	if vaText(endpoint.Document, "LoadBalancerOptions.Protocol") == "tcp" {
		about = "tcp_flow"
	}
	described, err := vaContext(in.Context, about, references)
	if err != nil {
		return nil, controlRefusal(http.StatusBadRequest, "context: %s.", err.Error())
	}
	env := &cedarEnv{context: described, entities: cedarEntities{}}
	out := &VerifiedAccessDecision{Decision: "DENY", EvaluatedBy: vaEvaluator}
	for _, r := range []row{group, endpoint} {
		decided, err := vaDecide(env, r)
		if err != nil {
			return nil, err
		}
		out.Policies = append(out.Policies, decided)
	}
	// "If you have defined policy documents for both the Verified Access group and
	// the Verified Access endpoint, both documents must allow access."
	if out.Policies[0].Decision == "ALLOW" && out.Policies[1].Decision != "DENY" {
		out.Decision = "ALLOW"
	}
	return out, nil
}

// vaPolicies reads, in one snapshot, an endpoint, its group and the policy
// reference names of the trust providers of its instance.
func (e *Engine) vaPolicies(ctx context.Context, region, id string) (endpoint, group row, references []string, err error) {
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return
	}
	defer tx.Rollback()
	if endpoint, err = findBy(tx, ec2Model, region, vaEndpoint, "", id, "id"); err != nil {
		return
	}
	if group, err = findBy(tx, ec2Model, region, vaGroup, "", dataText(endpoint.Document["VerifiedAccessGroupId"]), "id"); err != nil {
		return
	}
	instance, err := findBy(tx, ec2Model, region, vaInstance, "", dataText(group.Document["VerifiedAccessInstanceId"]), "id")
	if err != nil {
		return
	}
	for _, attached := range refValues(instance.Document, "VerifiedAccessTrustProviders[].VerifiedAccessTrustProviderId") {
		provider, err := findBy(tx, ec2Model, region, vaProvider, "", attached, "id")
		if err != nil {
			return endpoint, group, nil, err
		}
		references = append(references, dataText(provider.Document["PolicyReferenceName"]))
	}
	return
}

// vaContext turns the described request into the context of the policies. A
// member that Verified Access would never send is refused, because a decision
// about it would mean nothing.
func vaContext(raw json.RawMessage, about string, references []string) (cedarRecord, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var described any
	if err := decoder.Decode(&described); err != nil {
		return nil, cedarFail("a JSON object is required")
	}
	value, err := cedarFromJSON(described, 0)
	if err != nil {
		return nil, err
	}
	out, ok := value.(cedarRecord)
	if !ok {
		return nil, cedarFail("a JSON object is required")
	}
	for key, value := range out {
		if _, ok := value.(cedarRecord); !ok || key != about && !slices.Contains(references, key) {
			return nil, cedarFail("%q must be an object, and either %s or the policy reference name of a trust provider attached to the instance", clip(key), about)
		}
	}
	request, sent := out[about].(cedarRecord)
	if !sent {
		return nil, cedarFail("%s is required, because Verified Access always sends it for this endpoint", about)
	}
	for member, value := range request {
		kind, known := vaRequestMembers[about][member]
		_, text := value.(string)
		_, number := value.(int64)
		if !known || !text && !number || kind == "string" && !text || kind == "number" && !number {
			return nil, cedarFail("%s has the members %s, and port is the only number", about, strings.Join(slices.Sorted(maps.Keys(vaRequestMembers[about])), ", "))
		}
	}
	return out, nil
}

// vaDecide is the decision of the policy document of one group or endpoint.
// Without an enabled policy a group blocks every request, and an endpoint leaves
// the decision to its group.
func vaDecide(env *cedarEnv, r row) (VerifiedAccessPolicyDecision, error) {
	out := VerifiedAccessPolicyDecision{Resource: r.ID, Decision: "DENY", Applied: []string{}, Errors: []string{}}
	if r.Document["PolicyEnabled"] != true {
		out.Reason = "The group has no enabled policy, so every request is blocked."
		if r.Kind == vaEndpoint {
			out.Decision, out.Reason = "NOT_DEFINED", "The endpoint has no enabled policy, so the policy of the group decides."
		}
		return out, nil
	}
	policies, err := vaParse(dataText(r.Document["PolicyDocument"]))
	if err != nil {
		return out, fmt.Errorf("the stored policy of %s: %w", r.ID, err)
	}
	decision := cedarDecide(env, policies)
	out.Applied, out.Errors = append(out.Applied, decision.determining...), append(out.Errors, decision.errors...)
	switch {
	case decision.allow:
		out.Decision, out.Reason = "ALLOW", "A permit statement applies and no forbid statement does."
	case len(decision.determining) > 0:
		out.Reason = "A forbid statement applies."
	default:
		out.Reason = "No permit statement applies."
	}
	return out, nil
}
