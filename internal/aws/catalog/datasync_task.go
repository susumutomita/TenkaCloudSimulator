package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ----- task options and filters -----

// dsOptionDefaults are the defaults the official Options documentation states.
// VerifyMode depends on the task mode; LogLevel and BytesPerSecond document no
// default and are stored only when supplied.
var dsOptionDefaults = map[string]string{
	"OverwriteMode": "ALWAYS", "Atime": "BEST_EFFORT", "Mtime": "PRESERVE", "Uid": "INT_VALUE", "Gid": "INT_VALUE",
	"PreserveDeletedFiles": "PRESERVE", "PreserveDevices": "NONE", "PosixPermissions": "PRESERVE", "TaskQueueing": "ENABLED",
	"TransferMode": "CHANGED", "SecurityDescriptorCopyFlags": "OWNER_DACL", "ObjectTags": "PRESERVE",
}

// dsOptions merges supplied Options over base and validates the result for the
// task mode. Members the simulator would ignore are refused.
func dsOptions(base map[string]any, supplied any, mode string) (map[string]any, error) {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	if m, ok := supplied.(map[string]any); ok {
		for k, v := range m {
			out[k] = v
		}
	}
	for k, v := range dsOptionDefaults {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	if _, ok := out["VerifyMode"]; !ok {
		out["VerifyMode"] = map[string]string{"BASIC": "POINT_IN_TIME_CONSISTENT", "ENHANCED": "ONLY_FILES_TRANSFERRED"}[mode]
	}
	if level, ok := out["LogLevel"]; ok && level != "OFF" {
		return nil, invalid("LogLevel %s needs CloudWatch log delivery, which the simulator does not provide.", level)
	}
	if out["PreserveDeletedFiles"] == "REMOVE" {
		return nil, invalid("PreserveDeletedFiles REMOVE is not supported by the simulator.")
	}
	if rate, ok := out["BytesPerSecond"]; ok && mode == "BASIC" {
		if n, _ := Number(rate); n != -1 {
			return nil, invalid("BytesPerSecond must be -1: the simulator does not throttle bandwidth.")
		}
	}
	if mode == "ENHANCED" {
		if out["VerifyMode"] == "POINT_IN_TIME_CONSISTENT" {
			return nil, invalid("VerifyMode POINT_IN_TIME_CONSISTENT isn't supported with Enhanced mode tasks.")
		}
		if out["Mtime"] == "NONE" {
			return nil, invalid("Enhanced mode tasks don't support Mtime set to NONE.")
		}
	} else if (out["Atime"] == "BEST_EFFORT") != (out["Mtime"] == "PRESERVE") {
		return nil, invalid("If Atime is BEST_EFFORT, Mtime must be PRESERVE; if Atime is NONE, Mtime must be NONE.")
	}
	return out, nil
}

// dsPattern is one parsed SIMPLE_PATTERN: literal segments separated by *.
type dsPattern []string

// dsParseFilters reads a FilterList (at most one rule) into its patterns.
func dsParseFilters(value any, include bool) ([]dsPattern, []any, error) {
	items, _ := value.([]any)
	if len(items) == 0 {
		return nil, []any{}, nil
	}
	rule := items[0].(map[string]any)
	if t, _ := rule["FilterType"].(string); t != "SIMPLE_PATTERN" {
		return nil, nil, invalid("FilterType must be SIMPLE_PATTERN.")
	}
	text, _ := rule["Value"].(string)
	var patterns []dsPattern
	segment, current := &strings.Builder{}, dsPattern{}
	flush := func() error {
		current = append(current, segment.String())
		segment.Reset()
		if include && len(current) > 1 && (len(current) > 2 || current[1] != "") {
			return invalid("Include filters allow * only as the rightmost character of a pattern.")
		}
		if strings.Join(current, "") == "" && len(current) == 1 {
			return invalid("A filter pattern must not be empty.")
		}
		patterns, current = append(patterns, current), dsPattern{}
		return nil
	}
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\' && i+1 < len(text) && strings.ContainsRune(`*|\`, rune(text[i+1])):
			i++
			segment.WriteByte(text[i])
		case c == '\\':
			// A backslash before any other character is ignored.
		case c == '*':
			current = append(current, segment.String())
			segment.Reset()
		case c == '|':
			if err := flush(); err != nil {
				return nil, nil, err
			}
		default:
			segment.WriteByte(c)
		}
	}
	if err := flush(); err != nil {
		return nil, nil, err
	}
	return patterns, []any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": text}}, nil
}

// match reports whether the pattern matches the whole path or a folder that
// contains it ("/dir" matches "/dir/file").
func (p dsPattern) match(path string) bool {
	if dsGlob(p, path) {
		return true
	}
	for i := 1; i < len(path); i++ {
		if path[i] == '/' && (dsGlob(p, path[:i]) || dsGlob(p, path[:i+1])) {
			return true
		}
	}
	return false
}

