package aws

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The names, after EmulatorResourcesPath, of what the console shows of one
// stack. The query names the stack by its ID, which a deleted stack keeps.
const (
	stackEventsList    = "stack-events"
	stackResourcesList = "stack-resources"
	stackOutputsList   = "stack-outputs"
)

const stackRowLimit = 1000

// sharedPartWait is how long a read of one stack waits for a request that
// changes a stack. The console asks again soon, and shows the rest until then.
const sharedPartWait = time.Second

// stackRow is an event or a resource of a stack.
type stackRow struct {
	ID       string `xml:"EventId"`
	Logical  string `xml:"LogicalResourceId"`
	Physical string `xml:"PhysicalResourceId"`
	Type     string `xml:"ResourceType"`
	Status   string `xml:"ResourceStatus"`
	Reason   string `xml:"ResourceStatusReason"`
	Time     string `xml:"Timestamp"`
	Changed  string `xml:"LastUpdatedTimestamp"`
}

// aid reports whether Tenka put the resource into the template to make another
// one work. CloudFormation has no such row. A failed one explains the failure.
func (s stackRow) aid() bool {
	return strings.HasPrefix(s.Type, "Custom::Tenka") && !strings.HasSuffix(s.Status, "_FAILED")
}

func (s stackRow) at() time.Time {
	at, _ := time.Parse(time.RFC3339Nano, cmp.Or(s.Time, s.Changed))
	return at
}

func (s stackRow) item() resourceItem {
	item := resourceItem{"logical": s.Logical, "physical": s.Physical, "type": s.Type, "status": s.Status, "reason": s.Reason, "time": cmp.Or(s.Time, s.Changed)}
	if s.ID != "" {
		item["id"] = s.ID
	}
	return item
}

// serveStack answers with the events, resources or outputs of one stack. Partial
// says that Tenka's part of it is missing, or cannot be read now.
func (r *ServiceRoutes) serveStack(ctx context.Context, w http.ResponseWriter, list, region string, query url.Values) {
	stack := query.Get("stack")
	_, rest, _ := strings.Cut(stack, ":stack/")
	name, _, _ := strings.Cut(rest, "/")
	if len(query["stack"]) != 1 || stackRegion(stack, name) != region {
		resourceError(w, http.StatusBadRequest, "Name one stack of this Region by its ID.")
		return
	}
	read := func(call resourceCall, answer any) error { return r.emulator.readResources(ctx, region, call, answer) }
	items, truncated, partial, err := []resourceItem{}, false, false, error(nil)
	if list == stackOutputsList {
		items, partial, err = r.stackOutputs(ctx, read, region, stack, name)
	} else {
		var rows []stackRow
		rows, truncated, partial, err = r.stackRows(ctx, read, list, region, stack, name)
		for _, row := range rows {
			if !row.aid() {
				items = append(items, row.item())
			}
		}
	}
	if err != nil {
		detailError(w, err, "ValidationError", "The AWS Emulator has no such stack.")
		return
	}
	resourceAnswer(w, http.StatusOK, map[string]any{"Service": list, "Region": region, "Items": items, "Truncated": truncated, "Partial": partial})
}

// stackRows reads the events of a stack, the newest one first, or its resources.
func (r *ServiceRoutes) stackRows(ctx context.Context, read resourceReader, list, region, stack, name string) (rows []stackRow, truncated, partial bool, err error) {
	events := list == stackEventsList
	operation := map[bool]string{true: "DescribeStackEvents", false: "ListStackResources"}[events]
	tokens, known := map[[sha256.Size]byte]bool{}, map[string]bool{}
	for token := ""; ; {
		page, next, err := stackPage(read, operation, stack, token)
		if err != nil {
			return nil, false, false, err
		}
		for _, row := range page {
			// An event that arrives between two pages moves the others.
			if row.ID == "" || !known[row.ID] {
				rows, known[row.ID] = append(rows, row), true
			}
		}
		if len(rows) >= stackRowLimit {
			rows, truncated = rows[:stackRowLimit], len(rows) > stackRowLimit || next != ""
			break
		}
		if next == "" {
			break
		}
		digest := sha256.Sum256([]byte(next))
		if tokens[digest] {
			return nil, false, false, errors.New("the AWS Emulator repeated a page token")
		}
		tokens[digest], token = true, next
	}
	own, _, whole := r.sharedPart(ctx, region, stack, name)
	rows = append(rows, own...)
	if events {
		if !whole {
			rows = slices.DeleteFunc(rows, func(row stackRow) bool { return row.Physical == stack && row.Status == "CREATE_COMPLETE" })
		}
		if len(own) != 0 {
			slices.SortStableFunc(rows, func(a, b stackRow) int { return b.at().Compare(a.at()) })
		}
	}
	return rows, truncated, !whole, nil
}

