package aws

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// Functions log without a request of the team. These bounds leave most of the
// 100 groups, 1,000 streams, 100,000 events and 64 MiB of the store to it.
const (
	functionLogGroups  = 50 // of the store, up to which a function creates its own
	functionLogStreams = 200
	functionLogEvents  = 20000
	functionLogBytes   = 16 << 20
	functionLogLines   = 1000 // of one run
)

// functionProcess tells the runs of this process from those before a restart.
var functionProcess = rand.Text()

// LocalFunctionLog keeps the output of Lambda functions in the native CloudWatch
// Logs store. It is nil when CloudWatch Logs is delegated to another backend,
// because the log groups are not here then.
func LocalFunctionLog(routes *ServiceRoutes, logs *CloudWatchLogsStore) *CloudWatchLogsStore {
	if routes != nil && routes.external["logs"] {
		return nil
	}
	return logs
}

func functionLogGroup(f LambdaFunction) string {
	if f.LogGroup != "" {
		return f.LogGroup
	}
	return "/aws/lambda/" + f.Name
}

// functionLogStream is one stream for each function revision, day and process.
// A group that the function chose can be shared, so the stream names it there.
func functionLogStream(f LambdaFunction, now time.Time) string {
	sum := sha256.Sum256([]byte(functionProcess + "\x00" + f.Region + "\x00" + f.Name + "\x00" + f.Revision))
	environment, day := hex.EncodeToString(sum[:16]), now.UTC().Format("2006/01/02/")
	if functionLogGroup(f) == "/aws/lambda/"+f.Name {
		return day + "[$LATEST]" + environment
	}
	return day + f.Name + "[$LATEST][" + environment + "]"
}

func functionRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// runFunction runs a function and then writes its log. The log never changes
// the answer, and a run that no sandbox started has none.
func (g *Gateway) runFunction(ctx context.Context, runner *pythonruntime.Runtime, f LambdaFunction, run pythonruntime.Invocation) (pythonruntime.Result, error) {
	var started time.Time
	begin := run.Begin
	run.Begin = func() error {
		if begin != nil {
			if err := begin(); err != nil {
				return err
			}
		}
		started = time.Now()
		return nil
	}
	result, err := runner.Run(ctx, run)
	if g.FunctionLogs == nil || g.Identities == nil || started.IsZero() {
		return result, err
	}
	events := functionLogLinesOf(run, result, err, ctx.Err() != nil, started, time.Now())
	// The caller may be gone, and its identity must not stand in for the role.
	own, cancel := context.WithTimeout(executionRoleContext{context.WithoutCancel(ctx)}, 5*time.Second)
	defer cancel()
	role, local := strings.CutPrefix(f.Role, "arn:aws:iam::000000000000:role/")
	if !local || role == core.Administrator {
		return result, err
	}
	decide, failed := g.Identities.DecisionSnapshot(own, role)
	if failed == nil {
		allowed := func(action, resource string) bool { return decide(action, resource) == "allowed" }
		failed = g.FunctionLogs.putFunctionLog(own, f.Region, functionLogGroup(f), run.Context["log_stream_name"], events, allowed)
	}
	if failed != nil {
		slog.Warn("The log of a Lambda function was not stored", "function", f.Name, "error", failed)
	}
	return result, err
}

// functionLogLinesOf returns the log of one run in Lambda's text format. The
// report leaves out the memory that the function used, which is not measured.
func functionLogLinesOf(run pythonruntime.Invocation, result pythonruntime.Result, failed error, left bool, started, ended time.Time) []LogsInputEvent {
	id := run.Context["aws_request_id"]
	events := []LogsInputEvent{{Timestamp: started.UnixMilli(), Message: "START RequestId: " + id + " Version: $LATEST"}}
	add := func(message string) {
		events = append(events, LogsInputEvent{Timestamp: max(ended.UnixMilli(), started.UnixMilli()), Message: message})
	}
	output := result.Logs
	if output == "" {
		output = string(result.LogTail)
	}
	cut := len(output) >= pythonruntime.MaxLogBytes
	for line := range strings.SplitSeq(strings.ToValidUTF8(output, "\uFFFD"), "\n") {
		// A frame between the guest and the simulator is not output.
		if line, _, _ = strings.Cut(line, "\x1eTCSIM_"); line == "" {
			continue
		}
		if cut = cut || len(events) > functionLogLines; len(events) > functionLogLines {
			break
		}
		add(line)
	}
	if cut {
		add(fmt.Sprintf("Simulator: the log has at most the first %d lines and %d bytes of one run.", functionLogLines, pythonruntime.MaxLogBytes))
	}
	switch {
	case failed != nil && left:
		// AWS lets the function go on. Its own time limit is not what ended it.
		add(fmt.Sprintf("Simulator: the caller stopped waiting after %.2f seconds, which stopped the function.", ended.Sub(started).Seconds()))
	case errors.Is(failed, context.DeadlineExceeded):
		add(fmt.Sprintf("%s %s Task timed out after %.2f seconds", ended.UTC().Format("2006-01-02T15:04:05.000Z"), id, ended.Sub(started).Seconds()))
	case failed != nil:
		add("RequestId: " + id + " Error: The simulator stopped the function: memory, output, cancellation or sandbox limit.")
	case result.FunctionError:
		var raised struct{ ErrorType, ErrorMessage string }
		_ = json.Unmarshal(result.Payload, &raised)
		add("[ERROR] " + raised.ErrorType + ": " + raised.ErrorMessage)
	}
	duration := float64(ended.Sub(started).Microseconds()) / 1000
	add("END RequestId: " + id)
	add(fmt.Sprintf("REPORT RequestId: %s\tDuration: %.2f ms\tBilled Duration: %.0f ms\tMemory Size: 128 MB\t", id, duration, math.Ceil(duration)))
	return events
}

