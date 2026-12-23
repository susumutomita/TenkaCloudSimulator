package aws

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Explicit, disposable extension of delegated CloudFormation. The backend
// assigns resource identifiers. Serialize the commit barrier with reads so callers
// never see partial success.
type routedStacks struct {
	// mu is held during calls to the backend, so a wait for it ends with the
	// context of the waiting request. Take it before the lock of the user pools.
	mu      gate
	edge    bool
	poolMFA bool
	waf     bool
	plans   map[string]*routedPlan
	// render prepares the delegated part of a template, if a policy asks for it.
	render func(ctx context.Context, region, stack string, source []byte) ([]byte, error)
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

// A routedPlan is one stack that the backend and Tenka make together. It exists
// from just before the creation is sent, and is in one of these states:
//
//	unproven  id is empty: no answer has named the IDs of the stack.
//	waiting   Nobody has executed the change set. The stack has no resource.
//	running   The execution, or CreateStack, was sent. The backend can have begun.
//	complete  created is set: both parts are there.
//	ending    failed is set: a part was refused, or the caller deletes the stack.
//
// Only a complete answer about this stack moves a plan on or ends it: its IDs, its
// status, a refusal, or the deletion of the stack or of its change set. Every other
// one can hide that the request was carried out. It changes nothing, and the next
// request for the stack asks the backend again before anything else.
type routedPlan struct {
	creation                       url.Values        // as the backend gets it
	asked                          [sha256.Size]byte // the creation as the caller sent it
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
	running                        bool
	lost                           string // the execution that no answer has confirmed, or empty
	status                         string // of the backend's part, or empty if the last question got no answer
	done                           int    // how many steps for pools, or logging configurations, are confirmed, in their order
}

// complete is the only condition for showing anything of a stack.
func (p *routedPlan) complete() bool { return p.created != "" && !p.failed }

// lookup returns the plan that a request is about, or nil. A plan that owns an exact
// ARN comes before an unconfirmed creation, which has no ID and can only be suspected.
func (rs *routedStacks) lookup(region, stack, change string) (*routedPlan, error) {
	if p, err := rs.match(region, stack, change, false); p != nil || err != nil {
		return p, err
	}
	return rs.match(region, stack, change, true)
}

func (rs *routedStacks) match(region, stack, change string, unproven bool) (*routedPlan, error) {
	var found *routedPlan
	for _, p := range rs.plans {
		if p.region != region || unproven != (p.id == "") {
			continue
		}
		matchStack := stack != "" && (stack == p.id || stack == p.name)
		matchChange := change != "" && (change == p.changeID || change == p.change && matchStack)
		if unproven {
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
			if !held.complete() {
				return true
			}
		case "DescribeStackResources", "DescribeEvents":
			// These IDs name no stack. Unless this one is complete, nobody knows
			// whether they belong to it.
			id := cmp.Or(fields.Get("PhysicalResourceId"), fields.Get("OperationId"))
			if id != "" && (!held.complete() || slices.Contains(slices.Collect(maps.Values(held.physical)), id)) {
				return true
			}
		}
	}
	return false
}

// errStackReserved is the answer to a request for a composite stack from somebody who
// may not send it to the backend as it is.
var errStackReserved = ssmFailure{"Throttling", "Tenka makes a part of this stack, or of one in this list. Retry later."}

// admit lets a request that is about no composite stack go to the backend as it is. No
// such stack can begin before release: the backend could already show it, without the
// part of Tenka. So the caller releases only after it has read the whole answer.
func (rs *routedStacks) admit(ctx context.Context, region string, fields url.Values) (release func(), err error) {
	release, err = rs.mu.read(ctx)
	if err != nil {
		return nil, ssmFailure{"Throttling", "A change of a composite stack did not finish in time. Retry later."}
	}
	p, err := rs.lookup(region, fields.Get("StackName"), fields.Get("ChangeSetName"))
	if err != nil || p != nil || rs.partialRead(region, fields) {
		release()
		return nil, errStackReserved
	}
	return release, nil
}

// admitCall is admit with its own time to wait. The call to the backend then has
// the whole time of a call, until release.
func (rs *routedStacks) admitCall(caller context.Context, region string, fields url.Values) (call context.Context, release func(), err error) {
	wait, done := context.WithTimeout(caller, relayDeadline)
	defer done()
	leave, err := rs.admit(wait, region, fields)
	if err != nil {
		return nil, nil, err
	}
	call, stop := context.WithTimeout(caller, relayDeadline)
	return call, func() { stop(); leave() }, nil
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
	asked := sha256.Sum256([]byte(fields.Encode()))
	if p != nil && p.id == "" {
		if asked == p.asked {
			rs.answerCreation(ctx, w, e, p)
			return true
		}
		if err := rs.prove(ctx, e, p); err != nil {
			cfnError(w, err)
			return true
		}
		// The ARN of the request can belong to an earlier stack with this name.
		if p, err = rs.lookup(region, stack, change); err != nil {
			return reject("Stack and change set identities must match.")
		}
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
			prepared, err := rs.render(prepare, region, stack, []byte(rest))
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
		// CloudFormation describes only the first 100 resources of a stack.
		if len(delegates) > stackConditionalLimit {
			return reject("The prepared template has more than 100 resources.")
		}
		// Tenka can have added a resource to the delegated part.
		for _, leaf := range slices.Concat(leaves, edge) {
			if _, taken := delegates[leaf.LogicalID]; taken {
				return reject("The logical ID " + leaf.LogicalID + " is reserved. Rename the resource.")
			}
		}
		p = &routedPlan{region: region, name: stack, change: change, template: template, poolMFA: pools, leaves: leaves, aclSpecs: edge, outputSpecs: outputs, delegates: delegates, physical: make(map[string]string),
			creation: fields, asked: asked, running: direct}
		if direct {
			if !fields.Has("ClientRequestToken") {
				// With a token, the backend knows a repeated creation as the same one.
				fields.Set("ClientRequestToken", rand.Text())
			} else if !poolCreateToken.MatchString(fields.Get("ClientRequestToken")) || !p.newPoolStack(ctx, e) {
				return reject("Cannot confirm a new tokenized pool stack.")
			}
		}
		fields.Set("TemplateBody", rest)
		rs.answerCreation(ctx, w, e, p)
		return true
	} else {
		// Only the backend-assigned ARNs can authorize subsequent lifecycle
		// calls. A recycled display name must not redirect a mutation.
		if p.failed && action != "DeleteStack" {
			return reject("Resource extension failed. Delete the stack before trying again.")
		}
		if fields.Has("NextToken") || fields.Has("LogicalResourceId") || fields.Has("PhysicalResourceId") {
			return reject("Filtered or paged composite reads are unsupported.")
		}
		switch action {
		case "ExecuteChangeSet", "DeleteChangeSet", "DescribeChangeSet":
			if p.changeID == "" || change == "" || fields.Get("DisableRollback") == "true" {
				return reject("This change set cannot be modified.")
			}
			fields.Set("ChangeSetName", p.changeID)
		}
		if action == "ExecuteChangeSet" {
			// With both IDs, one execution is the same in every spelling of its names.
			fields.Set("StackName", p.id)
		}
		repeated := action == "ExecuteChangeSet" && p.lost == fields.Encode()
		if p.running && action != "DescribeStacks" && action != "DescribeStackEvents" && action != "GetTemplate" && action != "DeleteStack" {
			if refusal := rs.commit(ctx, e, p, false); refusal != "" {
				return reject(refusal)
			}
			switch {
			case p.running && p.status == "":
				cfnError(w, errStackSilent)
				return true
			case p.running && p.status != stackInReview && !repeated:
				return reject("The stack is still being created. Wait until DescribeStacks reports CREATE_COMPLETE.")
			}
		}
		if repeated && p.status != stackInReview {
			// The execution without an answer has taken effect. This is its answer.
			p.lost = ""
			w.Header().Set("X-Simulator-AWS-Backend", "tenka+aws-emulator")
			cfnResponse(w, action, "")
			return true
		}
		switch action {
		case "CreateStack":
			if !fields.Has("ClientRequestToken") || asked != p.asked || !p.verifyPoolRetry(ctx, e) {
				return reject("Cannot verify the original pool stack creation.")
			}
			w.Header().Set("X-Simulator-AWS-Backend", "tenka+aws-emulator")
			cfnResponse(w, action, "<StackId>"+xmlText(p.id)+"</StackId>")
			return true
		case "ExecuteChangeSet", "DeleteChangeSet", "DescribeChangeSet":
			if action != "DescribeChangeSet" && p.created != "" {
				return reject("This change set cannot be modified.")
			}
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
	w.Header().Set("X-Simulator-AWS-Backend", "tenka+aws-emulator")
	if action == "DeleteStack" {
		data, status, err := rs.end(ctx, e, p, fields)
		if err != nil {
			cfnError(w, err)
			return true
		}
		return relayStack(w, status, data)
	}
	if err := rs.ready(ctx, region, fields); err != nil {
		return reject(err.Error())
	}
	if action == "ExecuteChangeSet" {
		p.running, p.lost = true, fields.Encode()
	}
	data, status, result, err := e.stackAnswer(ctx, region, fields)
	if err != nil {
		cfnError(w, err)
		return true
	}
	// Only a change set that has not run gets here. If one was executed without an
	// answer and is unknown now, it can have run since the last look. A stack that is
	// still in review after this answer has not run it, and never will.
	if action == "DeleteChangeSet" && (status == http.StatusOK || unknownToStacks(fields, status, data) && (!p.running || p.inReview(ctx, e))) {
		delete(rs.plans, p.id)
	}
	if status == http.StatusOK {
		switch action {
		case "ExecuteChangeSet":
			p.lost = ""
			if refusal := rs.commit(ctx, e, p, true); refusal != "" {
				return reject(refusal)
			}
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
	return relayStack(w, status, data)
}

func relayStack(w http.ResponseWriter, status int, data []byte) bool {
	w.Header().Set("Content-Type", "text/xml")
	w.WriteHeader(status)
	_, _ = w.Write(data)
	return true
}

// create sends the creation of a plan, also when an earlier answer to it was lost.
// The backend gives the same creation the same IDs. It knows a change set by its
// names and its template, and a stack by the token of the request. A refusal ends the
// plan if no earlier request can have created the stack: this one was the first,
// something else has the names, or the backend knows nothing with them.
func (rs *routedStacks) create(ctx context.Context, e *localEmulator, p *routedPlan) ([]byte, int, error) {
	if err := rs.ready(ctx, p.region, p.creation); err != nil {
		return nil, 0, ssmFailure{"ValidationError", err.Error()}
	}
	unproven := "unproven:" + p.region + ":" + p.name
	first := rs.plans[unproven] == nil
	rs.plans[unproven] = p
	data, status, result, err := e.stackAnswer(ctx, p.region, p.creation)
	switch {
	case err != nil:
		return nil, 0, err
	case status == http.StatusOK && !p.accept(result.StackID, result.ID):
		return nil, 0, errors.New("the backend named another stack")
	case status == http.StatusOK:
		rs.plans[p.id] = p
	default:
		var refusal struct {
			Code string `xml:"Error>Code"`
		}
		_ = xml.Unmarshal(data, &refusal)
		other := refusal.Code == "AlreadyExistsException"
		if status >= http.StatusInternalServerError || refusal.Code == "" || !first && !other && !p.absent(ctx, e) {
			return data, status, nil
		}
	}
	delete(rs.plans, unproven)
	return data, status, nil
}

// absent reports the answer that the backend has nothing with the names of a
// creation.
func (p *routedPlan) absent(ctx context.Context, e *localEmulator) bool {
	question := cfnFields("DescribeStacks", p.name)
	if p.change != "" {
		question.Set("Action", "DescribeChangeSet")
		question.Set("ChangeSetName", p.change)
	}
	data, status, err := e.stackQuery(ctx, p.region, question)
	return err == nil && unknownToStacks(question, status, data)
}

func (rs *routedStacks) answerCreation(ctx context.Context, w http.ResponseWriter, e *localEmulator, p *routedPlan) {
	w.Header().Set("X-Simulator-AWS-Backend", "tenka+aws-emulator")
	data, status, err := rs.create(ctx, e, p)
	if err != nil {
		cfnError(w, err)
		return
	}
	if p.id != "" && p.running {
		if refusal := rs.commit(ctx, e, p, true); refusal != "" {
			cfnError(w, ssmFailure{"ValidationError", refusal})
			return
		}
	}
	relayStack(w, status, data)
}

// prove finds out what became of a creation without an answer. Until then, no other
// request for the stack is sent: it could execute or delete something by its name.
func (rs *routedStacks) prove(ctx context.Context, e *localEmulator, p *routedPlan) error {
	_, _, _ = rs.create(ctx, e, p)
	switch {
	case p.id != "":
		return nil
	case slices.Contains(slices.Collect(maps.Values(rs.plans)), p):
		return ssmFailure{"Throttling", "The AWS Emulator has not said whether it created this stack. Retry later."}
	}
	return ssmFailure{"ValidationError", "The AWS Emulator refused to create this stack, so nothing of it exists. Create it again."}
}

// end deletes a stack by its ID. It is the only way to a deletion, for a caller and
// for a rollback. The requests that the backend sends meanwhile must arrive, so
// before that is sure, nothing changes. Tenka's part goes first.
func (rs *routedStacks) end(ctx context.Context, e *localEmulator, p *routedPlan, fields url.Values) ([]byte, int, error) {
	if err := rs.ready(ctx, p.region, fields); err != nil {
		return nil, 0, ssmFailure{"ValidationError", err.Error()}
	}
	p.failed, p.running = true, false
	if err := p.cleanup(ctx, e); err != nil {
		return nil, 0, ssmFailure{"ValidationError", "Unable to release owned resources. Retry DeleteStack."}
	}
	data, status, _, err := e.stackAnswer(ctx, p.region, fields)
	if err != nil {
		return nil, 0, err
	}
	gone := unknownToStacks(fields, status, data)
	if status == http.StatusOK && !p.confirmDeletion(ctx, e) {
		return nil, 0, ssmFailure{"ValidationError", "The deletion of the stack is unconfirmed. Retry DeleteStack."}
	}
	if gone || status == http.StatusOK {
		delete(rs.plans, p.id)
	}
	return data, status, nil
}

// DeleteStack acknowledges the request before deletion finishes.
func (p *routedPlan) confirmDeletion(ctx context.Context, e *localEmulator) bool {
	for {
		state, err := p.query(ctx, e, "DescribeStacks")
		if err != nil {
			return errors.Is(err, errStackGone)
		}
		switch state.Stacks[0].Status {
		case "DELETE_COMPLETE":
			return true
		case "DELETE_IN_PROGRESS":
			select {
			case <-ctx.Done():
				return false
			case <-time.After(100 * time.Millisecond):
			}
		default:
			return false
		}
	}
}

func (p *routedPlan) inReview(ctx context.Context, e *localEmulator) bool {
	stack, err := p.query(ctx, e, "DescribeStacks")
	return err == nil && stack.Stacks[0].Status == stackInReview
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
		if plan.running && plan.id != "" {
			if refusal := rs.commit(ctx, e, plan, false); refusal != "" {
				cfnError(w, ssmFailure{"ValidationError", refusal})
				return
			}
		}
		if !plan.complete() || pending[plan.id] != nil {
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
	relayStack(w, status, data)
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
