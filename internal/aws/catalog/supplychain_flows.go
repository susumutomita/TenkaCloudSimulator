package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	scnRunFiles = 1000
	// scnRunsPerTurn keeps one flow with many new files from holding up others.
	scnRunsPerTurn = 20
)

// SupplyChainAuthor is whoever last wrote a flow. Role is the ID of an IAM role
// and empty for another principal: a role that was created again under the same
// name is somebody else.
type SupplyChainAuthor struct{ Principal, Role string }

// SupplyChainFile is one object that a run reads.
type SupplyChainFile struct {
	Key  string
	Data []byte
}

// SupplyChainObjects is the Amazon S3 access of data integration flows and
// imports, supplied by the AWS provider. Every function runs in the caller's
// transaction. The ones that take an author evaluate the IAM policy that the
// author has now, because the simulator has no bucket policy that could admit
// the service. A refusal is an *ObjectRefusal.
type SupplyChainObjects struct {
	// Author identifies the principal of a request.
	Author func(ctx context.Context, tx *sql.Tx, principal string) (SupplyChainAuthor, error)
	// Bucket refuses a bucket that does not exist in the Region.
	Bucket func(ctx context.Context, tx *sql.Tx, region, bucket string) error
	// Latest is the position of the object stored last.
	Latest func(ctx context.Context, tx *sql.Tx) (int64, error)
	// Next returns the first object under a prefix stored after a position. An
	// empty key means that there is none up to the position it returns.
	Next func(ctx context.Context, tx *sql.Tx, author SupplyChainAuthor, region, bucket, prefix string, after int64) (key string, position int64, err error)
	// Keys lists at most max current objects under a prefix.
	Keys func(ctx context.Context, tx *sql.Tx, author SupplyChainAuthor, region, bucket, prefix string, max int) ([]string, error)
	// Read returns complete objects of at most max bytes together.
	Read func(ctx context.Context, tx *sql.Tx, author SupplyChainAuthor, region, bucket string, keys []string, max int) ([]SupplyChainFile, error)
	// Write replaces an object.
	Write func(ctx context.Context, tx *sql.Tx, author SupplyChainAuthor, region, bucket, key, contentType string, data []byte) error
}

var errSCNNoObjects = &ObjectRefusal{Message: "This simulator has no local Amazon S3 store."}

// scnEnd is the source or the target of a flow.
type scnEnd struct {
	dataset         string
	bucket, path    string // the prefix of a source with its slash, the key of a target
	fileType        string
	replace, dedupe bool
	strategy        []map[string]any
}

// name identifies the end among all flows. What a target writes reaches a
// source when the names say so (scnFeeds).
func (e scnEnd) name() string {
	if e.bucket != "" {
		return "s3://" + e.bucket + "/" + e.path
	}
	return e.dataset
}

func scnFeeds(target, source string) bool {
	return target == source || strings.HasPrefix(source, "s3://") && strings.HasPrefix(target, source)
}

func scnEndOf(described map[string]any, role, flow string) (scnEnd, error) {
	s3, hasS3 := described["s3"+role].(map[string]any)
	dataset, hasDataset := described["dataset"+role].(map[string]any)
	kind := dataText(described[strings.ToLower(role)+"Type"])
	if hasS3 != (kind == "S3") || hasDataset != (kind == "DATASET") {
		return scnEnd{}, invalid("A %s of the type %s needs its own configuration and no other.", strings.ToLower(role), kind)
	}
	if hasDataset {
		options, given := dataset["options"].(map[string]any)
		strategy := scnList(lookupPath(options, "dedupeStrategy.fieldPriority.fields"))
		e := scnEnd{dataset: dataText(dataset["datasetIdentifier"]), replace: options["loadType"] == "REPLACE", dedupe: options["dedupeRecords"] == true, strategy: strategy}
		if role == "Source" && given {
			return e, invalid("The simulator does not support options on a dataset source.")
		}
		// Without dedupeRecords a strategy is stored and has no effect, as documented.
		if e.dedupe && options["dedupeStrategy"] != nil && len(strategy) == 0 {
			return e, invalid("dedupeStrategy needs the fields of its fieldPriority.")
		}
		return e, nil
	}
	e := scnEnd{bucket: dataText(s3["bucketName"]), path: strings.TrimRight(dataText(s3["prefix"]), "/"), fileType: "CSV"}
	if e.path != "" {
		e.path += "/"
	}
	if fileType := dataText(lookupPath(s3, "options.fileType")); fileType != "" {
		e.fileType = fileType
	}
	if e.fileType == "PARQUET" {
		return e, invalid("The simulator reads and writes CSV and JSON files, not PARQUET.")
	}
	if role == "Target" {
		e.path += flow + "." + strings.ToLower(e.fileType)
	}
	return e, nil
}