// putFunctionLog writes the log of one run with what the execution role allows.
// Without the permission, or without a group that it may create, there is no log.
// What is newest takes the place of the oldest output of functions.
func (s *CloudWatchLogsStore) putFunctionLog(ctx context.Context, region, group, stream string, events []LogsInputEvent, allowed func(action, resource string) bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var groups int
	var hasGroup, hasStream bool
	if err = tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM aws_logs_groups),EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=? AND name=?),
 EXISTS(SELECT 1 FROM aws_logs_streams WHERE region=? AND group_name=? AND name=?)`, region, group, region, group, stream).Scan(&groups, &hasGroup, &hasStream); err != nil {
		return err
	}
	target := logsStreamARN(region, group, stream)
	if !hasGroup {
		if !allowed("logs:CreateLogGroup", logsGroupARN(region, group)) {
			return nil
		}
		if groups >= functionLogGroups {
			return fmt.Errorf("functions create log groups only below %d in the simulator", functionLogGroups)
		}
		if err = s.createCatalogEntry(ctx, tx, region, group, nil); err != nil {
			return err
		}
	}
	if !hasStream && allowed("logs:CreateLogStream", target) {
		if _, err = tx.ExecContext(ctx, `DELETE FROM aws_logs_streams WHERE (region,group_name,name) IN (SELECT region,group_name,name
 FROM aws_logs_function_streams ORDER BY id DESC LIMIT -1 OFFSET ?)`, functionLogStreams-1); err != nil {
			return err
		}
		if err = s.createCatalogEntry(ctx, tx, region, group, &stream); err != nil {
			return err
		}
		if err = logsExactlyOne(tx.ExecContext(ctx, "INSERT INTO aws_logs_function_streams(region,group_name,name) VALUES(?,?,?)", region, group, stream)); err != nil {
			return err
		}
		hasStream = true
	}
	if hasStream && allowed("logs:PutLogEvents", target) {
		if err = s.ingestFunctionLog(ctx, tx, region, group, stream, events); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *CloudWatchLogsStore) ingestFunctionLog(ctx context.Context, tx *sql.Tx, region, group, stream string, events []LogsInputEvent) error {
	now := s.now().UnixMilli()
	plan, err := planLogsIngest(events, now, 0)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM aws_logs_events WHERE id IN (SELECT id FROM (SELECT id,
 row_number() OVER newest AS events, sum(length(CAST(message AS BLOB))) OVER newest AS bytes
 FROM aws_logs_function_events JOIN aws_logs_events USING(id) WINDOW newest AS (ORDER BY id DESC)) WHERE events>? OR bytes>?)`,
		functionLogEvents-len(events), functionLogBytes-plan.bytes); err != nil {
		return err
	}
	if err = s.ingestTx(ctx, tx, region, group, stream, plan, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO aws_logs_function_events(id) SELECT id FROM aws_logs_events ORDER BY id DESC LIMIT ?", len(plan.accepted))
	return err
}

// lambdaLoggingConfig reads a LoggingConfig. Only the text format is supported.
func lambdaLoggingConfig(config map[string]any) (string, error) {
	group := ""
	for key, raw := range config {
		value, text := raw.(string)
		switch {
		case key == "LogFormat" && value == "Text":
		case key == "LogGroup" && text && logsGroupName.MatchString(value) && !strings.HasPrefix(value, "aws/"):
			group = value
		default:
			return "", errors.New("LoggingConfig requires a valid LogGroup, and the LogFormat Text")
		}
	}
	return group, nil
}
