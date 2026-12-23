package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Explicit, disposable extension of delegated CloudFormation. The backend
// assigns resource identifiers. Keep the original plan until deletion, and serialize the
// commit barrier with reads so callers never see partial success.
type routedStacks struct {
	// mu is held during calls to the backend, so a wait for it ends with the
	// context of the waiting request. Take it before the lock of the user pools.
	mu      gate
	edge    bool
	poolMFA bool
	waf     bool
	plans   map[string]*routedPlan
	// render prepares the delegated part of a template, if a policy asks for it.
	render func(ctx context.Context, region, stack string, source []byte, input stackInput) ([]byte, error)
	// expect gets ready for the requests that a call can cause. It is the last
	// step before the call. See provisionChannel.
	expect func(ctx context.Context, region string, fields url.Values, template []byte) error
}

// ready calls expect, if there is a channel, for a request with its own template.
func (rs *routedStacks) ready(ctx context.Context, region string, fields url.Values) error {
	if rs.expect == nil {
		return nil
	}
	return rs.expect(ctx, region, fields, []byte(fields.Get("TemplateBody")))
}

type routedPlan struct {
	createRequest                  *[sha256.Size]byte
	delegates                      map[string]delegatedResource
	poolMFA                        map[string]string
	aclSpecs                       []routedStackLeaf
	outputSpecs                    map[string]any
	acls                           map[string]*stackEdgeACL
	physical, outputs              map[string]string
	region, name, change, template string
	id, changeID                   string
	leaves                         []routedStackLeaf
	owned                          []map[string]any
	created                        string
	failed                         bool
	running                        bool // the backend still creates its part
}

func (rs *routedStacks) lookup(region, stack, change string) (*routedPlan, error) {
	var found *routedPlan
	for _, p := range rs.plans {
		if p.region != region {
			continue
		}
		matchStack := stack != "" && (stack == p.id || stack == p.name)
		matchChange := change != "" && (change == p.changeID || change == p.change && matchStack)
		if p.id == "" {
			// An unconfirmed creation has no authority over an ARN. Fence
			// references by either name or ARN without adopting the ARN.
			matchStack = matchStack || strings.Contains(stack, ":stack/"+p.name+"/")
			matchChange = matchChange || p.change != "" && strings.Contains(change, ":changeSet/"+p.change+"/")
		}
		if !matchStack && !matchChange {
			continue
		}
		if found != nil || (stack != "" && !matchStack) || (change != "" && !matchChange) {
			return nil, errors.New("unmatched stack or change set")
		}
		found = p
	}
	return found, nil
}

// Caller holds rs.mu. The delegated stack alone cannot describe a
// composite stack while provisioning or cleanup is pending.
func (rs *routedStacks) partialRead(region string, fields url.Values) bool {
	for _, held := range rs.plans {
		if held.region != region {
			continue
		}
		switch fields.Get("Action") {
		case "DescribeStacks":
			if fields.Get("StackName") == "" {
				return true
			}
		case "ListStacks":
			if held.failed || held.running {
				return true
			}
		case "DescribeStackResources", "DescribeEvents":
			// These IDs name no stack. Before this one is complete, nobody knows
			// whether they belong to it.
			id := cmp.Or(fields.Get("PhysicalResourceId"), fields.Get("OperationId"))
			if id != "" && (held.created == "" || slices.Contains(slices.Collect(maps.Values(held.physical)), id)) {
				return true
			}
		}
	}
	return false
}