// scnEnds reads the source and target of a flow, or says what the simulator
// cannot run.
func scnEnds(flow map[string]any) (source, target scnEnd, err error) {
	name := dataText(flow["name"])
	transformation, _ := flow["transformation"].(map[string]any)
	if transformation["transformationType"] != "NONE" {
		return source, target, invalid("The simulator does not run SparkSQL. Use the transformationType NONE.")
	}
	if transformation["sqlTransformation"] != nil {
		return source, target, invalid("sqlTransformation belongs to the transformationType SQL.")
	}
	sources := scnList(flow["sources"])
	if len(sources) != 1 {
		return source, target, invalid("Without SQL nothing combines sources, so the simulator runs flows with exactly one.")
	}
	if source, err = scnEndOf(sources[0], "Source", name); err != nil {
		return source, target, err
	}
	described, _ := flow["target"].(map[string]any)
	if target, err = scnEndOf(described, "Target", name); err != nil {
		return source, target, err
	}
	if source.bucket != "" && target.bucket != "" {
		return source, target, invalid("The simulator does not run a flow from Amazon S3 to Amazon S3.")
	}
	return source, target, nil
}

func scnFlowShape(input map[string]any) error {
	_, _, err := scnEnds(input)
	return err
}

// scnFlowRights asks for the Amazon S3 permissions of whoever writes a flow.
// Without s3:ListBucket the executions would name objects that the caller may
// not see.
func (q *request) scnFlowRights(flow map[string]any) error {
	source, target, err := scnEnds(flow)
	if err != nil {
		return err
	}
	if source.bucket != "" {
		return q.authorizeAction("s3:ListBucket", "arn:aws:s3:::"+source.bucket)
	}
	if target.bucket != "" {
		return q.authorizeAction("s3:PutObject", "arn:aws:s3:::"+target.bucket+"/"+target.path)
	}
	return nil
}

// scnPreflight asks for the Amazon S3 permissions before a transaction starts,
// after the operation itself was allowed.
func scnPreflight(q *request) error {
	switch q.op.Name {
	case "CreateDataIntegrationFlow":
		if err := q.authorize(""); err != nil {
			return err
		}
		return q.scnFlowRights(q.input)
	case "CreateBillOfMaterialsImportJob":
		if err := q.authorize(""); err != nil {
			return err
		}
		bucket, key := scnObject(q.input["s3uri"])
		if err := q.authorizeAction("s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key); err != nil {
			return err
		}
		return q.scnReadBOM(bucket, key)
	}
	return nil
}

// scnObject splits a URI whose form the official pattern has checked.
func scnObject(uri any) (bucket, key string) {
	text := dataText(uri)
	bucket, key, _ = strings.Cut(text[len("s3://"):], "/")
	return bucket, key
}

// scnFlowGuard checks an update against the flow as it would be stored: its
// new author also answers for the parts that the request leaves alone.
func scnFlowGuard(q *request, flow row, _ *row) error {
	merged := maps.Clone(flow.Document)
	for _, member := range q.op.Fields {
		if value, ok := q.input[member]; ok {
			merged[member] = value
		}
	}
	return q.scnFlowRights(merged)
}

