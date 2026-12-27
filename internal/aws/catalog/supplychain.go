package catalog

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// AWS Supply Chain, whose API Amazon Connect Decisions uses. An instance holds
// namespaces, a namespace datasets and a dataset the records that events, data
// integration flows and bill-of-materials imports wrote. Only the data lake is
// served: no operation of the official API reads a forecast, plan, insight or
// decision, so none is invented.
const (
	scnModel = "supplychain"

	// The service publishes no quotas that could be checked. These are the
	// simulator's own.
	scnMaxInstances  = 5
	scnMaxNamespaces = 20 // beside the two that every instance has
	scnMaxDatasets   = 50
	scnMaxFlows      = 20
	scnMaxEvents     = 1000
	scnMaxJobs       = 100
	scnMaxExecutions = 100

	scnConnection = "connection_id"
	scnProductBOM = "product_bom"
)

// scnPredefined are the namespaces that every instance has. The official list
// leaves them out, and only deleting the instance removes them.
var scnPredefined = []string{"asc", "default"}

// scnReserved are the beginnings that the reference refuses for a namespace.
var scnReserved = []string{"asc", "default", "scn", "aws", "amazon", "amzn"}

// scnEventDatasets are the asc datasets that the typed events fill, as
// SendDataIntegrationEvent documents them.
var scnEventDatasets = map[string]string{
	"scn.data.forecast": "forecast", "scn.data.inventorylevel": "inv_level",
	"scn.data.inboundorder": "inbound_order", "scn.data.inboundorderline": "inbound_order_line", "scn.data.inboundorderlineschedule": "inbound_order_line_schedule",
	"scn.data.outboundorderline": "outbound_order_line", "scn.data.outboundshipment": "outbound_shipment",
	"scn.data.processheader": "process_header", "scn.data.processoperation": "process_operation", "scn.data.processproduct": "process_product",
	"scn.data.reservation": "reservation", "scn.data.shipment": "shipment", "scn.data.shipmentstop": "shipment_stop", "scn.data.shipmentstoporder": "shipment_stop_order",
	"scn.data.supplyplan": "supply_plan",
}

const scnDatasetEvent = "scn.data.dataset"

// Records belong to the row of their dataset, so whatever deletes it deletes
// them. The key holds the partition and primary key of a record. A flow is
// recorded before its row is inserted, hence the deferred reference; source and
// target name what it reads and writes, principal and role its author. position
// is the last object it has seen or, of a flow from a dataset, the last of the
// changes that changed counts.
const scnSchema = `
CREATE TABLE IF NOT EXISTS aws_scn_records(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 dataset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 key TEXT NOT NULL, source TEXT NOT NULL, size INTEGER NOT NULL, record TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_scn_records_key ON aws_scn_records(dataset, key);
CREATE INDEX IF NOT EXISTS aws_scn_records_size ON aws_scn_records(dataset, size);
CREATE TABLE IF NOT EXISTS aws_scn_insights(
 record_seq INTEGER PRIMARY KEY REFERENCES aws_scn_records(seq) ON DELETE CASCADE,
 status TEXT NOT NULL CHECK(status IN ('InProgress','PendingResolution','Completed')));
CREATE TABLE IF NOT EXISTS aws_scn_flows(
 flow TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 region TEXT NOT NULL, principal TEXT NOT NULL, role TEXT NOT NULL, source TEXT NOT NULL, target TEXT NOT NULL,
 position INTEGER NOT NULL, changed INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_scn_flows_source ON aws_scn_flows(source);`

const scnInstanceTemplate = "arn:{partition}:scn:{region}:{account}:instance/"