func dsGlob(p dsPattern, s string) bool {
	if len(p) == 1 {
		return s == p[0]
	}
	if !strings.HasPrefix(s, p[0]) || !strings.HasSuffix(s[len(p[0]):], p[len(p)-1]) {
		return false
	}
	rest := s[len(p[0]) : len(s)-len(p[len(p)-1])]
	for _, middle := range p[1 : len(p)-1] {
		i := strings.Index(rest, middle)
		if i < 0 {
			return false
		}
		rest = rest[i+len(middle):]
	}
	return true
}

// dsBasicKey reports an object key Basic mode tasks can't transfer: the S3
// location guide warns about prefixes that begin with / or include //, /./
// or /../ (Enhanced mode tasks can transfer them).
func dsBasicKey(key string) bool {
	if strings.HasPrefix(key, "/") {
		return true
	}
	for _, bad := range []string{"//", "/./", "/../"} {
		if strings.Contains(key, bad) {
			return true
		}
	}
	return false
}

// dsDefaultExcludes are the paths DataSync excludes by default (filtering
// guide, "Data excluded by default"): any path ending with .snapshot, and the
// /.aws-datasync, /.awssync and /.zfs folders.
var dsDefaultExcludes = func() []dsPattern {
	p, _, err := dsParseFilters([]any{map[string]any{"FilterType": "SIMPLE_PATTERN", "Value": "*.snapshot|/.aws-datasync|/.awssync|/.zfs"}}, false)
	if err != nil {
		panic(err)
	}
	return p
}()

// dsRefuseUnserved refuses task members the simulator would ignore. An empty
// ManifestConfig or TaskReportConfig removes a configuration, which is a no-op.
func dsRefuseUnserved(input map[string]any) error {
	for _, member := range []string{"Schedule", "CloudWatchLogGroupArn"} {
		if _, ok := input[member]; ok {
			return invalid("%s is not supported: the simulator has no task scheduler or CloudWatch Logs delivery.", member)
		}
	}
	for _, member := range []string{"ManifestConfig", "TaskReportConfig"} {
		if m, ok := input[member].(map[string]any); ok && len(m) > 0 {
			return invalid("%s is not supported by the simulator.", member)
		}
	}
	return nil
}

// ----- tasks -----

type dsTask struct {
	seq                                    int64
	arn, region, source, destination, mode string
	name                                   sql.NullString
	options                                map[string]any
	includes, excludes                     []any
	created                                int64
	tags                                   []dsTag
}

const dsTaskColumns = "seq,arn,region,name,source_arn,destination_arn,mode,options,includes,excludes,created_ms,tags"

func (t *dsTask) scan(s scanner) error {
	var options, includes, excludes, tags string
	if err := s.Scan(&t.seq, &t.arn, &t.region, &t.name, &t.source, &t.destination, &t.mode, &options, &includes, &excludes, &t.created, &tags); err != nil {
		return err
	}
	for _, d := range []struct {
		text string
		into any
	}{{options, &t.options}, {includes, &t.includes}, {excludes, &t.excludes}, {tags, &t.tags}} {
		if err := dsDecode(d.text, d.into); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) dsLoadTask(db dsReader, arn string) (dsTask, error) {
	var t dsTask
	err := t.scan(db.QueryRowContext(q.ctx, "SELECT "+dsTaskColumns+" FROM aws_datasync_tasks WHERE arn=? AND region=?", arn, q.region))
	if errors.Is(err, sql.ErrNoRows) {
		return t, dsNotFound("task", arn)
	}
	return t, err
}

// dsCheckTask validates a task's stored form against its two locations.
func (q *request) dsCheckTask(tx *sql.Tx, t dsTask) error {
	for _, arn := range []string{t.source, t.destination} {
		if _, err := q.dsLoadLocation(tx, arn); err != nil {
			return err
		}
	}
	return nil
}

func dsCreateTask(q *request) (map[string]any, error) {
	if err := dsRefuseUnserved(q.input); err != nil {
		return nil, err
	}
	t := dsTask{region: q.region, source: q.input["SourceLocationArn"].(string), destination: q.input["DestinationLocationArn"].(string), mode: "BASIC"}
	if mode, ok := q.input["TaskMode"].(string); ok {
		t.mode = mode
	}
	if name, ok := q.input["Name"].(string); ok {
		t.name = sql.NullString{String: name, Valid: true}
	}
	var err error
	if t.options, err = dsOptions(nil, q.input["Options"], t.mode); err != nil {
		return nil, err
	}
	if _, t.includes, err = dsParseFilters(q.input["Includes"], true); err != nil {
		return nil, err
	}
	if _, t.excludes, err = dsParseFilters(q.input["Excludes"], false); err != nil {
		return nil, err
	}
	t.tags = dsTagList(q.input["Tags"])
	if err := dsDuplicateKeys(t.tags); err != nil {
		return nil, err
	}
	id, err := newID("hex:17:task-", "")
	if err != nil {
		return nil, err
	}
	t.arn = q.dsARN("task/" + id)
	var dependent [][2]string
	if len(t.tags) > 0 {
		dependent = append(dependent, [2]string{"datasync:TagResource", t.arn})
	}
	// The authorization reference lists the agent and location resource
	// types; no agent is served, so the two locations are checked.
	resources := []string{t.source}
	if t.destination != t.source {
		resources = append(resources, t.destination)
	}
	if err := q.dsAuthorize(resources, dependent...); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.dsCheckTask(tx, t); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_datasync_tasks WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= dsTasksPerRegion {
			return &fault{kind: "limit", message: fmt.Sprintf("At most %d tasks exist per Region.", dsTasksPerRegion)}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_datasync_tasks(arn,region,name,source_arn,destination_arn,mode,options,includes,excludes,created_ms,tags) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			t.arn, q.region, t.name, t.source, t.destination, t.mode, dsEncode(t.options), dsEncode(t.includes), dsEncode(t.excludes), q.now().UnixMilli(), dsEncode(t.tags)))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"TaskArn": t.arn}, nil
}