func stackPage(read resourceReader, operation, stack, token string) ([]stackRow, string, error) {
	type list struct {
		strangers
		Members []stackRow `xml:"member"`
	}
	var answer struct {
		Events struct {
			Rows *list  `xml:"StackEvents"`
			Next string `xml:"NextToken"`
		} `xml:"DescribeStackEventsResult"`
		Resources struct {
			Rows *list  `xml:"StackResourceSummaries"`
			Next string `xml:"NextToken"`
		} `xml:"ListStackResourcesResult"`
	}
	parameters := url.Values{"StackName": {stack}}
	if token != "" {
		parameters.Set("NextToken", token)
	}
	if err := read(resourceCall{service: "cloudformation", operation: operation, parameters: parameters}, &answer); err != nil {
		return nil, "", err
	}
	rows, next := answer.Events.Rows, answer.Events.Next
	if rows == nil {
		rows, next = answer.Resources.Rows, answer.Resources.Next
	}
	if rows == nil || rows.found() || slices.ContainsFunc(rows.Members, func(row stackRow) bool { return row.Logical == "" || row.Status == "" }) {
		return nil, "", errNoResourceList
	}
	return rows.Members, next, nil
}

func (r *ServiceRoutes) stackOutputs(ctx context.Context, read resourceReader, region, stack, name string) (items []resourceItem, partial bool, err error) {
	type output struct {
		Key    string `xml:"OutputKey"`
		Value  string `xml:"OutputValue"`
		Text   string `xml:"Description"`
		Export string `xml:"ExportName"`
	}
	var answer struct {
		Stacks []struct {
			ID      string   `xml:"StackId"`
			Outputs []output `xml:"Outputs>member"`
		} `xml:"DescribeStacksResult>Stacks>member"`
	}
	if err := read(resourceCall{service: "cloudformation", operation: "DescribeStacks", parameters: url.Values{"StackName": {stack}}}, &answer); err != nil {
		return nil, false, err
	}
	if len(answer.Stacks) != 1 || answer.Stacks[0].ID != stack {
		return nil, false, errOtherResource
	}
	_, own, whole := r.sharedPart(ctx, region, stack, name)
	outputs := answer.Stacks[0].Outputs
	for _, key := range slices.Sorted(maps.Keys(own)) {
		outputs = append(outputs, output{Key: key, Value: own[key]})
	}
	items = []resourceItem{}
	for _, o := range outputs {
		items = append(items, resourceItem{"key": o.Key, "value": o.Value, "description": o.Text, "export": o.Export})
	}
	return items, !whole, nil
}

// sharedPart returns the resources and outputs that Tenka adds to a stack. It is
// not whole while they are missing, or while another request holds the stacks.
func (r *ServiceRoutes) sharedPart(ctx context.Context, region, stack, name string) (rows []stackRow, outputs map[string]string, whole bool) {
	composite := r.stacks
	if composite == nil {
		return nil, nil, true
	}
	ctx, cancel := context.WithTimeout(ctx, sharedPartWait)
	defer cancel()
	release, err := composite.mu.read(ctx)
	if err != nil {
		return nil, nil, false
	}
	defer release()
	if composite.unfinished(region, stack, name) != nil {
		return nil, nil, false
	}
	p := composite.plans[stack]
	if p == nil || p.region != region {
		return nil, nil, true
	}
	for _, leaf := range slices.Concat(p.aclSpecs, p.leaves) {
		rows = append(rows, stackRow{ID: p.changeID + "-" + leaf.LogicalID, Logical: leaf.LogicalID, Physical: p.physical[leaf.LogicalID], Type: leaf.Type, Status: "CREATE_COMPLETE", Time: p.created})
	}
	return rows, maps.Clone(p.outputs), true
}