// scnFlowWritten checks a created or updated flow against the datasets and the
// other flows, and records what starts it.
func scnFlowWritten(q *request, tx *sql.Tx, flow *row) error {
	source, target, err := scnEnds(flow.Document)
	if err != nil {
		return err
	}
	if source.dataset != "" {
		if _, err := q.scnDataset(tx, source.dataset); err != nil {
			return err
		}
	}
	if target.dataset != "" {
		dataset, err := q.scnDataset(tx, target.dataset)
		if err != nil {
			return err
		}
		if target.dedupe {
			if len(dataset.keys) == 0 {
				return invalid("dedupeRecords needs a target dataset with primary keys.")
			}
			for _, item := range target.strategy {
				name := dataText(item["name"])
				if _, known := dataset.fields[name]; !known || slices.Contains(dataset.keys, name) {
					return invalid("The deduplication field %s must be a field of the target dataset and no primary key.", name)
				}
			}
		}
	}
	if err := q.scnFlowEnds(tx, flow.ARN, source.name(), target.name()); err != nil {
		return err
	}
	author, position := SupplyChainAuthor{Principal: q.principal}, int64(0)
	if bucket := source.bucket + target.bucket; bucket != "" { // at most one is set
		objects := q.e.cfg.SupplyChainS3
		if objects == nil {
			return invalid("%s", errSCNNoObjects.Message)
		}
		// A flow on a bucket that is not there would look successful and never run.
		if err := objects.Bucket(q.ctx, tx, q.region, bucket); scnRefused(err) != "" {
			return invalid("%s", scnRefused(err))
		} else if err != nil {
			return err
		}
		if author, err = objects.Author(q.ctx, tx, q.principal); err != nil {
			return err
		}
		if source.bucket != "" {
			if position, err = objects.Latest(q.ctx, tx); err != nil {
				return err
			}
		}
	}
	// What was stored before the flow, or before it read this source, starts nothing.
	_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_scn_flows(flow,region,principal,role,source,target,position,changed) VALUES(?,?,?,?,?,?,?,0)
		ON CONFLICT(flow) DO UPDATE SET principal=excluded.principal, role=excluded.role, target=excluded.target,
		position=CASE WHEN source=excluded.source THEN position ELSE excluded.position END,
		changed=CASE WHEN source=excluded.source THEN changed ELSE 0 END, source=excluded.source`,
		flow.ARN, q.region, author.Principal, author.Role, source.name(), target.name(), position)
	return err
}

// scnFlowEnds refuses a flow whose result would start it again through any
// flows of the Region: such a circle would run for ever.
func (q *request) scnFlowEnds(tx *sql.Tx, flow, source, target string) error {
	rows, err := tx.QueryContext(q.ctx, "SELECT source, target FROM aws_scn_flows WHERE region=? AND flow<>?", q.region, flow)
	if err != nil {
		return err
	}
	defer rows.Close()
	var others [][2]string
	for rows.Next() {
		var other [2]string
		if err := rows.Scan(&other[0], &other[1]); err != nil {
			return err
		}
		others = append(others, other)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for reached := []string{target}; len(reached) > 0; reached = reached[1:] {
		if scnFeeds(reached[0], source) {
			return invalid("The target of this flow leads back to its source, so it would run without end.")
		}
		others = slices.DeleteFunc(others, func(other [2]string) bool {
			started := scnFeeds(reached[0], other[0])
			if started {
				reached = append(reached, other[1])
			}
			return started
		})
	}
	return nil
}

// RunSupplyChain runs flows until the simulator stops.
func (e *Engine) RunSupplyChain(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.LoadSupplyChain(ctx)
		}
	}
}

// LoadSupplyChain runs every flow from Amazon S3 once for each object stored
// under its prefix since its last run, and every flow from a dataset once when
// the dataset changed. What cannot be stored now is still new at the next turn.
func (e *Engine) LoadSupplyChain(ctx context.Context) {
	if !slices.ContainsFunc(e.bindings, func(b *binding) bool { return b.spec.Model == scnModel }) {
		return
	}
	flows, err := e.scnDue(ctx)
	if err != nil {
		return
	}
	for _, flow := range flows {
		for range scnRunsPerTurn {
			if ran, err := e.scnRunNext(ctx, flow); err != nil || !ran {
				break
			}
		}
	}
}

// scnDue lists the flows when any of them has work, each behind the flows that
// write what it reads. One change therefore runs a flow once, however many ways
// lead to it. scnFlowEnds has refused every circle.
func (e *Engine) scnDue(ctx context.Context) ([]string, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var latest int64
	if objects := e.cfg.SupplyChainS3; objects != nil {
		if latest, err = objects.Latest(ctx, tx); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT flow, source, target, position<CASE WHEN source LIKE 's3://%' THEN ? ELSE changed END FROM aws_scn_flows ORDER BY flow", latest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type edge struct{ arn, source, target string }
	var flows []edge
	work := false
	for rows.Next() {
		var flow edge
		var due bool
		if err := rows.Scan(&flow.arn, &flow.source, &flow.target, &due); err != nil {
			return nil, err
		}
		flows, work = append(flows, flow), work || due
	}
	if err := rows.Err(); err != nil || !work {
		return nil, err
	}
	var ordered []string
	listed := make([]bool, len(flows))
	var visit func(int)
	visit = func(i int) {
		if listed[i] {
			return
		}
		listed[i] = true
		for j, other := range flows {
			if scnFeeds(other.target, flows[i].source) {
				visit(j)
			}
		}
		ordered = append(ordered, flows[i].arn)
	}
	for i := range flows {
		visit(i)
	}
	return ordered, nil
}

// scnDatasetChanged makes the flows that read a dataset due.
func scnDatasetChanged(ctx context.Context, tx *sql.Tx, dataset string) error {
	_, err := tx.ExecContext(ctx, "UPDATE aws_scn_flows SET changed=changed+1 WHERE source=?", dataset)
	return err
}

// scnRefused is the message of an error that the service would report as the
// failure of a run. Other errors are faults of the store. It may quote a field
// or key from a file, so it is cut to a length that every record of a run holds.
func scnRefused(err error) string {
	var wrong *fault
	var refused *ObjectRefusal
	message := ""
	switch {
	case errors.As(err, &wrong):
		message = wrong.message
	case errors.As(err, &refused):
		message = refused.Message
	}
	if runes := []rune(message); len(runes) > 1000 {
		message = string(runes[:1000]) + "…"
	}
	return message
}

// scnAttempt runs change so that a refusal leaves nothing of it behind and is
// returned as a message for the record of the run.
func scnAttempt(ctx context.Context, tx *sql.Tx, change func() error) (string, error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT scn_run"); err != nil {
		return "", err
	}
	err := change()
	message := scnRefused(err)
	if err != nil && message == "" {
		return "", err
	}
	if err != nil {
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO scn_run"); err != nil {
			return "", err
		}
	}
	_, err = tx.ExecContext(ctx, "RELEASE scn_run")
	return message, err
}

// scnRun is one run of a flow. A short transaction reads what it needs (read),
// the slow work happens while other requests use the database (convert), and a
// second transaction stores the result with the position reached (finish).
type scnRun struct {
	flow           row
	author         SupplyChainAuthor
	source, target scnEnd
	key            string // the new object of a flow from Amazon S3
	reached        int64

	files  []SupplyChainFile
	stored []string // the records of a source dataset
	from   scnDataset

	batch       scnBatch
	output      []byte
	contentType string
	problem     string // why the run fails
}

// scnRunNext runs one flow if it has work. The run and the position it has
// reached are one transaction, so a restart neither skips nor repeats one.
func (e *Engine) scnRunNext(ctx context.Context, arn string) (bool, error) {
	run, err := e.scnRead(ctx, arn)
	if err != nil || run == nil {
		return false, err
	}
	if run.problem == "" {
		err := run.convert()
		if run.problem = scnRefused(err); err != nil && run.problem == "" {
			return false, err
		}
	}
	return true, e.scnFinish(ctx, run)
}

// scnRead returns the next run of a flow, or nil when it has no work.
func (e *Engine) scnRead(ctx context.Context, arn string) (*scnRun, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	run := &scnRun{}
	if run.flow, err = findARN(tx, scnModel, arn); err != nil {
		return nil, err
	}
	if run.source, run.target, err = scnEnds(run.flow.Document); err != nil {
		return nil, err
	}
	var position int64
	if err := tx.QueryRowContext(ctx, "SELECT principal, role, position, changed FROM aws_scn_flows WHERE flow=?", arn).Scan(&run.author.Principal, &run.author.Role, &position, &run.reached); err != nil {
		return nil, err
	}
	if run.source.bucket != "" {
		if e.cfg.SupplyChainS3 == nil {
			return nil, nil
		}
		run.key, run.reached, err = e.cfg.SupplyChainS3.Next(ctx, tx, run.author, run.flow.Region, run.source.bucket, run.source.path, position)
		if err != nil {
			return nil, err
		}
		if run.key == "" && run.reached > position {
			// Objects that are none of this flow's business are looked at once.
			if _, err := tx.ExecContext(ctx, "UPDATE aws_scn_flows SET position=? WHERE flow=?", run.reached, arn); err != nil {
				return nil, err
			}
			return nil, tx.Commit()
		}
	}
	if run.reached <= position {
		return nil, nil
	}
	err = run.load(ctx, tx, e.cfg.SupplyChainS3)
	if run.problem = scnRefused(err); err != nil && run.problem == "" {
		return nil, err
	}
	return run, nil
}

// load reads the source of a run as it is stored.
func (run *scnRun) load(ctx context.Context, tx *sql.Tx, objects *SupplyChainObjects) (err error) {
	if run.target.dataset != "" {
		if run.batch.dataset, err = scnOpenDataset(tx, run.target.dataset); err != nil {
			return err
		}
	}
	if run.source.dataset != "" {
		if run.from, err = scnOpenDataset(tx, run.source.dataset); err != nil {
			return err
		}
		run.stored, err = scnContents(ctx, tx, run.source.dataset)
		return err
	}
	// INCREMENTAL makes the dataset follow the files under the prefix, including
	// files that are gone. REPLACE reads the new file alone.
	keys := []string{run.key}
	if !run.target.replace {
		if keys, err = objects.Keys(ctx, tx, run.author, run.flow.Region, run.source.bucket, run.source.path, scnRunFiles+1); err != nil {
			return err
		}
		if len(keys) > scnRunFiles {
			return invalid("The simulator reads at most %d files in a run.", scnRunFiles)
		}
	}
	run.files, err = objects.Read(ctx, tx, run.author, run.flow.Region, run.source.bucket, keys, scnRunBytes)
	return err
}

// convert turns what load read into what finish stores.
func (run *scnRun) convert() error {
	for _, file := range run.files {
		if err := run.batch.addFile(run.source.fileType, file.Data); err != nil {
			return invalid("%s: %s", file.Key, scnRefused(err))
		}
	}
	run.files = nil // an import gives its place to the next one after this
	records, err := scnSupplied(run.stored, run.from.asc)
	if err != nil {
		return err
	}
	if run.target.bucket != "" {
		run.output, run.contentType, err = scnEncode(run.target.fileType, run.from.order, records)
		return err
	}
	for _, record := range records {
		if err := run.batch.add(record); err != nil {
			return err
		}
	}
	return run.batch.deduplicate(run.target)
}

// errSCNOutdated drops a run whose flow or target dataset changed while it was
// converted. Its position stays, so the next turn starts it over.
var errSCNOutdated = errors.New("the flow or its dataset changed during the run")

// scnFinish stores the result of a run, its execution and its position.
func (e *Engine) scnFinish(ctx context.Context, run *scnRun) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	flow, err := findARN(tx, scnModel, run.flow.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (flow.Seq != run.flow.Seq || flow.Generation != run.flow.Generation) {
		return errSCNOutdated
	}
	if err != nil {
		return err
	}
	if run.problem != "" && run.batch.dataset.arn != "" {
		// A dataset that was created again may take what the one before it refused.
		if err := scnSameDataset(tx, run.batch.dataset); errors.Is(err, errSCNOutdated) {
			return err
		}
	}
	if run.problem == "" {
		if run.problem, err = scnAttempt(ctx, tx, func() error { return run.store(ctx, tx, e.cfg.SupplyChainS3) }); err != nil {
			return err
		}
	}
	if run.problem == "" && run.target.dataset != "" {
		if err := scnDatasetChanged(ctx, tx, run.target.dataset); err != nil {
			return err
		}
	}
	if err := exactlyOne(tx.ExecContext(ctx, "UPDATE aws_scn_flows SET position=? WHERE flow=?", run.reached, flow.ARN)); err != nil {
		return err
	}
	if err := run.record(ctx, tx, e.cfg.Now().UTC().Truncate(time.Millisecond)); err != nil {
		return err
	}
	return tx.Commit()
}

func (run *scnRun) store(ctx context.Context, tx *sql.Tx, objects *SupplyChainObjects) error {
	if run.target.bucket != "" {
		if objects == nil {
			return errSCNNoObjects
		}
		return objects.Write(ctx, tx, run.author, run.flow.Region, run.target.bucket, run.target.path, run.contentType, run.output)
	}
	if err := scnSameDataset(tx, run.batch.dataset); err != nil {
		return err
	}
	// The rows this flow loaded before are replaced as a whole, with REPLACE all.
	if _, err := tx.ExecContext(ctx, "DELETE FROM aws_scn_records WHERE dataset=? AND (source=? OR ?)", run.batch.dataset.arn, run.flow.ARN, run.target.replace && run.source.bucket != ""); err != nil {
		return err
	}
	operation := "APPEND"
	if run.batch.dataset.asc || run.target.dedupe {
		operation = "UPSERT"
	}
	return scnStore(ctx, tx, &run.batch, operation, run.flow.ARN)
}

// scnSameDataset refuses a batch for a dataset that is gone and drops one for a
// dataset that was created again, whose schema may be another.
func scnSameDataset(tx *sql.Tx, read scnDataset) error {
	stored, err := scnOpenDataset(tx, read.arn)
	if err == nil && stored.seq != read.seq {
		return errSCNOutdated
	}
	return err
}

// record stores the execution of a run, the newest of at most scnMaxExecutions.
func (run *scnRun) record(ctx context.Context, tx *sql.Tx, now time.Time) error {
	flow, id, at := run.flow, newID("uuid", ""), now.Format(time.RFC3339Nano)
	info := map[string]any{"sourceType": "DATASET", "datasetSource": map[string]any{"datasetIdentifier": run.source.dataset}}
	if run.source.bucket != "" {
		info = map[string]any{"sourceType": "S3", "s3Source": map[string]any{"bucketName": run.source.bucket, "key": run.key}}
	}
	execution := row{Service: scnModel, Region: flow.Region, Kind: "execution", Parent: flow.ID, ID: id, Name: id, ARN: flow.ARN + "/executions/" + id, Tags: map[string]string{},
		Document: map[string]any{"instanceId": flow.Parent, "flowName": flow.Name, "executionId": id, "status": "SUCCEEDED", "sourceInfo": info, "startTime": at, "endTime": at}}
	if run.problem != "" {
		execution.Document["status"], execution.Document["message"] = "FAILED", run.problem
	}
	kept, err := countKind(tx, scnModel, flow.Region, "execution", flow.ID)
	if err != nil {
		return err
	}
	if execution.Seq, err = nextSeq(tx); err != nil {
		return err
	}
	if err := insertUnchecked(tx, execution); err != nil {
		return err
	}
	limit := scnMaxExecutions
	if err := withinBudget(tx); scnRefused(err) != "" {
		// In a full catalog the execution takes the place of the flow's oldest.
		// Refusing it would undo the run, and repeat it every second unseen.
		limit = min(limit, max(kept, 1))
	} else if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind='execution' AND parent=? AND seq NOT IN(
		SELECT seq FROM aws_catalog_resources WHERE service=? AND region=? AND kind='execution' AND parent=? ORDER BY seq DESC LIMIT ?)`,
		scnModel, flow.Region, flow.ID, scnModel, flow.Region, flow.ID, limit)
	return err
}