// dsTaskState derives the task status and most recent execution.
func (q *request) dsTaskState(db dsReader, arn string) (string, string, error) {
	var active int
	var current sql.NullString
	err := db.QueryRowContext(q.ctx, `SELECT
 (SELECT count(*) FROM aws_datasync_executions WHERE task_arn=? AND status='LAUNCHING'),
 (SELECT arn FROM aws_datasync_executions WHERE task_arn=? AND (end_ms IS NULL OR end_ms>?) ORDER BY seq DESC LIMIT 1)`, arn, arn, q.dsCutoff()).Scan(&active, &current)
	status := "AVAILABLE"
	if active > 0 {
		status = "RUNNING"
	}
	return status, current.String, err
}

func dsDescribeTask(q *request) (map[string]any, error) {
	arn := q.input["TaskArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var t dsTask
	var status, current string
	err := q.dsView(func(db dsReader) error {
		var err error
		if t, err = q.dsLoadTask(db, arn); err != nil {
			return err
		}
		status, current, err = q.dsTaskState(db, arn)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"TaskArn": t.arn, "Status": status, "SourceLocationArn": t.source, "DestinationLocationArn": t.destination,
		"Options": t.options, "CreationTime": dsTime(t.created), "TaskMode": t.mode,
		"SourceNetworkInterfaceArns": []any{}, "DestinationNetworkInterfaceArns": []any{}}
	if t.name.Valid {
		out["Name"] = t.name.String
	}
	if current != "" {
		out["CurrentTaskExecutionArn"] = current
	}
	if len(t.includes) > 0 {
		out["Includes"] = t.includes
	}
	if len(t.excludes) > 0 {
		out["Excludes"] = t.excludes
	}
	return q.dsOutput(out)
}

func dsListTasks(q *request) (map[string]any, error) {
	filters, err := dsFilters(q.input, map[string][]string{"LocationId": {"Equals", "NotEquals", "In", "Contains", "NotContains", "BeginsWith"}})
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"f": q.input["Filters"]})
	limit, after, err := q.dsPage(scope)
	if err != nil {
		return nil, err
	}
	items := []any{}
	var last int64
	more := false
	err = q.dsView(func(db dsReader) error {
		rows, err := db.QueryContext(q.ctx, `SELECT seq,arn,name,source_arn,destination_arn,mode,
 EXISTS(SELECT 1 FROM aws_datasync_executions e WHERE e.task_arn=t.arn AND e.status='LAUNCHING')
 FROM aws_datasync_tasks t WHERE region=? AND seq>? ORDER BY seq`, q.region, after)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			var arn, source, destination, mode string
			var name sql.NullString
			var running bool
			if err := rows.Scan(&seq, &arn, &name, &source, &destination, &mode, &running); err != nil {
				return err
			}
			keep := true
			for _, f := range filters {
				if f.operator == "NotEquals" || f.operator == "NotContains" {
					keep = keep && f.matches(source) && f.matches(destination)
				} else {
					keep = keep && f.matches(source, destination)
				}
			}
			if !keep {
				continue
			}
			if len(items) == limit {
				more = true
				break
			}
			item := map[string]any{"TaskArn": arn, "Status": "AVAILABLE", "TaskMode": mode}
			if running {
				item["Status"] = "RUNNING"
			}
			if name.Valid {
				item["Name"] = name.String
			}
			items, last = append(items, item), seq
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Tasks": items}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
	return q.dsOutput(out)
}

func dsUpdateTask(q *request) (map[string]any, error) {
	if err := dsRefuseUnserved(q.input); err != nil {
		return nil, err
	}
	arn := q.input["TaskArn"].(string)
	if _, _, err := dsParseFilters(q.input["Includes"], true); err != nil {
		return nil, err
	}
	if _, _, err := dsParseFilters(q.input["Excludes"], false); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		t, err := q.dsLoadTask(tx, arn)
		if err != nil {
			return err
		}
		if t.options, err = dsOptions(t.options, q.input["Options"], t.mode); err != nil {
			return err
		}
		if name, ok := q.input["Name"].(string); ok {
			t.name = sql.NullString{String: name, Valid: true}
		}
		if v, ok := q.input["Includes"]; ok {
			_, t.includes, _ = dsParseFilters(v, true)
		}
		if v, ok := q.input["Excludes"]; ok {
			_, t.excludes, _ = dsParseFilters(v, false)
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_datasync_tasks SET name=?,options=?,includes=?,excludes=? WHERE seq=?",
			t.name, dsEncode(t.options), dsEncode(t.includes), dsEncode(t.excludes), t.seq))
	})
	return map[string]any{}, err
}

