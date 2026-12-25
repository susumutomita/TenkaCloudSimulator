package aws

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

type delegatedResource struct {
	kind        string
	conditional bool
}

// The plan has already validated the syntax and bounds. Remember exactly
// which resources the backend should create, including conditional ones.
func routedDelegates(template string) (map[string]delegatedResource, error) {
	root, err := provision.Document([]byte(template))
	if err != nil {
		return nil, errors.New("invalid delegated template")
	}
	resources := routedStackFields(routedStackFields(root.Content[0])["Resources"])
	if len(resources) == 0 {
		return nil, errors.New("no delegated resources")
	}
	delegates := make(map[string]delegatedResource, len(resources))
	for id, entry := range resources {
		fields := routedStackFields(entry)
		if fields["Type"] == nil {
			return nil, errors.New("missing delegated resource type")
		}
		delegates[id] = delegatedResource{fields["Type"].Value, fields["Condition"] != nil}
	}
	return delegates, nil
}

// Composite stacks use physical resources created by the delegated stack,
// never a name lookup in the caller's account or a caller-supplied ARN.
type routedResource struct {
	StackID  string `xml:"StackId"`
	ID       string `xml:"LogicalResourceId"`
	Physical string `xml:"PhysicalResourceId"`
	Kind     string `xml:"ResourceType"`
	Status   string `xml:"ResourceStatus"`
}

func (p *routedPlan) bindings(resources []routedResource, summary bool) (map[string]string, map[string]string, error) {
	parts := strings.SplitN(p.id, ":", 6)
	invalid := errors.New("invalid physical stack binding")
	if len(resources) == 0 || len(parts) != 6 || !stsAccount.MatchString(parts[4]) {
		return nil, nil, invalid
	}
	account, region := parts[4], p.region
	refs := map[string]string{"AWS::Partition": "aws", "AWS::Region": region, "AWS::AccountId": account}
	attrs := make(map[string]string)
	for _, item := range resources {
		// ListStackResources omits StackId. Bind each such summary to a
		// physical ID already verified by DescribeStackResources at commit.
		expected, ok := p.delegates[item.ID]
		if !ok || expected.kind != item.Kind || item.Status != "CREATE_COMPLETE" || item.Physical == "" || refs[item.ID] != "" ||
			(item.StackID != p.id && !(summary && item.StackID == "")) ||
			((summary || p.created != "") && p.physical[item.ID] != item.Physical) {
			return nil, nil, invalid
		}
		refs[item.ID] = item.Physical
		switch item.Kind {
		case stackWebACL:
			acl := strings.Split(item.Physical, "|")
			if len(acl) != 3 || acl[2] != "CLOUDFRONT" && acl[2] != "REGIONAL" {
				return nil, nil, invalid
			}
			scope := "regional"
			if acl[2] == "CLOUDFRONT" {
				scope = "global"
			}
			attrs[item.ID+".Arn"] = fmt.Sprintf("arn:aws:wafv2:%s:%s:%s/webacl/%s/%s", region, account, scope, acl[0], acl[1])
		case "AWS::Logs::LogGroup":
			attrs[item.ID+".Arn"] = fmt.Sprintf("arn:aws:logs:%s:%s:log-group:%s:*", region, account, item.Physical)
		}
	}
	for id, spec := range p.delegates {
		if refs[id] == "" && (!spec.conditional || p.physical[id] != "") {
			return nil, nil, invalid
		}
	}
	return refs, attrs, nil
}

func cfnFields(action, stack string) url.Values {
	return url.Values{"Action": {action}, "StackName": {stack}, "Version": {routeVersions["cloudformation"]}}
}

// A provider call uses its own signed request. Bound response sizes and do
// not follow any redirects, even for a second loopback endpoint.
func (e *localEmulator) stackQuery(ctx context.Context, region string, fields url.Values) ([]byte, int, error) {
	resp, err := e.invoke(ctx, region, "cloudformation", http.MethodPost, "/", "application/x-www-form-urlencoded", "", []byte(fields.Encode()))
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, routeObjectLimit+1))
	if err != nil || len(data) > routeObjectLimit || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, 0, errors.New("invalid stack response")
	}
	return data, resp.StatusCode, nil
}

// stackAnswer reads the answer to one request. An answer is a complete result of
// the operation or an error with its status. Everything else is an error here.
func (e *localEmulator) stackAnswer(ctx context.Context, region string, fields url.Values) ([]byte, int, *routedResult, error) {
	data, status, err := e.stackQuery(ctx, region, fields)
	if err != nil || status >= http.StatusBadRequest {
		return data, status, nil, err
	}
	result, err := routedResponse(fields.Get("Action"), data)
	if err == nil && status != http.StatusOK {
		err = errors.New("unexpected delegated stack status")
	}
	return data, status, result, err
}

type resolvedParameter struct {
	Key   string `xml:"ParameterKey"`
	Value string `xml:"ParameterValue"`
}