// deduplicate keeps one of the records with the same primary key, in whatever
// partition they are. AWS keeps a random one where no strategy decides; here it
// is the last.
func (b *scnBatch) deduplicate(target scnEnd) error {
	if !target.dedupe && !b.dataset.asc {
		return nil
	}
	kept, out := map[string]int{}, []scnRecord{}
	for _, r := range b.records {
		i, twice := kept[r.primary]
		switch {
		case !twice:
			kept[r.primary] = len(out)
			out = append(out, r)
		case !target.dedupe:
			return invalid("Several records have the primary key %s, and dedupeRecords is not enabled.", r.primary)
		case scnPreferred(r, out[i], target.strategy):
			out[i] = r
		}
	}
	b.records = out
	return nil
}

// scnPreferred compares by the fields of a strategy in turn: DESC keeps the
// larger value and ASC the smaller. A value is preferred to none.
func scnPreferred(r, kept scnRecord, strategy []map[string]any) bool {
	for _, item := range strategy {
		name := dataText(item["name"])
		a, b := r.values[name], kept.values[name]
		if a == nil || b == nil {
			if a == b {
				continue
			}
			return b == nil
		}
		order := 0
		switch a := a.(type) {
		case string:
			order = cmp.Compare(a, b.(string))
		case int64:
			order = cmp.Compare(a, b.(int64))
		case float64:
			order = cmp.Compare(a, b.(float64))
		}
		if order != 0 {
			return order > 0 == (item["sortOrder"] == "DESC")
		}
	}
	return true
}