func dsDeleteTask(q *request) (map[string]any, error) {
	arn := q.input["TaskArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.dsRun(tx); err != nil {
			return err
		}
		t, err := q.dsLoadTask(tx, arn)
		if err != nil {
			return err
		}
		var active int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_datasync_executions WHERE task_arn=? AND status IN ('QUEUED','LAUNCHING')", arn).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return invalid("The task has a launching or queued execution; cancel it before deleting the task.")
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_datasync_tasks WHERE seq=?", t.seq))
	})
	return map[string]any{}, err
}

// ----- executions -----

type dsExecution struct {
	seq                int64
	arn, task, status  string
	options            map[string]any
	includes, excludes []any
	start              int64
	launch, end        sql.NullInt64
	result             map[string]any
	tags               []dsTag
}

const dsExecutionColumns = "seq,arn,task_arn,status,options,includes,excludes,start_ms,launch_ms,end_ms,result,tags"

func (x *dsExecution) scan(s scanner) error {
	var options, includes, excludes, result, tags string
	if err := s.Scan(&x.seq, &x.arn, &x.task, &x.status, &options, &includes, &excludes, &x.start, &x.launch, &x.end, &result, &tags); err != nil {
		return err
	}
	for _, d := range []struct {
		text string
		into any
	}{{options, &x.options}, {includes, &x.includes}, {excludes, &x.excludes}, {result, &x.result}, {tags, &x.tags}} {
		if err := dsDecode(d.text, d.into); err != nil {
			return err
		}
	}
	return nil
}

// dsCutoff is the end time before which finished executions are gone.
func (q *request) dsCutoff() int64 { return q.now().Add(-dsExecutionRetention).UnixMilli() }

func (q *request) dsLoadExecution(db dsReader, arn string) (dsExecution, error) {
	var x dsExecution
	err := x.scan(db.QueryRowContext(q.ctx, "SELECT "+dsExecutionColumns+" FROM aws_datasync_executions WHERE arn=? AND region=? AND (end_ms IS NULL OR end_ms>?)", arn, q.region, q.dsCutoff()))
	if errors.Is(err, sql.ErrNoRows) {
		return x, dsNotFound("task execution", arn)
	}
	return x, err
}