// Record member boundaries so aggregate reads can preserve unknown fields,
// sibling stacks and response metadata without re-encoding the provider XML.
type routedStackMember struct {
	Name       string `xml:"StackName"`
	start, end int64

	ID         string              `xml:"StackId"`
	Status     string              `xml:"StackStatus"`
	Parameters []resolvedParameter `xml:"Parameters>member"`
	OutputKeys []string            `xml:"Outputs>member>OutputKey"`
}

func (m *routedStackMember) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	type member routedStackMember
	m.start = d.InputOffset()
	if err := d.DecodeElement((*member)(m), &start); err != nil {
		return err
	}
	m.end = d.InputOffset()
	return nil
}

type routedResult struct {
	XMLName       xml.Name
	NextToken     string
	ChangeSetName string
	StackName     string
	ID            string              `xml:"Id"`
	ChangeID      string              `xml:"ChangeSetId"`
	StackID       string              `xml:"StackId"`
	Stacks        []routedStackMember `xml:"Stacks>member"`
	Resources     []routedResource    `xml:"StackResources>member"`
	Summaries     []routedResource    `xml:"StackResourceSummaries>member"`
	Events        []routedResource    `xml:"StackEvents>member"`
	Changes       []routedResource    `xml:"Changes>member>ResourceChange"`
}

// A successful HTTP status is not proof of a particular Query operation.
func routedResponse(action string, data []byte) (*routedResult, error) {
	var response struct {
		XMLName  xml.Name
		Metadata struct{}       `xml:"ResponseMetadata"`
		Results  []routedResult `xml:",any"`
	}
	invalid := errors.New("invalid delegated stack response")
	decoder := xml.NewDecoder(bytes.NewReader(data))
	if decoder.Decode(&response) != nil || response.XMLName.Local != action+"Response" || len(bytes.TrimSpace(data[decoder.InputOffset():])) > 0 {
		return nil, invalid
	}
	if len(response.Results) == 0 && (action == "ExecuteChangeSet" || action == "DeleteChangeSet" || action == "DeleteStack") {
		return &routedResult{}, nil
	}
	if len(response.Results) != 1 || response.Results[0].XMLName.Local != action+"Result" || response.Results[0].NextToken != "" {
		return nil, invalid
	}
	return &response.Results[0], nil
}

var (
	errStackUnread  = errors.New("the delegated stack did not answer")
	errStackRunning = errors.New("the delegated stack is still being created")
	// errStackPending is the answer while only Tenka's part is missing. A client
	// repeats a throttled request by itself.
	errStackPending = ssmFailure{"Throttling", "The stack is complete in the AWS Emulator, but Tenka has not finished its part. Retry later."}
	errStackSilent  = ssmFailure{"Throttling", "The AWS Emulator did not describe the stack. Retry later."}
	errStackGone    = errors.New("the delegated stack does not exist")
)

// stackInReview is the status of a stack whose change set nobody has executed.
const stackInReview = "REVIEW_IN_PROGRESS"

// query asks the backend about the stack of the plan. Only a complete answer
// about this stack decides: a result, or the error that there is no such stack.
// Every other one is errStackUnread, because its effect is a rollback of a stack
// that can be in order.
func (p *routedPlan) query(ctx context.Context, e *localEmulator, action string) (*routedResult, error) {
	question := cfnFields(action, p.id)
	response, status, err := e.stackQuery(ctx, p.region, question)
	if err != nil {
		return nil, errStackUnread
	}
	if unknownToStacks(question, status, response) {
		return nil, errStackGone
	}
	result, err := routedResponse(action, response)
	if status != http.StatusOK || err != nil || !p.describes(action, result) {
		return nil, errStackUnread
	}
	return result, nil
}

// describes reports whether a result is about the stack of the plan. One that
// leaves the stack, its status or one of its resources out, or names another stack,
// says nothing about it.
func (p *routedPlan) describes(action string, result *routedResult) bool {
	switch action {
	case "DescribeStacks":
		return len(result.Stacks) == 1 && result.Stacks[0].ID == p.id && result.Stacks[0].Status != ""
	case "DescribeStackResources":
		for id, spec := range p.delegates {
			if !spec.conditional && !slices.ContainsFunc(result.Resources, func(resource routedResource) bool { return resource.ID == id }) {
				return false
			}
		}
		return len(result.Resources) != 0 && !slices.ContainsFunc(result.Resources, func(resource routedResource) bool { return resource.StackID != p.id })
	}
	return true
}