// scnReadBOM reads the file of an import job before the transaction that
// creates the job. What is wrong with it becomes the message of the job.
func (q *request) scnReadBOM(bucket, key string) error {
	run := &scnRun{source: scnEnd{bucket: bucket, fileType: "CSV"}, target: scnEnd{dataset: q.scnInstanceARN() + "/namespaces/asc/datasets/" + scnProductBOM, replace: true, dedupe: true}, key: key}
	run.flow.Region = q.region
	q.scnImport = run
	select {
	case q.e.scnReading <- struct{}{}:
		defer func() { <-q.e.scnReading }()
	case <-q.ctx.Done():
		return q.ctx.Err()
	}
	err := func() error {
		objects := q.e.cfg.SupplyChainS3
		if objects == nil {
			return errSCNNoObjects
		}
		tx, err := q.e.store.db.BeginTx(q.ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if run.author, err = objects.Author(q.ctx, tx, q.principal); err != nil {
			return err
		}
		return run.load(q.ctx, tx, objects)
	}()
	if err == nil {
		err = run.convert()
	}
	if run.problem = scnRefused(err); run.problem == "" {
		return err
	}
	return nil
}

// scnImportBOM stores the records of an import job with the job.
func scnImportBOM(q *request, tx *sql.Tx, job *row) error {
	if err := q.scnMakeRoom(tx, *job, scnMaxJobs); err != nil {
		return err
	}
	batch, message := &q.scnImport.batch, q.scnImport.problem
	if message == "" {
		var err error
		message, err = scnAttempt(q.ctx, tx, func() error {
			if err := scnSameDataset(tx, batch.dataset); err != nil {
				return err
			}
			return scnStore(q.ctx, tx, batch, "UPSERT", job.ARN)
		})
		if errors.Is(err, errSCNOutdated) {
			return &fault{kind: "conflict", message: "The dataset product_bom was created again during the import. Retry the request."}
		}
		if err != nil {
			return err
		}
	}
	if message != "" {
		job.Document["status"], job.Document["message"] = "FAILED", message
		return nil
	}
	job.Document["status"], job.Document["message"] = "SUCCESS", "Import job completed successfully."
	return scnDatasetChanged(q.ctx, tx, batch.dataset.arn)
}