func dsStartExecution(q *request) (map[string]any, error) {
	if err := dsRefuseUnserved(q.input); err != nil {
		return nil, err
	}
	taskARN := q.input["TaskArn"].(string)
	if _, _, err := dsParseFilters(q.input["Includes"], true); err != nil {
		return nil, err
	}
	if _, _, err := dsParseFilters(q.input["Excludes"], false); err != nil {
		return nil, err
	}
	tags := dsTagList(q.input["Tags"])
	if err := dsDuplicateKeys(tags); err != nil {
		return nil, err
	}
	id, err := newID("hex:17:exec-", "")
	if err != nil {
		return nil, err
	}
	arn := taskARN + "/execution/" + id
	var dependent [][2]string
	if len(tags) > 0 {
		dependent = append(dependent, [2]string{"datasync:TagResource", arn})
	}
	if err := q.dsAuthorize([]string{taskARN}, dependent...); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.dsRun(tx); err != nil {
			return err
		}
		t, err := q.dsLoadTask(tx, taskARN)
		if err != nil {
			return err
		}
		if err := q.dsCheckTask(tx, t); err != nil {
			return err
		}
		x := dsExecution{arn: arn, task: taskARN, status: "LAUNCHING", includes: t.includes, excludes: t.excludes, tags: tags, result: map[string]any{}}
		if x.options, err = dsOptions(t.options, q.input["OverrideOptions"], t.mode); err != nil {
			return err
		}
		if v, ok := q.input["Includes"]; ok {
			_, x.includes, _ = dsParseFilters(v, true)
		}
		if v, ok := q.input["Excludes"]; ok {
			_, x.excludes, _ = dsParseFilters(v, false)
		}
		var launching, queued int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FILTER (WHERE status='LAUNCHING'), count(*) FILTER (WHERE status='QUEUED') FROM aws_datasync_executions WHERE task_arn=?", taskARN).Scan(&launching, &queued); err != nil {
			return err
		}
		launch := sql.NullInt64{Int64: q.now().UnixMilli(), Valid: true}
		if launching+queued > 0 {
			if x.options["TaskQueueing"] == "DISABLED" {
				return invalid("The task already has an active execution and TaskQueueing is DISABLED.")
			}
			if queued >= dsQueuedPerTask {
				return &fault{kind: "limit", message: fmt.Sprintf("At most %d executions can be queued per task.", dsQueuedPerTask)}
			}
			x.status, launch = "QUEUED", sql.NullInt64{}
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_datasync_executions WHERE region=? AND end_ms<=?", q.region, q.dsCutoff()); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_datasync_executions(arn,region,task_arn,status,options,includes,excludes,start_ms,launch_ms,result,tags) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			arn, q.region, taskARN, x.status, dsEncode(x.options), dsEncode(x.includes), dsEncode(x.excludes), q.now().UnixMilli(), launch, dsEncode(x.result), dsEncode(tags)))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"TaskExecutionArn": arn}, nil
}

func (q *request) dsExecutionOutput(x dsExecution, mode string) (map[string]any, error) {
	status := x.status
	out := map[string]any{"TaskExecutionArn": x.arn, "Status": status, "Options": x.options, "StartTime": dsTime(x.start), "TaskMode": mode}
	if len(x.includes) > 0 {
		out["Includes"] = x.includes
	}
	if len(x.excludes) > 0 {
		out["Excludes"] = x.excludes
	}
	if x.launch.Valid {
		out["LaunchTime"] = dsTime(x.launch.Int64)
	}
	if x.end.Valid {
		out["EndTime"] = dsTime(x.end.Int64)
	}
	for k, v := range x.result {
		if mode == "BASIC" && (k == "FilesPrepared" || k == "FilesListed" || k == "FilesFailed") {
			continue
		}
		out[k] = v
	}
	return q.dsOutput(out)
}

func dsDescribeExecution(q *request) (map[string]any, error) {
	arn := q.input["TaskExecutionArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var x dsExecution
	var mode string
	err := q.dsView(func(db dsReader) error {
		var err error
		if x, err = q.dsLoadExecution(db, arn); err != nil {
			return err
		}
		return db.QueryRowContext(q.ctx, "SELECT mode FROM aws_datasync_tasks WHERE arn=?", x.task).Scan(&mode)
	})
	if err != nil {
		return nil, err
	}
	return q.dsExecutionOutput(x, mode)
}

func dsListExecutions(q *request) (map[string]any, error) {
	taskARN, filtered := q.input["TaskArn"].(string)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, err := q.dsPage(taskARN)
	if err != nil {
		return nil, err
	}
	items := []any{}
	var last int64
	more := false
	err = q.dsView(func(db dsReader) error {
		if filtered {
			if _, err := q.dsLoadTask(db, taskARN); err != nil {
				return err
			}
		}
		rows, err := db.QueryContext(q.ctx, `SELECT e.seq,e.arn,e.status,t.mode FROM aws_datasync_executions e JOIN aws_datasync_tasks t ON t.arn=e.task_arn
 WHERE e.region=? AND e.seq>? AND (?='' OR e.task_arn=?) AND (e.end_ms IS NULL OR e.end_ms>?) ORDER BY e.seq LIMIT ?`, q.region, after, taskARN, taskARN, q.dsCutoff(), limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			var arn, status, mode string
			if err := rows.Scan(&seq, &arn, &status, &mode); err != nil {
				return err
			}
			if len(items) == limit {
				more = true
				break
			}
			items, last = append(items, map[string]any{"TaskExecutionArn": arn, "Status": status, "TaskMode": mode}), seq
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"TaskExecutions": items}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, taskARN, last)
	}
	return q.dsOutput(out)
}

func dsCancelExecution(q *request) (map[string]any, error) {
	arn := q.input["TaskExecutionArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.dsRun(tx); err != nil {
			return err
		}
		x, err := q.dsLoadExecution(tx, arn)
		if err != nil {
			return err
		}
		if x.status != "LAUNCHING" && x.status != "QUEUED" {
			return invalid("The task execution has already ended with status %s.", x.status)
		}
		now := q.now().UnixMilli()
		result := dsZeroCounters()
		result["Result"] = map[string]any{"PrepareStatus": "PENDING", "TransferStatus": "PENDING", "VerifyStatus": "PENDING",
			"ErrorCode": "SimulatorCancelled", "ErrorDetail": "The execution was cancelled before it ran; nothing was transferred."}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_datasync_executions SET status='ERROR',end_ms=?,result=? WHERE seq=? AND status=?",
			now, dsEncode(result), x.seq, x.status)); err != nil {
			return err
		}
		if x.status == "LAUNCHING" {
			return q.dsPromote(tx, x.task, now)
		}
		return nil
	})
	return map[string]any{}, err
}

