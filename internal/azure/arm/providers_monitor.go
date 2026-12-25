package arm

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/kusto"
)

// The types that the data plane of Azure Monitor Logs reads.
const (
	WorkspaceType      = "Microsoft.OperationalInsights/workspaces"
	TableType          = "Microsoft.OperationalInsights/workspaces/tables"
	CollectionRuleType = "Microsoft.Insights/dataCollectionRules"
)

var operationalInsights = &Provider{
	Namespace: "Microsoft.OperationalInsights", APIVersion: "2025-07-01", Title: "Log Analytics", Issues: catalogIssue,
	// -1 is documented as "the retention of the workspace, or of the table".
	Extensible: []string{"TableProperties.retentionInDays", "TableProperties.totalRetentionInDays"},
	Types: []*ResourceType{{
		Name: "workspaces", Title: "Log Analytics workspaces", Limit: 10,
		NamePattern: name(`^[A-Za-z0-9][A-Za-z0-9-]{2,61}[A-Za-z0-9]$`),
		Generate:    map[string]any{"properties.customerId": "$uuid", "properties.createdDate": "$created", "properties.modifiedDate": "$now"},
		Unsupported: map[string]string{
			"properties.defaultDataCollectionRuleResourceId": "it is for data that agents and Azure resources send, which the simulator does not have.",
			"properties.replication":                         "workspace replication is not simulated.",
			"properties.failover":                            "workspace failover is not simulated.",
			"properties.features.clusterResourceId":          "dedicated clusters are not in the catalog.",
		},
		Check: func(c *Change) error {
			if text(c.Document, "properties.sku.name") == "" {
				assign(c.Document, "properties.sku.name", "PerGB2018")
			}
			for _, table := range c.Children["workspaces/tables"] {
				if byDefault(table) {
					defaultRetention(table, c.Document)
					c.Changed = append(c.Changed, table)
				}
			}
			return rangeCheck(c, "properties.retentionInDays", 30, 730)
		},
		Form: []string{"properties.sku.name", "properties.retentionInDays"}, Defaults: map[string]any{"properties.sku.name": "PerGB2018", "properties.retentionInDays": int64(30)},
	}, {
		Name: "workspaces/tables", Title: "Log Analytics tables", Limit: 50,
		NamePattern: name(`^[A-Za-z][A-Za-z0-9_]{0,59}_CL$`),
		Unsupported: map[string]string{
			"properties.restoredLogs":  "restored logs are not simulated.",
			"properties.searchResults": "search jobs are not simulated.",
		},
		Check:    checkTable,
		Form:     []string{"properties.schema.columns", "properties.retentionInDays"},
		Defaults: map[string]any{"properties.schema.columns": []any{column("TimeGenerated", "dateTime"), column("Message", "string")}},
	}},
	Bindings: append(standard("workspaces", "Workspaces_CreateOrUpdate", "Workspaces_Get", "Workspaces_Update", "Workspaces_Delete", "Workspaces_ListByResourceGroup", "Workspaces_List",
		map[string][]string{"Workspaces_Delete": {"force"}}),
		Binding{Operation: "Tables_CreateOrUpdate", Kind: Put, Type: "workspaces/tables"}, Binding{Operation: "Tables_Get", Kind: Get, Type: "workspaces/tables"},
		Binding{Operation: "Tables_Update", Kind: Patch, Type: "workspaces/tables"}, Binding{Operation: "Tables_Delete", Kind: Delete, Type: "workspaces/tables"},
		Binding{Operation: "Tables_ListByWorkspace", Kind: List, Type: "workspaces/tables"}),
	Bounds: []string{
		"Custom tables (names that end with _CL) with the Analytics plan take records through a data collection rule and answer queries at /_simulator/providers/azure-monitor. There are no tables of Azure services, agents, shared keys, saved searches or alerts.",
		"A table that is changed or deleted takes effect at once. Deleting a table or a workspace deletes its records; deleted-workspace recovery is not simulated (force is accepted and changes nothing).",
		"Workspace retention must be 30-730 days and that of a table 4-730 days; tables without a value of their own follow the workspace. Long-term retention, search jobs, restore and the plans Basic and Auxiliary are refused.",
		"The daily cap of a workspace is stored and not enforced: the simulator has fixed bounds instead. Failover, replication and every other operation are not implemented (HTTP 501).",
	},
}