// commit finishes a stack that the backend creates, or rolls it back if that
// fails. The backend can need minutes for one resource, so a stack that is still
// in progress when ctx ends, or at once without wait, stays as it is. A later
// request for the stack calls commit again. The result is a refusal or "".
func (rs *routedStacks) commit(ctx context.Context, e *localEmulator, p *routedPlan, wait bool) string {
	err := rs.provision(ctx, e, p, wait)
	if p.running = errors.Is(err, errStackRunning); err == nil || p.running {
		return ""
	}
	p.failed = true
	// A logging configuration that somebody else can have changed stays, and the
	// stack with it, until an explicit DeleteStack.
	if !errors.Is(err, errRoutedWAFLogPending) {
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayDeadline)
		defer cancel()
		_, _, _ = rs.end(rollback, e, p, cfnFields("DeleteStack", p.id))
		if rs.plans[p.id] != p {
			return "Resource provisioning failed (" + err.Error() + "). Stack rollback requested."
		}
	}
	return "Resource provisioning failed. Stack cleanup remains pending. Retry DeleteStack."
}

// provision returns errStackRunning until the backend has created its resources
// and has said which.
func (rs *routedStacks) provision(ctx context.Context, e *localEmulator, p *routedPlan, wait bool) error {
	var parameters []resolvedParameter
	for {
		p.status = ""
		stack, err := p.query(ctx, e, "DescribeStacks")
		if !errors.Is(err, errStackUnread) {
			if err != nil {
				return err
			}
			p.status = stack.Stacks[0].Status
			if p.status == "CREATE_COMPLETE" {
				parameters = stack.Stacks[0].Parameters
				break
			}
			if p.status != "CREATE_IN_PROGRESS" && p.status != stackInReview {
				return errors.New("delegated resources did not complete")
			}
		}
		if !wait {
			return errStackRunning
		}
		select {
		case <-ctx.Done():
			return errStackRunning
		case <-time.After(200 * time.Millisecond):
		}
	}
	// A caller that leaves now must not cause a rollback.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayDeadline)
	defer cancel()
	list, err := p.query(ctx, e, "DescribeStackResources")
	if errors.Is(err, errStackUnread) {
		return errStackRunning // Nothing has changed yet, so the next request can try again.
	}
	if err != nil {
		return err
	}
	refs, attrs, err := p.bindings(list.Resources, false)
	if err != nil {
		return err
	}
	for _, resource := range list.Resources {
		p.physical[resource.ID] = resource.Physical
	}
	refs["AWS::StackName"], refs["AWS::StackId"] = p.name, p.id
	for _, param := range parameters {
		if _, exists := refs[param.Key]; exists || param.Key == "" || param.Value == "****" {
			return errors.New("unusable stack parameter")
		}
		refs[param.Key] = param.Value
	}
	if len(p.poolMFA) > 0 {
		if err := p.configureMFA(ctx, e); err != nil {
			return err
		}
		p.created = time.Now().UTC().Format(time.RFC3339)
		return nil
	}
	if len(p.aclSpecs) > 0 {
		if err := rs.prepareEdge(p, refs, attrs); err != nil {
			return err
		}
	}
	// Validate the entire plan before the first write.
	configs := make([]map[string]any, len(p.leaves))
	values := newStackValues(refs, attrs)
	for i, leaf := range p.leaves {
		value, err := values.resolve(leaf.Properties)
		if err != nil || leaf.Type != routedLoggingType || !validRoutedWAFLog(p.region, object(value)) {
			return errors.New("unsupported stack resource properties")
		}
		configs[i] = object(value)
		arn := stringValue(configs[i]["ResourceArn"])
		if rs.edge && strings.Contains(arn, ":global/") && p.edgeOwner(arn) == nil {
			return errors.New("unexpected global WebACL owner")
		}
		p.physical[leaf.LogicalID] = arn
	}
	regional := 0
	for _, config := range configs {
		if acl := p.edgeOwner(stringValue(config["ResourceArn"])); acl != nil {
			acl.logging = config
			continue
		}
		// The time for one request can be too short for all. The next one goes on
		// after the last configuration that this plan has confirmed.
		if regional >= p.done {
			if err := p.createLog(ctx, e, regional, config); err != nil {
				return err
			}
			p.done++
		}
		regional++
	}
	p.created = time.Now().UTC().Format(time.RFC3339)
	return nil
}

// createLog creates the configuration with this place in the plan. One that a Put
// can have stored remains a cleanup obligation until the owner confirms absence,
// so p.owned also tells a later run which ones were sent.
func (p *routedPlan) createLog(ctx context.Context, e *localEmulator, place int, config map[string]any) error {
	before := place < len(p.owned)
	sent, err := e.createRoutedWAFLog(ctx, p.region, config, before)
	if sent && !before {
		p.owned = append(p.owned, config)
	}
	return err
}

func (p *routedPlan) cleanup(ctx context.Context, e *localEmulator) error {
	for len(p.owned) > 0 {
		last := len(p.owned) - 1
		if err := e.deleteRoutedWAFLog(ctx, p.region, p.owned[last]); err != nil {
			return err
		}
		p.owned = p.owned[:last]
	}
	return nil
}