// dsPromote launches the oldest queued execution of a task at the given time.
func (q *request) dsPromote(tx *sql.Tx, task string, at int64) error {
	_, err := tx.ExecContext(q.ctx, `UPDATE aws_datasync_executions SET status='LAUNCHING',launch_ms=? WHERE seq=
 (SELECT seq FROM aws_datasync_executions WHERE task_arn=? AND status='QUEUED' ORDER BY seq LIMIT 1)`, at, task)
	return err
}

// ----- running executions -----

// dsReader is the read side shared by the store and a transaction.
type dsReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// dsView runs every execution of the Region whose launch delay has passed on
// the engine clock, then reads, in one transaction: a fault anywhere leaves
// both the run and the read undone.
func (q *request) dsView(read func(db dsReader) error) error {
	return q.commit(func(tx *sql.Tx) error {
		if err := q.dsRun(tx); err != nil {
			return err
		}
		return read(tx)
	})
}

// dsRun runs due executions in launch order. A finished execution launches
// the next queued one of its task at its end time, which may be due as well.
func (q *request) dsRun(tx *sql.Tx) error {
	for {
		var x dsExecution
		err := x.scan(tx.QueryRowContext(q.ctx, "SELECT "+dsExecutionColumns+" FROM aws_datasync_executions WHERE region=? AND status='LAUNCHING' AND launch_ms<=? ORDER BY launch_ms,seq LIMIT 1",
			q.region, q.now().Add(-dsLaunchDelay).UnixMilli()))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		end := x.launch.Int64 + dsLaunchDelay.Milliseconds()
		status, result, err := q.dsTransfer(tx, x)
		if err != nil {
			return err
		}
		result["Result"].(map[string]any)["TotalDuration"] = end - x.launch.Int64
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_datasync_executions SET status=?,end_ms=?,result=? WHERE seq=? AND status='LAUNCHING'", status, end, dsEncode(result), x.seq)); err != nil {
			return err
		}
		if err := q.dsPromote(tx, x.task, end); err != nil {
			return err
		}
	}
}

type dsFailure struct{ phase, code, detail string }

// dsTransfer copies the execution's objects under a savepoint. A failure
// rolls the savepoint back, so an ERROR execution leaves the destination as it
// was; only infrastructure errors abort the transaction.
func (q *request) dsTransfer(tx *sql.Tx, x dsExecution) (string, map[string]any, error) {
	if q.e.cfg.DataSyncS3 == nil {
		return "", nil, errors.New("DataSync local S3 transfer is not configured")
	}
	if _, err := tx.ExecContext(q.ctx, "SAVEPOINT ds_transfer"); err != nil {
		return "", nil, err
	}
	counters, failure, err := q.dsCopy(tx, x)
	if err != nil {
		return "", nil, err
	}
	phases := map[string]any{"PrepareStatus": "SUCCESS", "TransferStatus": "SUCCESS", "VerifyStatus": "SUCCESS",
		"PrepareDuration": 0, "TransferDuration": 0, "VerifyDuration": 0}
	status := "SUCCESS"
	if x.options["VerifyMode"] == "NONE" {
		phases["VerifyStatus"] = "PENDING"
	}
	if failure != nil {
		status = "ERROR"
		if _, err := tx.ExecContext(q.ctx, "ROLLBACK TO ds_transfer"); err != nil {
			return "", nil, err
		}
		phases["ErrorCode"], phases["ErrorDetail"] = failure.code, failure.detail
		later := false
		for _, phase := range []string{"Prepare", "Transfer", "Verify"} {
			switch {
			case later:
				phases[phase+"Status"] = "PENDING"
			case phase == failure.phase:
				phases[phase+"Status"], later = "ERROR", true
			}
		}
		// Nothing written survives the rollback.
		for _, k := range []string{"FilesTransferred", "BytesWritten", "BytesTransferred", "BytesCompressed", "FilesVerified"} {
			counters[k] = 0
		}
	}
	if _, err := tx.ExecContext(q.ctx, "RELEASE ds_transfer"); err != nil {
		return "", nil, err
	}
	counters["Result"] = phases
	return status, counters, nil
}