func (rs *routedStacks) serve(caller context.Context, w http.ResponseWriter, e *localEmulator, region string, body []byte) bool {
	reject := func(message string) bool { cfnError(w, ssmFailure{"ValidationError", message}); return true }
	fields, err := stackForm(body)
	if err != nil {
		cfnError(w, err)
		return true
	}
	if fields.Get("Version") != routeVersions["cloudformation"] || !routeAction.MatchString(fields.Get("Action")) {
		return reject("Invalid CloudFormation query.")
	}
	action, stack, change := fields.Get("Action"), fields.Get("StackName"), fields.Get("ChangeSetName")
	ctx, cancel := context.WithTimeout(caller, relayDeadline)
	defer cancel()
	release, err := rs.mu.write(ctx)
	if err != nil {
		cfnError(w, ssmFailure{"Throttling", "Another change of a composite stack did not finish in time. Retry later."})
		return true
	}
	defer release()
	p, err := rs.lookup(region, stack, change)
	if err != nil {
		return reject("Stack and change set identities must match.")
	}
	if p == nil {
		if rs.partialRead(region, fields) {
			if action == "DescribeStacks" && len(fields) == 2 {
				rs.describeAll(ctx, w, e, region, fields)
				return true
			}
			return reject("Specify the owning stack for composite reads.")
		}
		template := fields.Get("TemplateBody")
		if template == "" || (action != "CreateChangeSet" && action != "CreateStack" && action != "UpdateStack") {
			return false
		}
		rest, leaves, err := planRoutedStack(template)
		if err != nil {
			return reject("Unsupported or invalid resource provider plan.")
		}
		var edge []routedStackLeaf
		var outputs map[string]any
		if rs.edge {
			rest, edge, outputs, err = planRoutedEdge(rest)
			if err != nil || (len(edge) > 0 && region != "us-east-1") {
				return reject("Unsupported edge policy resource plan.")
			}
		}
		var pools map[string]string
		if rs.poolMFA {
			rest, pools, err = planRoutedPoolMFA(rest)
			if err != nil {
				return reject("Unsupported software token MFA stack.")
			}
		}
		hasWAF := len(leaves) != 0 || len(edge) != 0
		if !hasWAF && len(pools) == 0 {
			return false
		}
		if hasWAF && (!rs.waf && !rs.edge || len(pools) != 0) {
			return reject("Incompatible resource providers.")
		}
		direct := action == "CreateStack" && len(pools) > 0 && change == "" &&
			!fields.Has("DisableRollback") && !fields.Has("OnFailure") && !fields.Has("EnableTerminationProtection")
		create := action == "CreateChangeSet" && change != "" && fields.Get("ChangeSetType") == "CREATE"
		if (!direct && !create) || len(rs.plans) >= 128 || stack == "" ||
			fields.Has("TemplateURL") || fields.Has("RoleARN") || fields.Has("UsePreviousTemplate") ||
			fields.Has("OnStackFailure") || fields.Get("IncludeNestedStacks") == "true" {
			return reject("Resource extensions require a new inline creation in a disposable account.")
		}
		if rs.render != nil {
			prepare, done := context.WithTimeout(caller, provisionDeadline)
			prepared, err := rs.render(prepare, region, stack, []byte(rest), inputOf(fields))
			done()
			if err != nil {
				return reject(err.Error())
			}
			renewed, stop := context.WithTimeout(caller, relayDeadline)
			defer stop()
			ctx = renewed
			if len(prepared) > inlineTemplateLimit {
				return reject("The prepared template exceeds 51200 bytes.")
			}
			if prepared != nil {
				rest = string(prepared)
			}
		}
		delegates, err := routedDelegates(rest)
		if err != nil {
			return reject("Invalid delegated resources.")
		}
		// Tenka can have added a resource to the delegated part.
		for _, leaf := range slices.Concat(leaves, edge) {
			if _, taken := delegates[leaf.LogicalID]; taken {
				return reject("The logical ID " + leaf.LogicalID + " is reserved. Rename the resource.")
			}
		}
		p = &routedPlan{region: region, name: stack, change: change, template: template, poolMFA: pools, leaves: leaves, aclSpecs: edge, outputSpecs: outputs, delegates: delegates, physical: make(map[string]string)}
		if direct && fields.Has("ClientRequestToken") {
			if !poolCreateToken.MatchString(fields.Get("ClientRequestToken")) || !p.newPoolStack(ctx, e) {
				return reject("Cannot confirm a new tokenized pool stack.")
			}
			// Include the original MFA settings before the provider translation.
			digest := sha256.Sum256([]byte(fields.Encode()))
			p.createRequest = &digest
		}
		fields.Set("TemplateBody", rest)
	} else {
		// Only the backend-assigned ARNs can authorize subsequent lifecycle
		// calls. A recycled display name must not redirect a mutation.
		if p.id == "" {
			return reject("Cannot establish stack ownership. Discard the isolated backend before retrying.")
		}
		if p.failed && action != "DeleteStack" {
			return reject("Resource extension failed. Delete the stack before trying again.")
		}
		if fields.Has("NextToken") || fields.Has("LogicalResourceId") || fields.Has("PhysicalResourceId") {
			return reject("Filtered or paged composite reads are unsupported.")
		}
		if p.running && action != "DescribeStacks" && action != "DescribeStackEvents" && action != "GetTemplate" && action != "DeleteStack" {
			if refusal := rs.commit(ctx, e, p, false); refusal != "" {
				return reject(refusal)
			}
			if p.running {
				return reject("The stack is still being created. Wait until DescribeStacks reports CREATE_COMPLETE.")
			}
		}
		switch action {
		case "CreateStack":
			if p.createRequest == nil || sha256.Sum256([]byte(fields.Encode())) != *p.createRequest || !p.verifyPoolRetry(ctx, e) {
				return reject("Cannot verify the original pool stack creation.")
			}
			w.Header().Set("X-Simulator-AWS-Backend", "tenka+aws-emulator")
			cfnResponse(w, action, "<StackId>"+xmlText(p.id)+"</StackId>")
			return true
		case "ExecuteChangeSet", "DeleteChangeSet", "DescribeChangeSet":
			if p.changeID == "" || change == "" || (action != "DescribeChangeSet" && p.created != "") || fields.Get("DisableRollback") == "true" {
				return reject("This change set cannot be modified.")
			}
			fields.Set("ChangeSetName", p.changeID)
		case "DescribeStacks", "DescribeStackResources", "ListStackResources", "DescribeStackEvents":
			if stack == "" || change != "" {
				return reject("Expected a named stack request.")
			}
		case "GetTemplate":
			if fields.Get("TemplateStage") == "Processed" {
				return reject("Processed template unavailable.")
			}
			cfnResponse(w, action, "<TemplateBody>"+xmlText(p.template)+"</TemplateBody>")
			return true
		case "DeleteStack":
			if fields.Has("RoleARN") || fields.Has("DeletionMode") || len(fields) > 4 {
				return reject("Use standard stack deletion.")
			}
			for k := range fields {
				if k != "Action" && k != "Version" && k != "StackName" && k != "ClientRequestToken" {
					return reject("Unsupported deletion option.")
				}
			}
		default:
			cfnError(w, ssmFailure{"NotImplemented", "Operation not supported for stacks with resource extensions."})
			return true
		}
		if stack != "" {
			fields.Set("StackName", p.id)
		}
	}
	if err := rs.ready(ctx, region, fields); err != nil {
		return reject(err.Error())
	}
	if action == "DeleteStack" {
		// Fence native reads before any destructive call, including a
		// backend-only delete whose acknowledgement might be lost.
		p.failed, p.running = true, false
		if err := p.cleanup(ctx, e); err != nil {
			return reject("Unable to release owned resources.")
		}
	}
	w.Header().Set("X-Simulator-AWS-Backend", "tenka+aws-emulator")
	data, status, err := e.stackQuery(ctx, region, fields)
	var result *routedResult
	if err == nil && status == http.StatusOK {
		result, err = routedResponse(action, data)
	}
	if status > 200 && status < 300 && len(p.poolMFA) > 0 {
		err = errors.New("unconfirmed pool stack operation")
	}
	if err != nil || status >= 500 {
		rs.holdUnconfirmed(p, action)
	}
	if err != nil {
		if action == "ExecuteChangeSet" {
			p.failed = true
		}
		cfnError(w, err)
		return true
	}
	if status == http.StatusOK {
		switch action {
		case "CreateChangeSet", "CreateStack":
			existing, conflict := rs.lookup(region, result.StackID, result.ID)
			if existing != nil || conflict != nil || !p.accept(result.StackID, result.ID) {
				rs.holdUnconfirmed(p, action)
				return reject("Cannot establish stack ownership.")
			}
			rs.plans[p.id] = p
			if action == "CreateChangeSet" {
				break
			}
			fallthrough
		case "ExecuteChangeSet":
			if refusal := rs.commit(ctx, e, p, true); refusal != "" {
				return reject(refusal)
			}
		case "DeleteChangeSet", "DeleteStack":
			if action == "DeleteStack" && !p.confirmPoolDeletion(ctx, e) {
				return reject("Pool stack deletion is unconfirmed. Retry DeleteStack.")
			}
			delete(rs.plans, p.id)
		case "DescribeStacks", "DescribeChangeSet", "DescribeStackResources", "ListStackResources", "DescribeStackEvents":
			if p.running && (action != "DescribeStacks" || len(result.Stacks) == 1 && !strings.HasSuffix(result.Stacks[0].Status, "_IN_PROGRESS")) {
				if refusal := rs.commit(ctx, e, p, false); refusal != "" {
					return reject(refusal)
				}
			}
			data, err = p.include(action, data, result)
			if err != nil {
				cfnError(w, err)
				return true
			}
		}
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = w.Write(data)
	return true
}

// Called under the same lock as named reads and lifecycle changes. Only
// publish a complete snapshot; a missing or recycled name cannot be used to
// attach local outputs to a different backend stack.
func (rs *routedStacks) describeAll(ctx context.Context, w http.ResponseWriter, e *localEmulator, region string, fields url.Values) {
	w.Header().Set("X-Simulator-AWS-Backend", "tenka+aws-emulator")
	pending := make(map[string]*routedPlan)
	for _, plan := range rs.plans {
		if plan.region != region {
			continue
		}
		if plan.running {
			if refusal := rs.commit(ctx, e, plan, false); refusal != "" {
				cfnError(w, ssmFailure{"ValidationError", refusal})
				return
			}
		}
		if plan.failed || plan.id == "" || plan.created == "" || pending[plan.id] != nil {
			cfnError(w, ssmFailure{"ValidationError", "Composite stack snapshot is unavailable."})
			return
		}
		pending[plan.id] = plan
	}
	if err := rs.ready(ctx, region, fields); err != nil {
		cfnError(w, ssmFailure{"ValidationError", err.Error()})
		return
	}
	data, status, err := e.stackQuery(ctx, region, fields)
	if err == nil && status == http.StatusOK {
		data, err = includeStackSnapshot(data, pending)
	} else if err == nil && status < http.StatusBadRequest {
		err = errors.New("unexpected delegated stack inventory status")
	}
	if err != nil {
		cfnError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func includeStackSnapshot(data []byte, pending map[string]*routedPlan) ([]byte, error) {
	result, err := routedResponse("DescribeStacks", data)
	if err != nil {
		return nil, err
	}
	invalid := errors.New("inconsistent delegated stack snapshot")
	var out bytes.Buffer
	var offset int64
	names := make(map[string]bool)
	ids := make(map[string]bool)
	for _, stack := range result.Stacks {
		if stack.Name == "" || stack.ID == "" || ids[stack.ID] || names[stack.Name] {
			return nil, invalid
		}
		ids[stack.ID], names[stack.Name] = true, true
		plan := pending[stack.ID]
		if plan == nil {
			continue
		}
		if stack.Name != plan.name {
			return nil, invalid
		}
		member, err := plan.include("DescribeStacks", data[stack.start:stack.end], &routedResult{Stacks: []routedStackMember{stack}})
		if err != nil {
			return nil, err
		}
		out.Write(data[offset:stack.start])
		out.Write(member)
		offset = stack.end
		if out.Len()+len(data)-int(offset) > routeObjectLimit {
			return nil, invalid
		}
		delete(pending, stack.ID)
	}
	if len(pending) != 0 {
		return nil, invalid
	}
	out.Write(data[offset:])
	return out.Bytes(), nil
}

func (p *routedPlan) accept(stack, change string) bool {
	parts := strings.SplitN(stack, ":", 6)
	if len(parts) != 6 || parts[3] != p.region || !stsAccount.MatchString(parts[4]) {
		return false
	}
	base := "arn:aws:cloudformation:" + p.region + ":" + parts[4] + ":"
	stackSuffix, okStack := strings.CutPrefix(stack, base+"stack/"+p.name+"/")
	changeSuffix, okChange := strings.CutPrefix(change, base+"changeSet/"+p.change+"/")
	direct := len(p.poolMFA) > 0 && p.change == "" && change == ""
	if !okStack || stackSuffix == "" || (!direct && (!okChange || changeSuffix == "")) || strings.ContainsAny(stackSuffix+changeSuffix, "/: \t\n") {
		return false
	}
	p.id, p.changeID = stack, change
	return true
}

func (p *routedPlan) verifyRead(action string, result *routedResult) error {
	invalid := errors.New("unexpected delegated response owner")
	switch action {
	case "DescribeChangeSet":
		if result.ChangeID == "" && result.StackID == "" ||
			result.ChangeID != "" && result.ChangeID != p.changeID ||
			result.StackID != "" && result.StackID != p.id ||
			result.ChangeSetName != "" && result.ChangeSetName != p.change && result.ChangeSetName != p.changeID ||
			result.StackName != "" && result.StackName != p.name && result.StackName != p.id {
			return invalid
		}
		for _, change := range result.Changes {
			if spec, ok := p.delegates[change.ID]; !ok || spec.kind != change.Kind || change.StackID != "" && change.StackID != p.id {
				return invalid
			}
		}
	case "DescribeStacks":
		if p.running && len(result.Stacks) == 1 && result.Stacks[0].ID == p.id && result.Stacks[0].Status == "CREATE_COMPLETE" {
			return errStackPending
		}
		if len(result.Stacks) != 1 || result.Stacks[0].ID != p.id ||
			(result.Stacks[0].Status == "CREATE_COMPLETE") != (p.created != "") {
			return invalid
		}
		for _, key := range result.Stacks[0].OutputKeys {
			if _, exists := p.outputs[key]; exists {
				return invalid
			}
		}
	case "DescribeStackResources", "ListStackResources":
		items := result.Resources
		if action == "ListStackResources" {
			items = result.Summaries
		}
		if len(items) > 0 || p.created != "" {
			_, _, err := p.bindings(items, action == "ListStackResources")
			return err
		}
	case "DescribeStackEvents":
		for _, event := range result.Events {
			if event.StackID != p.id {
				return invalid
			}
			if p.running && event.Physical == p.id && event.Status == "CREATE_COMPLETE" {
				return errStackPending
			}
		}
	}
	return nil
}

// Keep the backend's Query response, including its request ID and fields
// that this simulator does not interpret. Append to the selected XML array.
func (p *routedPlan) include(action string, data []byte, result *routedResult) ([]byte, error) {
	if err := p.verifyRead(action, result); err != nil {
		return nil, err
	}
	if action == "DescribeStacks" {
		return p.includeOutputs(data)
	}
	container := map[string]string{"DescribeChangeSet": "Changes", "DescribeStackResources": "StackResources", "ListStackResources": "StackResourceSummaries", "DescribeStackEvents": "StackEvents"}[action]
	if len(p.poolMFA) > 0 || action != "DescribeChangeSet" && p.created == "" {
		return data, nil
	}
	var added strings.Builder
	for _, leaf := range append(p.aclSpecs[:len(p.aclSpecs):len(p.aclSpecs)], p.leaves...) {
		id := xmlText(leaf.LogicalID)
		item := "<LogicalResourceId>" + id + "</LogicalResourceId><ResourceType>" + xmlText(leaf.Type) + "</ResourceType>"
		if action == "DescribeChangeSet" {
			added.WriteString("<member><Type>Resource</Type><ResourceChange><Action>Add</Action>" + item + "</ResourceChange></member>")
			continue
		}
		item += "<PhysicalResourceId>" + xmlText(p.physical[leaf.LogicalID]) + "</PhysicalResourceId><ResourceStatus>CREATE_COMPLETE</ResourceStatus>"
		if action == "ListStackResources" {
			item += "<LastUpdatedTimestamp>" + p.created + "</LastUpdatedTimestamp>"
		} else {
			item += "<Timestamp>" + p.created + "</Timestamp><StackName>" + xmlText(p.name) + "</StackName><StackId>" + xmlText(p.id) + "</StackId>"
			if action == "DescribeStackEvents" {
				item += "<EventId>" + xmlText(p.changeID) + "-" + id + "</EventId>"
			}
		}
		added.WriteString("<member>" + item + "</member>")
	}
	return appendRoutedCollection(data, container, added.String(), "</"+action+"Result>")
}

func appendRoutedCollection(data []byte, container, items, fallback string) ([]byte, error) {
	closing := "</" + container + ">"
	target := closing
	if !bytes.Contains(data, []byte(closing)) {
		target = fallback
		for _, blank := range []string{"<" + container + "/>", "<" + container + " />"} {
			if bytes.Contains(data, []byte(blank)) {
				target = blank
				break
			}
		}
		items = "<" + container + ">" + items + closing
	}
	if bytes.Count(data, []byte(target)) != 1 {
		return nil, errors.New("invalid stack collection")
	}
	if target == closing || target == fallback {
		items += target
	}
	if len(data)+len(items)-len(target) > routeObjectLimit {
		return nil, errors.New("stack response limit exceeded")
	}
	return bytes.Replace(data, []byte(target), []byte(items), 1), nil
}