var insights = &Provider{
	Namespace: "Microsoft.Insights", APIVersion: "2023-03-11", Title: "Azure Monitor", Issues: catalogIssue,
	// The kind Direct and streams with names of their own are documented, and are
	// not in the enumerations.
	Extensible: []string{"DataCollectionRuleResource.kind", "DataFlow.streams"},
	Types: []*ResourceType{{
		Name: "dataCollectionRules", Title: "Data collection rules", Limit: 50,
		NamePattern: name(`^[A-Za-z0-9][A-Za-z0-9_.-]{1,62}[A-Za-z0-9]$`),
		Unsupported: map[string]string{
			"properties.dataSources":              "agents and other sources are not simulated; send records to the Logs Ingestion API.",
			"properties.agentSettings":            "agents are not simulated.",
			"properties.references":               "enrichment of records is not simulated.",
			"properties.dataCollectionEndpointId": "data collection endpoints are not in the catalog; a rule of the kind Direct has endpoints of its own.",
		},
		Check: checkCollectionRule,
		Form:  []string{"kind", "properties.streamDeclarations", "properties.destinations.logAnalytics", "properties.dataFlows"},
		Defaults: map[string]any{"kind": "Direct",
			"properties.streamDeclarations":        map[string]any{"Custom-MyTable_CL": map[string]any{"columns": []any{column("TimeGenerated", "datetime"), column("Message", "string")}}},
			"properties.destinations.logAnalytics": []any{map[string]any{"name": "workspace", "workspaceResourceId": "the resource ID of a workspace in the same region"}},
			"properties.dataFlows":                 []any{map[string]any{"streams": []any{"Custom-MyTable_CL"}, "destinations": []any{"workspace"}, "outputStream": "Custom-MyTable_CL", "transformKql": "source"}}},
	}},
	Bindings: standard("dataCollectionRules", "DataCollectionRules_Create", "DataCollectionRules_Get", "DataCollectionRules_Update", "DataCollectionRules_Delete",
		"DataCollectionRules_ListByResourceGroup", "DataCollectionRules_ListBySubscription", map[string][]string{"DataCollectionRules_Delete": {"deleteAssociations"}}),
	Bounds: []string{
		"Only rules of the kind Direct: records of declared streams (Custom-...) go to custom tables of Log Analytics workspaces in the same region. Every other source, destination and built-in stream is refused.",
		"Send records to /_simulator/providers/azure-monitor/dataCollectionRules/{immutableId}/streams/{stream}. The address in properties.endpoints is no address of the simulator.",
		"transformKql allows the operators where, extend, project, project-away, project-rename, print and datatable with a part of the functions; the rest is refused with its place when the rule is written.",
		"Associations, metric alerts, diagnostic settings, activity logs and every other operation are not implemented (HTTP 501).",
	},
}

func column(name, kind string) map[string]any { return map[string]any{"name": name, "type": kind} }

// defaultRetention gives a table the retention of its workspace.
func defaultRetention(table, workspace map[string]any) {
	days, ok := number(workspace, "properties.retentionInDays")
	if !ok {
		days = 30
	}
	assign(table, "properties.retentionInDays", days)
	assign(table, "properties.retentionInDaysAsDefault", true)
	assign(table, "properties.totalRetentionInDays", days)
}