// dsZeroCounters are the counters of an execution that has transferred nothing.
func dsZeroCounters() map[string]any {
	return map[string]any{"EstimatedFilesToTransfer": 0, "EstimatedBytesToTransfer": 0, "FilesTransferred": 0, "BytesWritten": 0,
		"BytesTransferred": 0, "BytesCompressed": 0, "FilesDeleted": 0, "FilesSkipped": 0, "FilesVerified": 0, "EstimatedFilesToDelete": 0,
		"FilesPrepared": 0, "FilesListed": map[string]any{"AtSource": 0, "AtDestinationForDelete": 0},
		"FilesFailed": map[string]any{"Prepare": 0, "Transfer": 0, "Verify": 0, "Delete": 0}}
}

// dsCopy lists, filters, writes and verifies. It returns the counters and a
// failure that ends the execution in ERROR.
func (q *request) dsCopy(tx *sql.Tx, x dsExecution) (map[string]any, *dsFailure, error) {
	bridge := q.e.cfg.DataSyncS3
	counters := dsZeroCounters()
	var task dsTask
	if err := task.scan(tx.QueryRowContext(q.ctx, "SELECT "+dsTaskColumns+" FROM aws_datasync_tasks WHERE arn=?", x.task)); err != nil {
		return nil, nil, err
	}
	src, err := q.dsLoadLocation(tx, task.source)
	if err != nil {
		return nil, nil, err
	}
	dst, err := q.dsLoadLocation(tx, task.destination)
	if err != nil {
		return nil, nil, err
	}
	fail := func(phase, code, format string, args ...any) (map[string]any, *dsFailure, error) {
		return counters, &dsFailure{phase, code, fmt.Sprintf(format, args...)}, nil
	}
	srcRole, err := bridge.Role(q.ctx, tx, src.role)
	if errors.Is(err, ErrDataSyncRoleUnusable) {
		return fail("Prepare", "SrcLocHitAccess", "DataSync can't access your source location: role %s does not exist or does not trust datasync.amazonaws.com.", src.role)
	}
	if err != nil {
		return nil, nil, err
	}
	dstRole, err := bridge.Role(q.ctx, tx, dst.role)
	if errors.Is(err, ErrDataSyncRoleUnusable) {
		return fail("Prepare", "SimulatorRoleUnusable", "Role %s of the destination location does not exist or does not trust datasync.amazonaws.com.", dst.role)
	}
	if err != nil {
		return nil, nil, err
	}
	for _, check := range []struct {
		allow  func(string, string) bool
		bucket string
	}{{srcRole, src.bucket}, {dstRole, dst.bucket}} {
		if !check.allow("s3:ListBucket", "arn:aws:s3:::"+check.bucket) {
			return fail("Prepare", "FsS3HeadBucketFailed", "DataSync can't access the S3 bucket %s: the bucket access role is not allowed s3:ListBucket.", check.bucket)
		}
	}
	srcPrefix, dstPrefix := dsPrefix(src.subdirectory), dsPrefix(dst.subdirectory)
	objects, err := bridge.List(q.ctx, tx, src.bucket, srcPrefix, dsMaxExecutionObjects)
	if errors.Is(err, ErrDataSyncBucketMissing) {
		return fail("Prepare", "FsS3HeadBucketFailed", "DataSync can't access the S3 bucket %s: it does not exist.", src.bucket)
	}
	if err != nil {
		return nil, nil, err
	}
	if err := bridge.Bucket(q.ctx, tx, dst.bucket); errors.Is(err, ErrDataSyncBucketMissing) {
		return fail("Prepare", "FsS3HeadBucketFailed", "DataSync can't access the S3 bucket %s: it does not exist.", dst.bucket)
	} else if err != nil {
		return nil, nil, err
	}
	if len(objects) > dsMaxExecutionObjects {
		return fail("Prepare", "SimulatorLimitExceeded", "The source holds more than %d objects; the simulator lists at most %d per execution.", dsMaxExecutionObjects, dsMaxExecutionObjects)
	}
	counters["FilesListed"].(map[string]any)["AtSource"] = len(objects)
	includes, _, _ := dsParseFilters(x.includes, true)
	excludes, _, _ := dsParseFilters(x.excludes, false)
	type plan struct {
		object DataSyncObject
		key    string
	}
	var writes, eligible []plan
	total := 0
	for _, o := range objects {
		path := "/" + strings.TrimPrefix(o.Key, srcPrefix)
		if !dsSelected(path, includes, excludes) {
			continue
		}
		key := dstPrefix + path[1:]
		if task.mode == "BASIC" && (dsBasicKey(o.Key) || dsBasicKey(key)) {
			// The guide says Basic tasks can't transfer such objects; the
			// simulator skips them (it does not say how AWS reports them).
			counters["FilesSkipped"] = counters["FilesSkipped"].(int) + 1
			continue
		}
		if !srcRole("s3:GetObject", "arn:aws:s3:::"+src.bucket+"/"+o.Key) {
			return fail("Prepare", "SrcLocHitAccess", "DataSync can't access your source location: the role is not allowed s3:GetObject on %s/%s.", src.bucket, o.Key)
		}
		eligible = append(eligible, plan{o, key})
		existing, found, err := bridge.Read(q.ctx, tx, dst.bucket, key)
		if err != nil {
			return nil, nil, err
		}
		same := found && bytes.Equal(existing.Data, o.Data) && existing.ContentType == o.ContentType
		switch {
		case same && x.options["TransferMode"] == "CHANGED":
			continue
		case found && !same && x.options["OverwriteMode"] == "NEVER":
			counters["FilesSkipped"] = counters["FilesSkipped"].(int) + 1
			continue
		}
		total += len(o.Data)
		if total > dsMaxExecutionBytes {
			return fail("Prepare", "SimulatorLimitExceeded", "The execution would write more than %d MiB; the simulator's per-execution limit.", dsMaxExecutionBytes>>20)
		}
		writes = append(writes, plan{o, key})
	}
	counters["EstimatedFilesToTransfer"], counters["EstimatedBytesToTransfer"], counters["FilesPrepared"] = len(writes), total, len(writes)
	for _, w := range writes {
		if !dstRole("s3:PutObject", "arn:aws:s3:::"+dst.bucket+"/"+w.key) {
			return fail("Transfer", "SimulatorAccessDenied", "The destination role is not allowed s3:PutObject on %s/%s.", dst.bucket, w.key)
		}
		// Both buckets were found in this transaction before the transfer, so a
		// missing bucket here is not a run failure but a fault.
		err := bridge.Write(q.ctx, tx, dst.bucket, w.key, w.object.ContentType, dst.class, w.object.Data)
		switch {
		case errors.Is(err, ErrDataSyncStorageFull):
			return fail("Transfer", "SimulatorStorageFull", "The local S3 store refused %s/%s.", dst.bucket, w.key)
		case errors.Is(err, ErrDataSyncKeyInvalid):
			return fail("Transfer", "SimulatorInvalidKey", "A destination key of %d bytes in bucket %s cannot be written: an S3 object key is printable UTF-8 of at most 1024 bytes.", len(w.key), dst.bucket)
		case err != nil:
			return nil, nil, err
		}
		counters["FilesTransferred"] = counters["FilesTransferred"].(int) + 1
		for _, k := range []string{"BytesWritten", "BytesTransferred", "BytesCompressed"} {
			counters[k] = counters[k].(int) + len(w.object.Data)
		}
	}
	verified := 0
	switch x.options["VerifyMode"] {
	case "ONLY_FILES_TRANSFERRED":
		for _, w := range writes {
			if failure, err := q.dsVerify(tx, dst.bucket, w.key, w.object); failure != nil || err != nil {
				return counters, failure, err
			}
			verified++
		}
	case "POINT_IN_TIME_CONSISTENT":
		for _, e := range eligible {
			if failure, err := q.dsVerify(tx, dst.bucket, e.key, e.object); failure != nil || err != nil {
				return counters, failure, err
			}
			verified++
		}
	}
	counters["FilesVerified"] = verified
	return counters, nil, nil
}

// dsVerify compares a destination object's bytes and Content-Type with the source.
func (q *request) dsVerify(tx *sql.Tx, bucket, key string, source DataSyncObject) (*dsFailure, error) {
	got, found, err := q.e.cfg.DataSyncS3.Read(q.ctx, tx, bucket, key)
	if err != nil && !errors.Is(err, ErrDataSyncBucketMissing) {
		return nil, err
	}
	if !found || !bytes.Equal(got.Data, source.Data) || got.ContentType != source.ContentType {
		return &dsFailure{"Verify", "SimulatorVerificationFailed", fmt.Sprintf("Destination %s/%s does not match the source.", bucket, key)}, nil
	}
	return nil, nil
}

// dsSelected applies the default exclusions, include filters (when any) and
// then exclude filters.
func dsSelected(path string, includes, excludes []dsPattern) bool {
	for _, p := range dsDefaultExcludes {
		if p.match(path) {
			return false
		}
	}
	if len(includes) > 0 {
		hit := false
		for _, p := range includes {
			hit = hit || p.match(path)
		}
		if !hit {
			return false
		}
	}
	for _, p := range excludes {
		if p.match(path) {
			return false
		}
	}
	return true
}