var supplyChain = &Service{
	Model: scnModel, Title: "AWS Supply Chain", IAMPrefix: "scn", Issues: []int{91}, Preflight: scnPreflight,
	Resources: []*Resource{
		{Kind: "instance", Shape: "Instance", ID: "uuid", Limit: scnMaxInstances, Cascade: true,
			ARN: scnInstanceTemplate + "{id}", IDMember: "instanceId", NameMember: "instanceName", IdentityOnly: true, At: scnReady,
			Generate: map[string]any{"awsAccountId": "$account", "state": "Initializing", "createdTime": "$now", "lastModifiedTime": "$now", "instanceDescription": "", "versionNumber": 2}},
		{Kind: "namespace", Shape: "DataLakeNamespace", Parent: "instance", ID: "uuid", Unique: true, Limit: scnMaxNamespaces + 2, Cascade: true,
			ARN: scnInstanceTemplate + "{parent}/namespaces/{name}", ARNMember: "arn", NameMember: "name",
			Generate: map[string]any{"instanceId": "$parentId", "createdTime": "$now", "lastModifiedTime": "$now"}},
		{Kind: "dataset", Shape: "DataLakeDataset", Parent: "namespace", ID: "name", Unique: true, Limit: scnMaxDatasets,
			ARN: scnInstanceTemplate + "{grandparent}/namespaces/{parentName}/datasets/{name}", ARNMember: "arn", NameMember: "name",
			Generate: map[string]any{"namespace": "$parentName", "createdTime": "$now", "lastModifiedTime": "$now"}, InitDocument: scnPredefinedSchema},
		{Kind: "flow", Shape: "DataIntegrationFlow", Parent: "instance", ID: "uuid", Unique: true, Limit: scnMaxFlows, Cascade: true,
			ARN: scnInstanceTemplate + "{parent}/data-integration-flows/{name}", NameMember: "name",
			Generate: map[string]any{"instanceId": "$parentId", "createdTime": "$now", "lastModifiedTime": "$now"}},
		// The reference gives an execution and an event no ARN; these are internal.
		{Kind: "execution", Shape: "DataIntegrationFlowExecution", Parent: "flow", ID: "uuid", Limit: scnMaxExecutions,
			ARN: scnInstanceTemplate + "{grandparent}/data-integration-flows/{parentName}/executions/{id}", IDMember: "executionId"},
		{Kind: "event", Shape: "DataIntegrationEvent", Parent: "instance", ID: "uuid", Limit: scnMaxEvents,
			ARN: scnInstanceTemplate + "{parent}/data-integration-events/{id}", IDMember: "eventId",
			Generate: map[string]any{"instanceId": "$parentId"}},
		{Kind: "billOfMaterialsImportJob", Shape: "BillOfMaterialsImportJob", Parent: "instance", ID: "uuid", Limit: scnMaxJobs,
			ARN: scnInstanceTemplate + "{parent}/bill-of-materials-import-job/{id}", IDMember: "jobId",
			Generate: map[string]any{"instanceId": "$parentId"}},
	},
	Ops: []Op{
		{Name: "CreateInstance", Kind: Create, Resource: "instance", Record: scnInstanceCreated},
		{Name: "GetInstance", Kind: Read, Resource: "instance", Lookup: "instanceId"},
		{Name: "ListInstances", Kind: List, Resource: "instance", Accept: []string{"instanceNameFilter", "instanceStateFilter"}, Keep: scnInstanceListed},
		{Name: "UpdateInstance", Kind: Update, Resource: "instance", Lookup: "instanceId", Fields: []string{"instanceName", "instanceDescription"}, Touch: []string{"lastModifiedTime"}},
		{Name: "DeleteInstance", Kind: Delete, Resource: "instance", Lookup: "instanceId", Record: scnInstanceDeleted, Set: map[string]any{"state": "Deleting"}},

		{Name: "CreateDataLakeNamespace", Kind: Create, Resource: "namespace", Parent: "instanceId", AuthorizeResource: scnTarget(""), Check: scnCustomNamespace},
		{Name: "GetDataLakeNamespace", Kind: Read, Resource: "namespace", Parent: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/namespaces/", "name")},
		{Name: "ListDataLakeNamespaces", Kind: List, Resource: "namespace", Parent: "instanceId", AuthorizeResource: scnTarget(""), Keep: scnNamespaceListed},
		{Name: "UpdateDataLakeNamespace", Kind: Update, Resource: "namespace", Parent: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/namespaces/", "name"), Check: scnCustomNamespace,
			Fields: []string{"description"}, Touch: []string{"lastModifiedTime"}},
		{Name: "DeleteDataLakeNamespace", Kind: Delete, Resource: "namespace", Parent: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/namespaces/", "name"), Check: scnCustomNamespace},

		{Name: "CreateDataLakeDataset", Kind: Create, Resource: "dataset", Parent: "namespace", Ancestor: "instanceId", AuthorizeResource: scnTarget(""), Check: scnDatasetSchema, Record: scnDatasetCreated},
		{Name: "GetDataLakeDataset", Kind: Read, Resource: "dataset", Parent: "namespace", Ancestor: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/namespaces/", "namespace", "/datasets/", "name")},
		{Name: "ListDataLakeDatasets", Kind: List, Resource: "dataset", Parent: "namespace", Ancestor: "instanceId", AuthorizeResource: scnTarget("")},
		{Name: "UpdateDataLakeDataset", Kind: Update, Resource: "dataset", Parent: "namespace", Ancestor: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/namespaces/", "namespace", "/datasets/", "name"),
			Fields: []string{"description"}, Touch: []string{"lastModifiedTime"}},
		{Name: "DeleteDataLakeDataset", Kind: Delete, Resource: "dataset", Parent: "namespace", Ancestor: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/namespaces/", "namespace", "/datasets/", "name")},

		{Name: "SendDataIntegrationEvent", Kind: Create, Resource: "event", Parent: "instanceId", AuthorizeResource: scnTarget(""), Accept: []string{"data", "datasetTarget"}, Check: scnEventTarget, Record: scnEventReceived},
		{Name: "GetDataIntegrationEvent", Kind: Read, Resource: "event", Parent: "instanceId", Lookup: "eventId", AuthorizeResource: scnTarget("")},
		{Name: "ListDataIntegrationEvents", Kind: List, Resource: "event", Parent: "instanceId", AuthorizeResource: scnTarget(""), Filters: map[string]string{"eventType": "eventType"}},

		{Name: "CreateDataIntegrationFlow", Kind: Create, Resource: "flow", Parent: "instanceId", AuthorizeResource: scnTarget(""), Check: scnFlowShape, Record: scnFlowWritten},
		{Name: "GetDataIntegrationFlow", Kind: Read, Resource: "flow", Parent: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/data-integration-flows/", "name")},
		{Name: "ListDataIntegrationFlows", Kind: List, Resource: "flow", Parent: "instanceId", AuthorizeResource: scnTarget("")},
		{Name: "UpdateDataIntegrationFlow", Kind: Update, Resource: "flow", Parent: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/data-integration-flows/", "name"),
			Fields: []string{"sources", "transformation", "target"}, Touch: []string{"lastModifiedTime"}, Guard: scnFlowGuard, Record: scnFlowWritten},
		{Name: "DeleteDataIntegrationFlow", Kind: Delete, Resource: "flow", Parent: "instanceId", Lookup: "name", AuthorizeResource: scnTarget("/data-integration-flows/", "name")},
		{Name: "GetDataIntegrationFlowExecution", Kind: Read, Resource: "execution", Parent: "flowName", Ancestor: "instanceId", Lookup: "executionId", AuthorizeResource: scnTarget("/data-integration-flows/", "flowName")},
		{Name: "ListDataIntegrationFlowExecutions", Kind: List, Resource: "execution", Parent: "flowName", Ancestor: "instanceId", AuthorizeResource: scnTarget("/data-integration-flows/", "flowName")},

		{Name: "CreateBillOfMaterialsImportJob", Kind: Create, Resource: "billOfMaterialsImportJob", Parent: "instanceId", AuthorizeResource: scnTarget(""), Record: scnImportBOM},
		{Name: "GetBillOfMaterialsImportJob", Kind: Read, Resource: "billOfMaterialsImportJob", Parent: "instanceId", Lookup: "jobId", AuthorizeResource: scnTarget("/bill-of-materials-import-job/", "jobId")},

		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: scnTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: scnTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: scnTaggable},
	},
	Bounds: []string{
		"This is the API of AWS Supply Chain (IAM prefix scn), which the Amazon Connect Decisions documentation names as its own API. It serves the data lake only. Insights, recommendations, plans, forecasts and the state of a decision belong to the web application: the official API has no operation for them, so the simulator has none either.",
		"An instance is a stored record. CreateInstance answers Initializing and every later read Active; CreateFailed, DeleteFailed and Deleted never occur. DeleteInstance answers Deleting and removes the instance with everything in it in the same request, so a later GetInstance answers ResourceNotFoundException. No web application, user or administrator exists: webAppDnsDomain and kmsKeyArn are stored and used for nothing, and nothing is encrypted with the key. Names of instances may repeat.",
		"Every instance has the namespaces asc and default. ListDataLakeNamespaces leaves them out, and they cannot be changed or deleted. Deleting a namespace deletes its datasets and their records.",
		"A dataset of the asc namespace has the name and the fields of one of the 44 data entities in the user guide, and the request cannot give another schema. The simulator adds the field connection_id, which clients may not supply and which always holds simulator. The guide gives no type for inv_policy.min_sl, stored here as DOUBLE, and writes the fields tax 1 to tax 3 of customer_cost with a space, named tax_1 to tax_3 here.",
		"SendDataIntegrationEvent checks the data and stores the records before it answers, and all records of an event are stored or none. The status of a scn.data.dataset event is SUCCEEDED or FAILED with a message that names the record and the field; IN_PROGRESS never occurs. A typed event writes to its asc dataset, which must exist, and replaces records with the same primary key; because the API reports no status for typed events, wrong data is refused with ValidationException and nothing is stored. Data must be a JSON object or a list of objects whose fields are all in the schema. INT is a 32-bit and LONG a 64-bit integer, numbers may be sent as text, and TIMESTAMP is ISO 8601 (UTC without an offset) or epoch milliseconds of 12 or 13 digits; a shorter number, such as 20200710 or a time in seconds, is refused. In asc every primary key field needs a value.",
		"APPEND ignores primary keys. UPSERT and DELETE need a dataset with primary keys and act on the records of the same partition; of equal keys in one event the last record wins, and DELETE reads only the primary key and partition fields. No operation of the official API reads records. A flow from the dataset to Amazon S3 shows them.",
		"A data integration flow has one source, the transformation NONE, and files in CSV (the default) or JSON. SQL is refused because the simulator runs no SparkSQL, and so are PARQUET, several sources, options on a dataset source, a flow from Amazon S3 to Amazon S3 and a flow that would start itself through other flows. CSV needs a header line with field names, and an empty value is no value. JSON is an object, a list of objects or one object per line; the simulator writes one object per line.",
		"A flow from Amazon S3 runs within about one second for each object put under s3://bucket/prefix/ after the flow was created. A flow from a dataset runs within about one second after the dataset changed, once for all changes since its last run and after the flows that write its source. With INCREMENTAL, the default here, the dataset holds the records of all files now under the prefix beside records from elsewhere; with REPLACE only those of the new file. A flow to Amazon S3 rewrites one object, <prefix>/<flow name>.csv or .json, with the whole dataset. A failed run changes nothing and reports FAILED with a message. Without dedupeRecords, equal primary keys fail a run into asc and are stored elsewhere; with it, and no strategy, the last record read is kept. dedupeStrategy without dedupeRecords is stored and has no effect. No diagnostic files are written, so outputMetadata is never reported.",
		"AWS reads and writes Amazon S3 for a flow or an import through a bucket policy, and the simulator has no bucket policies. It uses the IAM policy of the caller instead: s3:ListBucket on the source bucket and s3:PutObject on the target object to create or update a flow, s3:GetObject for a bill-of-materials import. Each run of a flow evaluates the current policy of whoever last wrote the flow, with s3:GetObject on every file, and a flow whose author may no longer list the bucket, or is an IAM role that was deleted or created again, stops until somebody updates it or the right returns. A flow on a bucket that does not exist in the Region is refused with ValidationException.",
		"CreateBillOfMaterialsImportJob reads one CSV file and replaces or adds records of the dataset product_bom in asc before it answers. The job then reads SUCCESS or FAILED with a message; it fails when the dataset has not been created.",
		"Simulator limits, because no published quotas were found: 5 instances per Region; per instance 20 namespaces beside asc and default, 20 flows, 1,000 events and 100 import jobs, of which the oldest make room once their client token is no longer active (8 hours for an event, as documented, and 24 hours for a job), else ServiceQuotaExceededException; 50 datasets per namespace; the last 100 executions per flow, fewer when the catalog of the simulator is full; 10,000 records per dataset; 100,000 records and 64 MiB of records in all; per run or import 1,000 files, 8 MiB read, and 10,000 records and 8 MiB stored. A request is at most 256 KiB, below the documented 1 MiB of data, a description of a dataset at most 64 KiB, and a resource has at most 50 tags.",
	},
}

// scnTarget returns the ARN that the service authorization reference gives an
// operation, made of the request alone, so that a missing resource is refused
// on the same ARN as a stored one. path alternates literals and input members.
func scnTarget(path ...string) func(*request, string) string {
	return func(q *request, _ string) string {
		arn := q.scnInstanceARN()
		for i, part := range path {
			if i%2 == 1 {
				part = dataText(q.input[part])
			}
			arn += part
		}
		return arn
	}
}

func (q *request) scnInstanceARN() string {
	id := dataText(q.input["instanceId"])
	return q.formatARN(q.b.spec.resource("instance"), id, id, nil)
}

var scnTaggableARN = regexp.MustCompile(`^arn:aws:scn:[a-z0-9-]+:[0-9]{12}:instance/[^/]+(/namespaces/[^/]+(/datasets/[^/]+)?|/data-integration-flows/[^/]+)?$`)

func scnTaggable(input map[string]any) error {
	if !scnTaggableARN.MatchString(dataText(input["resourceArn"])) {
		return invalid("Only the ARN of an instance, a namespace, a dataset or a data integration flow can be tagged.")
	}
	return nil
}

func scnReady(document map[string]any, _ time.Time) {
	if document["state"] == "Initializing" {
		document["state"] = "Active"
	}
}

func scnInstanceListed(input, document map[string]any) bool {
	for filter, member := range map[string]string{"instanceNameFilter": "instanceName", "instanceStateFilter": "state"} {
		if wanted, ok := input[filter].([]any); ok && len(wanted) > 0 && !slices.Contains(wanted, document[member]) {
			return false
		}
	}
	return true
}

func scnNamespaceListed(_, document map[string]any) bool {
	return !slices.Contains(scnPredefined, dataText(document["name"]))
}

func scnCustomNamespace(input map[string]any) error {
	name := dataText(input["name"])
	if slices.ContainsFunc(scnReserved, func(start string) bool { return strings.HasPrefix(name, start) }) {
		return invalid("The name of a custom namespace cannot start with %s.", strings.Join(scnReserved, ", "))
	}
	return nil
}

// scnInstanceCreated gives a new instance its predefined namespaces.
func scnInstanceCreated(q *request, tx *sql.Tx, instance *row) error {
	res := q.b.spec.resource("namespace")
	for _, name := range scnPredefined {
		r := row{Service: scnModel, Region: q.region, Kind: res.Kind, Parent: instance.ID, ID: newID(res.ID, name), Name: name, Tags: map[string]string{}}
		r.ARN = q.formatARN(res, r.ID, name, instance)
		r.Document = map[string]any{"arn": r.ARN, "name": name}
		for member, value := range res.Generate {
			r.Document[member] = q.generated(value, r, instance)
		}
		var err error
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
	}
	return nil
}

// scnInstanceDeleted removes what the engine does not: the children of the
// namespaces and flows it has just deleted with the instance.
func scnInstanceDeleted(q *request, tx *sql.Tx, instance *row) error {
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind IN ('dataset','execution') AND substr(arn,1,length(?))=?",
		scnModel, q.region, instance.ARN+"/", instance.ARN+"/")
	return err
}

func scnDatasetCreated(q *request, _ *sql.Tx, dataset *row) error {
	dataset.Document["instanceId"] = q.input["instanceId"]
	return nil
}

//go:embed supplychain_entities.txt
var scnEntityTable string

// scnEntities are the official schemas of the asc namespace by dataset name.
// An unreadable table stops the program at start-up.
var scnEntities = func() map[string]map[string]any {
	types := map[string]string{"s": "STRING", "i": "INT", "d": "DOUBLE", "t": "TIMESTAMP"}
	entities := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(scnEntityTable), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "|")
		title := ""
		for _, word := range strings.Split(parts[0], "_") {
			title += strings.ToUpper(word[:1]) + word[1:]
		}
		field := func(name, kind string, required bool) any {
			return map[string]any{"name": name, "type": kind, "isRequired": required}
		}
		fields, keys := []any{}, []any{}
		for _, text := range strings.Fields(parts[2]) {
			text, required := strings.CutSuffix(text, "!")
			name, code, _ := strings.Cut(text, ":")
			if types[code] == "" {
				panic("supplychain_entities.txt: " + parts[0] + "." + text)
			}
			fields = append(fields, field(name, types[code], required))
		}
		for _, name := range strings.Split(parts[1], ",") {
			keys = append(keys, map[string]any{"name": name})
		}
		schema := map[string]any{"name": title, "fields": append(fields, field(scnConnection, "STRING", true)), "primaryKeys": keys}
		if err := scnSchemaProblem(schema, nil); err != nil {
			panic("supplychain_entities.txt: " + parts[0] + ": " + err.Error())
		}
		entities[parts[0]] = schema
	}
	return entities
}()

// scnPredefinedSchema gives a dataset of the asc namespace its official schema.
func scnPredefinedSchema(document map[string]any) {
	if document["namespace"] == "asc" {
		document["schema"] = maps.Clone(scnEntities[dataText(document["name"])])
	}
}

func scnDatasetSchema(input map[string]any) error {
	name := dataText(input["name"])
	schema, supplied := input["schema"].(map[string]any)
	if input["namespace"] == "asc" {
		if supplied {
			return invalid("A dataset of the asc namespace has a predefined schema.")
		}
		if schema = scnEntities[name]; schema == nil {
			return invalid("%s is not a data entity of the asc namespace.", name)
		}
	} else if !supplied {
		return invalid("A dataset outside the asc namespace needs a schema.")
	}
	partition, _ := input["partitionSpec"].(map[string]any)
	return scnSchemaProblem(schema, partition)
}

// scnSchemaProblem checks what the official shapes cannot say: that names are
// used once and that keys and partitions name fields of a fitting type.
func scnSchemaProblem(schema, partition map[string]any) error {
	kinds := map[string]string{}
	for _, item := range scnList(schema["fields"]) {
		name := dataText(item["name"])
		if kinds[name] != "" {
			return invalid("The schema has the field %s twice.", name)
		}
		kinds[name] = dataText(item["type"])
	}
	used := map[string]bool{}
	for _, item := range scnList(schema["primaryKeys"]) {
		name := dataText(item["name"])
		if kinds[name] == "" || used[name] {
			return invalid("The primary key field %s must be a field of the schema, named once.", name)
		}
		used[name] = true
	}
	parts := map[[2]string]bool{}
	for _, item := range scnList(partition["fields"]) {
		name, transform := dataText(item["name"]), dataText(lookupPath(item, "transform.type"))
		if kinds[name] == "" {
			return invalid("The partition field %s is not a field of the schema.", name)
		}
		if transform != "IDENTITY" && kinds[name] != "TIMESTAMP" {
			return invalid("The partition transform %s needs a TIMESTAMP field; %s is %s.", transform, name, kinds[name])
		}
		if parts[[2]string{name, transform}] {
			return invalid("The partition names the field %s twice with the transform %s.", name, transform)
		}
		parts[[2]string{name, transform}] = true
	}
	return nil
}

// scnList returns the structures of a list member.
func scnList(value any) []map[string]any {
	items, _ := value.([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if object, ok := item.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}

func scnEventTarget(input map[string]any) error {
	_, targeted := input["datasetTarget"]
	if typed := input["eventType"] != scnDatasetEvent; typed == targeted {
		return invalid("datasetTarget is required for the event type %s and belongs to no other.", scnDatasetEvent)
	}
	return nil
}

// scnMakeRoom deletes the oldest event or job of an instance that is at its
// limit, but never one whose client token could still be replayed: the engine
// then refuses the new one.
func (q *request) scnMakeRoom(tx *sql.Tx, r row, limit int) error {
	count, err := countKind(tx, r.Service, r.Region, r.Kind, r.Parent)
	if err != nil || count < limit {
		return err
	}
	_, err = tx.ExecContext(q.ctx, `DELETE FROM aws_catalog_resources WHERE arn=(SELECT r.arn FROM aws_catalog_resources r
		WHERE r.service=? AND r.region=? AND r.kind=? AND r.parent=? AND NOT EXISTS(SELECT 1 FROM aws_catalog_idempotency i WHERE i.arn=r.arn AND i.created>?)
		ORDER BY r.seq LIMIT 1)`, r.Service, r.Region, r.Kind, r.Parent, q.now().Unix()-tokenLifetime(r.Service, q.op.Name))
	return err
}

// scnEventReceived stores the records of an event in the transaction that
// stores the event.
func scnEventReceived(q *request, tx *sql.Tx, event *row) error {
	if err := q.scnMakeRoom(tx, *event, scnMaxEvents); err != nil {
		return err
	}
	if event.Document["eventTimestamp"] == nil {
		event.Document["eventTimestamp"] = q.now().Format(time.RFC3339Nano)
	}
	target, operation := q.scnInstanceARN()+"/namespaces/asc/datasets/"+scnEventDatasets[dataText(q.input["eventType"])], "UPSERT"
	typed := q.input["eventType"] != scnDatasetEvent
	if !typed {
		wanted, _ := q.input["datasetTarget"].(map[string]any)
		target, operation = dataText(wanted["datasetIdentifier"]), dataText(wanted["operationType"])
	}
	dataset, err := q.scnDataset(tx, target)
	if err != nil {
		return err
	}
	if operation != "APPEND" && len(dataset.keys) == 0 {
		return invalid("%s needs a dataset with primary keys.", operation)
	}
	// A request holds at most 256 KiB, so its data is read in the transaction.
	execution, batch := map[string]any{"status": "SUCCEEDED"}, scnBatch{dataset: dataset, deleting: operation == "DELETE"}
	err = batch.addJSON([]byte(dataText(q.input["data"])), true)
	switch wrong := scnRefused(err); {
	case wrong != "" && !typed:
		execution = map[string]any{"status": "FAILED", "message": wrong}
	case err != nil:
		return err
	default:
		if err := scnStore(q.ctx, tx, &batch, operation, event.ARN); err != nil {
			return err
		}
		if err := scnDatasetChanged(q.ctx, tx, dataset.arn); err != nil {
			return err
		}
	}
	if !typed {
		event.Document["datasetTargetDetails"] = map[string]any{"datasetIdentifier": target, "operationType": operation, "datasetLoadExecution": execution}
	}
	return nil
}

// scnDataset resolves a dataset that a request names by ARN. It must belong to
// the instance of the request, which is what the caller was authorized on.
func (q *request) scnDataset(tx *sql.Tx, arn string) (scnDataset, error) {
	if !strings.HasPrefix(arn, q.scnInstanceARN()+"/namespaces/") {
		return scnDataset{}, invalid("The dataset must be given as an ARN of this instance.")
	}
	return scnOpenDataset(tx, arn)
}

func scnOpenDataset(tx *sql.Tx, arn string) (scnDataset, error) {
	r, err := findARN(tx, scnModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Kind != "dataset" {
		return scnDataset{}, &fault{kind: "notfound", message: fmt.Sprintf("The dataset %s does not exist.", arn)}
	}
	if err != nil {
		return scnDataset{}, err
	}
	return newSCNDataset(r), nil
}