// The documented rules for the names of columns, and the names that the
// service uses itself.
var (
	columnName      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,44}$`)
	reservedColumns = []string{"id", "BilledSize", "IsBillable", "InvalidTimeGenerated", "TenantId", "Title", "Type", "UniqueId"}
)

const maxColumns = 500

func checkTable(c *Change) error {
	if plan := text(c.Document, "properties.plan"); plan != "" && plan != "Analytics" {
		return refuse("The table plan '%s' is not simulated; use Analytics.", plan)
	}
	assign(c.Document, "properties.plan", "Analytics")
	// The document can share its parts with the request, so that is read first.
	days, given := number(c.Request, "properties.retentionInDays")
	total, long := number(c.Request, "properties.totalRetentionInDays")
	switch {
	case given && days != -1:
		if days < 4 {
			return refuse("properties.retentionInDays must be 4 to 730, or -1 for that of the workspace.")
		}
		assign(c.Document, "properties.retentionInDaysAsDefault", false)
	case given, !present(c.Document, "properties.retentionInDays"), byDefault(c.Document):
		defaultRetention(c.Document, c.Parent)
	}
	days, _ = number(c.Document, "properties.retentionInDays")
	if long && total != -1 && total != days {
		return refuse("Long-term retention is not simulated: totalRetentionInDays must be the same as retentionInDays, which is %d.", days)
	}
	assign(c.Document, "properties.totalRetentionInDays", days)
	assign(c.Document, "properties.totalRetentionInDaysAsDefault", true)
	assign(c.Document, "properties.archiveRetentionInDays", int64(0))

	// The name in the schema can differ in the letter case only; that of the
	// resource was already kept from the first write.
	table := text(c.Document, "name")
	if other := text(c.Document, "properties.schema.name"); other != "" && !strings.EqualFold(other, table) {
		return refuse("properties.schema.name must be the name of the table, '%s'.", table)
	}
	assign(c.Document, "properties.schema.name", table)
	list, _ := lookup(c.Document, "properties.schema.columns")
	items, _ := list.([]any)
	if len(items) == 0 || len(items) > maxColumns {
		return refuse("properties.schema.columns must have 1 to %d columns.", maxColumns)
	}
	before := tableColumns(c.Previous)
	seen := map[string]bool{}
	for _, item := range items {
		column, _ := item.(map[string]any)
		name, kind := text(column, "name"), text(column, "type")
		switch {
		case !columnName.MatchString(name) || slices.ContainsFunc(reservedColumns, func(r string) bool { return strings.EqualFold(r, name) }):
			return refuse("The column name '%.64s' is not allowed: it must start with a letter, have at most 45 letters, digits and underscores, and be no name of a system column.", name)
		case seen[strings.ToLower(name)]:
			return refuse("There are two columns with the name '%s'.", name)
		case kind == "":
			return refuse("The column '%s' needs a type.", name)
		}
		seen[strings.ToLower(name)] = true
		if old, ok := before[name]; ok && old != kind {
			return refuse("The type of the column '%s' cannot be changed from %s to %s.", name, old, kind)
		}
	}
	if tableColumns(c.Document)["TimeGenerated"] != "dateTime" {
		return refuse("A table needs the column TimeGenerated of the type dateTime.")
	}
	assign(c.Document, "properties.schema.standardColumns", []any{column("TenantId", "string"), column("Type", "string")})
	assign(c.Document, "properties.schema.tableType", "CustomLog")
	assign(c.Document, "properties.schema.tableSubType", "DataCollectionRuleBased")
	return nil
}

// byDefault tells whether a table follows the retention of its workspace.
func byDefault(table map[string]any) bool {
	value, _ := lookup(table, "properties.retentionInDaysAsDefault")
	return value == true
}

// tableColumns are the types of the columns of a table by their names.
func tableColumns(table map[string]any) map[string]string {
	list, _ := lookup(table, "properties.schema.columns")
	return columnTypes(list)
}

func columnTypes(list any) map[string]string {
	out := map[string]string{}
	items, _ := list.([]any)
	for _, item := range items {
		column, _ := item.(map[string]any)
		out[text(column, "name")] = text(column, "type")
	}
	return out
}

// The documented limits of a data collection rule.
const (
	maxFlows          = 20
	maxStreams        = 20
	maxWorkspaces     = 10
	maxTransformation = 15360

	// transformationWork is for the check of all flows of a rule. No record is
	// read there, so it is far more than a usual rule needs.
	transformationWork = 1 << 25
)

func checkCollectionRule(c *Change) error {
	if kind := text(c.Document, "kind"); kind != "Direct" {
		return refuse("The kind of a data collection rule must be Direct in the simulator, which takes records from the Logs Ingestion API only.")
	}
	id := text(c.Previous, "properties.immutableId")
	host := text(c.Previous, "properties.endpoints.logsIngestion")
	if id == "" {
		id = "dcr-" + strings.ReplaceAll(newUUID(), "-", "")
		host = "https://" + strings.ToLower(strings.Trim(columnless.ReplaceAllString(c.Name, "-"), "-")) + "-" + id[4:8] + "." + text(c.Document, "location") + "-1.ingest.monitor.azure.com"
	}
	assign(c.Document, "properties.immutableId", id)
	assign(c.Document, "properties.endpoints", map[string]any{"logsIngestion": host})

	streams, _ := lookup(c.Document, "properties.streamDeclarations")
	declared, _ := streams.(map[string]any)
	if len(declared) == 0 || len(declared) > maxStreams {
		return refuse("properties.streamDeclarations must have 1 to %d streams.", maxStreams)
	}
	for _, name := range sortedKeys(declared) {
		stream, _ := declared[name].(map[string]any)
		columns, _ := stream["columns"].([]any)
		if !strings.HasPrefix(name, "Custom-") || len(name) > 100 {
			return refuse("The name of the stream '%.100s' must start with 'Custom-'.", name)
		}
		if len(columns) == 0 || len(columns) > maxColumns || len(columnTypes(columns)) != len(columns) {
			return refuse("The stream '%s' must have 1 to %d columns with names of their own.", name, maxColumns)
		}
		for column, kind := range columnTypes(columns) {
			if column == "" || len(column) > 128 || kind == "" {
				return refuse("Every column of the stream '%s' needs a name of at most 128 characters and a type.", name)
			}
		}
	}
	workspaces, err := collectionWorkspaces(c)
	if err != nil {
		return err
	}
	flows, _ := lookup(c.Document, "properties.dataFlows")
	list, _ := flows.([]any)
	if len(list) == 0 || len(list) > maxFlows {
		return refuse("properties.dataFlows must have 1 to %d flows.", maxFlows)
	}
	budget := kusto.NewBudget(context.Background(), transformationWork, transformationWork)
	for _, item := range list {
		flow, _ := item.(map[string]any)
		if err := checkFlow(c, flow, declared, workspaces, budget); err != nil {
			return err
		}
	}
	return nil
}

var columnless = regexp.MustCompile(`[^A-Za-z0-9]+`)

// collectionWorkspaces checks the destinations and returns the IDs of their
// workspaces by the names of the destinations.
func collectionWorkspaces(c *Change) (map[string]string, error) {
	value, _ := lookup(c.Document, "properties.destinations")
	destinations, _ := value.(map[string]any)
	for name := range destinations {
		if name != "logAnalytics" {
			return nil, refuse("The destination '%s' is not simulated; use logAnalytics.", name)
		}
	}
	list, _ := destinations["logAnalytics"].([]any)
	if len(list) == 0 || len(list) > maxWorkspaces {
		return nil, refuse("properties.destinations.logAnalytics must have 1 to %d workspaces.", maxWorkspaces)
	}
	out := map[string]string{}
	for _, item := range list {
		destination, _ := item.(map[string]any)
		name, id := text(destination, "name"), text(destination, "workspaceResourceId")
		if _, twice := out[name]; name == "" || twice {
			return nil, refuse("Every destination needs a name of its own.")
		}
		workspace, err := c.Find(id, WorkspaceType)
		if err != nil {
			return nil, err
		}
		// The data plane finds the workspace by this spelling of its ID.
		if workspace == nil || !strings.EqualFold(text(workspace, "id"), id) {
			return nil, fail(400, "InvalidResourceReference", "The workspace of the destination '%s' was not found in this subscription.", name)
		}
		if text(workspace, "location") != text(c.Document, "location") {
			return nil, refuse("The workspace of the destination '%s' must be in the region of the data collection rule.", name)
		}
		destination["workspaceId"] = text(workspace, "properties.customerId")
		out[name] = text(workspace, "id")
	}
	return out, nil
}

func checkFlow(c *Change, flow, declared map[string]any, workspaces map[string]string, budget *kusto.Budget) error {
	for _, member := range []string{"builtInTransform", "captureOverflow"} {
		if value := flow[member]; value != nil && value != false {
			return refuse("The member '%s' of a data flow is not simulated.", member)
		}
	}
	streams, destinations := strings_(flow, "streams"), strings_(flow, "destinations")
	output, transform := text(flow, "outputStream"), text(flow, "transformKql")
	if len(streams) == 0 || len(streams) > maxStreams || len(destinations) == 0 || len(destinations) > maxWorkspaces {
		return refuse("Every data flow needs 1 to %d streams and 1 to %d destinations.", maxStreams, maxWorkspaces)
	}
	if output == "" && len(streams) == 1 {
		output = streams[0]
	}
	name, custom := strings.CutPrefix(output, "Custom-")
	if !custom || !strings.HasSuffix(name, "_CL") {
		return refuse("A data flow needs an outputStream such as 'Custom-MyTable_CL'.")
	}
	if transform != "" && (len(streams) > 1 || len(transform) > maxTransformation) {
		return refuse("A data flow with a transformKql needs exactly one stream, and the transformation has at most %d characters.", maxTransformation)
	}
	var tables []map[string]any
	for _, destination := range destinations {
		workspace, ok := workspaces[destination]
		if !ok {
			return refuse("The destination '%.100s' of a data flow is not in properties.destinations.", destination)
		}
		table, err := c.Find(workspace+"/tables/"+name, TableType)
		if err != nil {
			return err
		}
		if table == nil || text(table, "name") != name {
			return refuse("The table '%.100s' of an output stream does not exist in the workspace of the destination '%.100s'.", name, destination)
		}
		tables = append(tables, table)
	}
	for _, stream := range streams {
		source, _ := declared[stream].(map[string]any)
		if source == nil {
			return refuse("The stream '%.100s' of a data flow is not in properties.streamDeclarations.", stream)
		}
		columns, _ := source["columns"].([]any)
		made, err := Transformation(columns, transform, nil, time.Unix(0, 0), budget)
		if err != nil {
			return refuse("The transformation for '%.100s' is not valid: %s", output, err)
		}
		if transform != "" && !slices.Contains(made.Columns, kusto.Column{Name: "TimeGenerated", Type: kusto.Datetime}) {
			return refuse("The transformation for '%.100s' must make the column TimeGenerated of the type datetime.", output)
		}
		// A column that the table does not have is not stored.
		for _, table := range tables {
			stored := tableColumns(table)
			for _, column := range made.Columns {
				if kind, ok := stored[column.Name]; ok && ColumnType(kind) != column.Type {
					return refuse("The column '%.64s' for '%.100s' is of the type %s, but the table has %s.", column.Name, output, column.Type, ColumnType(kind))
				}
			}
		}
	}
	return nil
}

// ColumnType is the type that a column of a table or of a stream has in a
// query. A GUID is stored as a string, as Azure documents it.
func ColumnType(kind string) kusto.Type {
	typ, _ := kusto.TypeOf(strings.ToLower(kind))
	if typ == kusto.GUID {
		typ = kusto.String
	}
	return typ
}

// Columns are the declared columns of a stream as a query sees them.
func Columns(declared []any) []kusto.Column {
	out := []kusto.Column{}
	for _, item := range declared {
		column, _ := item.(map[string]any)
		out = append(out, kusto.Column{Name: text(column, "name"), Type: ColumnType(text(column, "type"))})
	}
	return out
}

// Transformation is the query of a data flow for the declared columns of its
// stream. rows are the records; without them the query is only checked.
func Transformation(declared []any, transform string, rows func(func([]any) error) error, now time.Time, budget *kusto.Budget) (*kusto.Query, error) {
	source := &kusto.Table{Columns: Columns(declared), Rows: rows}
	if strings.TrimSpace(transform) == "" {
		transform = "source"
	}
	return kusto.Compile(transform, kusto.Env{Now: now, Budget: budget, Transform: true, Table: func(name string) (*kusto.Table, error) {
		if name != "source" {
			return nil, nil
		}
		return source, nil
	}})
}
