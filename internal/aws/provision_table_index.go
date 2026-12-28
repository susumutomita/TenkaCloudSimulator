package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const (
	stackTable     = "AWS::DynamoDB::Table"
	readsTable     = "DescribeTable"
	changesTable   = "UpdateTable"
	tableIndexesOf = "GlobalSecondaryIndexes"
)

// keepIndexes returns the tables whose indexes the update changes.
func (s *stackProvisioner) keepIndexes(ctx context.Context, region, stack string, template *provision.Template, present []byte, input stackInput) ([]string, error) {
	if !s.provisions(stackTable) || !template.Has(stackTable) {
		return nil, nil
	}
	now, was, err := s.values(ctx, region, stack, template, present, input)
	if was == nil {
		return nil, err
	}
	ids, err := s.emulator.stackIDs(ctx, region, stack, func(resource stackResource) string {
		if strings.HasPrefix(resource.Status, "DELETE_") {
			return ""
		}
		return resource.Physical
	})
	if err != nil {
		return nil, err
	}
	return template.KeepIndexes(*now, *was, ids)
}

// tableIndex is a global secondary index in a template and in the API.
type tableIndex struct {
	IndexName  string
	KeySchema  []any
	Projection struct {
		ProjectionType   string
		NonKeyAttributes []string `json:",omitempty"`
	}
	ProvisionedThroughput *indexUnits `json:",omitempty"`
	OnDemandThroughput    *indexUnits `json:",omitempty"`
	WarmThroughput        *indexUnits `json:",omitempty"`
	// CloudFormation sets these through other operations.
	ContributorInsightsSpecification, ResourcePolicy any `json:",omitempty"`
}

type indexUnits struct {
	ReadCapacityUnits, WriteCapacityUnits     json.Number `json:",omitempty"`
	MaxReadRequestUnits, MaxWriteRequestUnits json.Number `json:",omitempty"`
	ReadUnitsPerSecond, WriteUnitsPerSecond   json.Number `json:",omitempty"`
}

// shape is what no update changes.
func (i tableIndex) shape() tableIndex {
	i.ProvisionedThroughput, i.OnDemandThroughput, i.WarmThroughput = nil, nil, nil
	i.ContributorInsightsSpecification, i.ResourcePolicy = nil, nil
	slices.Sort(i.Projection.NonKeyAttributes)
	return i
}

type indexPart struct {
	AttributeDefinitions   []any
	GlobalSecondaryIndexes []tableIndex
}

func (p indexPart) index(name string) (tableIndex, bool) {
	at := slices.IndexFunc(p.GlobalSecondaryIndexes, func(one tableIndex) bool { return one.IndexName == name })
	if at < 0 {
		return tableIndex{}, false
	}
	return p.GlobalSecondaryIndexes[at], true
}

// tableIndexes brings the global secondary indexes of a table from what a stack stated
// before to what it states now, through the API of the emulator and with the limits that
// CloudFormation has. The table itself belongs to the emulator's CloudFormation.
func (c *provisionChannel) tableIndexes(ctx context.Context, region string, request customRequest) error {
	type properties struct {
		TableName      string
		Wanted, Before indexPart
	}
	var table, earlier properties
	if json.Unmarshal(request.ResourceProperties, &table) != nil || len(request.OldResourceProperties) != 0 && json.Unmarshal(request.OldResourceProperties, &earlier) != nil {
		return provision.NewFault(changesTable, tableIndexesOf, "invalid indexes of a table")
	}
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return about(changesTable, "StackId", err)
	}
	next, last := table.Wanted, table.Before
	switch {
	case request.RequestType == "Update":
		last = earlier.Wanted
	case request.RequestType == "Delete" && strings.Contains(status, "ROLLBACK"):
		next, last = last, next
	case request.RequestType == "Delete":
		return nil // The table ends too, or another one takes its place.
	}
	if err := c.owns(ctx, region, request, strings.TrimSuffix(request.LogicalResourceId, provision.TableIndexesSuffix), stackTable, table.TableName); err != nil {
		return about(changesTable, "TableName", err)
	}
	present, err := c.settledTable(ctx, region, table.TableName)
	if err != nil {
		return err
	}
	var updates, changes []map[string]any
	for _, one := range next.GlobalSecondaryIndexes {
		has, exists := present.index(one.IndexName)
		earlier, _ := last.index(one.IndexName)
		switch {
		case !reflect.DeepEqual([]any{earlier.ContributorInsightsSpecification, earlier.ResourcePolicy}, []any{one.ContributorInsightsSpecification, one.ResourcePolicy}):
			return provision.NewFault(changesTable, tableIndexesOf, "the simulator cannot change ContributorInsightsSpecification and ResourcePolicy of an index of a table that exists")
		case !exists:
			one.ContributorInsightsSpecification, one.ResourcePolicy = nil, nil
			changes = append(changes, map[string]any{"Create": one})
		case !reflect.DeepEqual(has.shape(), one.shape()):
			return provision.NewFault(changesTable, tableIndexesOf, "Cannot update GSI's properties other than Provisioned Throughput and Contributor Insights Specification. You can create a new GSI with a different name.")
		default:
			update := map[string]any{}
			for name, units := range map[string][3]*indexUnits{
				"ProvisionedThroughput": {one.ProvisionedThroughput, earlier.ProvisionedThroughput, has.ProvisionedThroughput},
				"OnDemandThroughput":    {one.OnDemandThroughput, earlier.OnDemandThroughput, has.OnDemandThroughput},
				"WarmThroughput":        {one.WarmThroughput, earlier.WarmThroughput, has.WarmThroughput},
			} {
				// Auto scaling can have changed the capacity that the template states.
				if units[0] != nil && !reflect.DeepEqual(units[0], units[1]) && !reflect.DeepEqual(units[0], units[2]) {
					update[name] = units[0]
				}
			}
			if len(update) != 0 {
				update["IndexName"] = one.IndexName
				updates = append(updates, map[string]any{"Update": update})
			}
		}
	}
	for _, one := range last.GlobalSecondaryIndexes {
		_, stays := next.index(one.IndexName)
		if _, exists := present.index(one.IndexName); exists && !stays {
			changes = append(changes, map[string]any{"Delete": map[string]any{"IndexName": one.IndexName}})
		}
	}
	if len(changes) > 1 {
		return provision.NewFault(changesTable, tableIndexesOf, "Cannot perform more than one GSI creation or deletion in a single update")
	}
	if len(updates)+len(changes) == 0 {
		return nil
	}
	account := strings.Split(request.StackId, ":")[4]
	if err := c.allow(ctx, region, request, "dynamodb:"+changesTable, tableIndexesOf, "arn:aws:dynamodb:"+region+":"+account+":table/"+table.TableName, nil); err != nil {
		return err
	}
	for _, step := range [][]map[string]any{updates, changes} {
		if len(step) == 0 {
			continue
		}
		input := map[string]any{"TableName": table.TableName, "GlobalSecondaryIndexUpdates": step}
		if step[0]["Create"] != nil {
			input["AttributeDefinitions"] = next.AttributeDefinitions
		}
		if err := c.dynamoDB(ctx, region, changesTable, input, nil); err != nil {
			return err
		}
		if _, err := c.settledTable(ctx, region, table.TableName); err != nil {
			return err
		}
	}
	return nil
}

func (c *provisionChannel) dynamoDB(ctx context.Context, region, operation string, input, output any) error {
	return c.emulator.jsonCall(ctx, region, "dynamodb", sqsMedia, operation, input, output)
}

// settledTable waits until neither a table nor one of its indexes changes, and returns
// the indexes. AWS refuses another change until then.
func (c *provisionChannel) settledTable(ctx context.Context, region, name string) (indexes indexPart, err error) {
	for {
		var answer struct {
			Table struct {
				TableStatus            string
				GlobalSecondaryIndexes []struct {
					tableIndex
					IndexStatus string
				}
			}
		}
		if err := c.dynamoDB(ctx, region, readsTable, map[string]string{"TableName": name}, &answer); err != nil {
			return indexes, err
		}
		settled := answer.Table.TableStatus == "ACTIVE"
		indexes = indexPart{}
		for _, one := range answer.Table.GlobalSecondaryIndexes {
			settled = settled && one.IndexStatus == "ACTIVE"
			indexes.GlobalSecondaryIndexes = append(indexes.GlobalSecondaryIndexes, one.tableIndex)
		}
		if settled {
			return indexes, nil
		}
		select {
		case <-ctx.Done():
			return indexes, provision.NewFault(readsTable, "TableName", provision.Word("the table is still "+cmp.Or(answer.Table.TableStatus, "unknown")))
		case <-time.After(c.pause):
		}
	}
}
