package catalog

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Amazon Augmented AI Runtime: human loops started from a SageMaker flow
// definition of a custom task type. A loop stays InProgress until the
// simulator operator completes it with synthetic reviewer answers through
// A2ICompleteHumanLoop (no worker portal exists); the completion writes the
// documented output.json to the flow definition's local S3 output path with
// the flow definition's role, through the trusted A2IOutput bridge.

const a2iModel = "sagemaker-a2i-runtime"

const (
	a2iInFlightPrivate = 5000 // documented quota: in-flight loops per flow definition, private or vendor work team
	a2iInFlightPublic  = 1000 // documented quota: in-flight loops per flow definition, Mechanical Turk work team
	a2iListDefault     = 100  // the simulator's choice: ListHumanLoops page size when MaxResults is omitted
	a2iMaxAnswerBytes  = 1 << 20
)

const a2iSchema = `
CREATE TABLE IF NOT EXISTS aws_a2i_human_loops(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, name TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
	flow_arn TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('InProgress','Completed','Stopped')),
	created_ms INTEGER NOT NULL, input TEXT NOT NULL, attributes TEXT NOT NULL DEFAULT '',
	output_uri TEXT NOT NULL DEFAULT '',
	UNIQUE(region, name));
CREATE INDEX IF NOT EXISTS aws_a2i_human_loops_flow ON aws_a2i_human_loops(region, flow_arn, created_ms, seq);`

// A2IProblem is an expected refusal of the trusted output bridge (a missing
// or untrusted role, a denied permission, a missing bucket).
type A2IProblem struct{ Message string }

func (p *A2IProblem) Error() string { return p.Message }

// A2IOutput is one output.json written with the flow definition's role.
type A2IOutput struct {
	Region, Role, Bucket, Key string
	Data                      []byte
}

// A2IAnswer is one synthetic reviewer answer.
type A2IAnswer struct {
	WorkerID      string          `json:"workerId"`
	AnswerContent json.RawMessage `json:"answerContent"`
}

// A2IControlError is a refusal of the operator completion control; Status is
// the HTTP status the control endpoint answers with.
type A2IControlError struct {
	Status  int
	Message string
}

func (e *A2IControlError) Error() string { return e.Message }

// A2ICompletion reports a completed human loop.
type A2ICompletion struct {
	HumanLoopName   string `json:"HumanLoopName"`
	HumanLoopArn    string `json:"HumanLoopArn"`
	HumanLoopStatus string `json:"HumanLoopStatus"`
	OutputS3Uri     string `json:"OutputS3Uri"`
}

var augmentedAIRuntime = &Service{
	Model: a2iModel, Title: "Amazon Augmented AI Runtime", IAMPrefix: "sagemaker", Issues: []int{161},
	Ops: []Op{
		{Name: "StartHumanLoop", Kind: Native, Handle: a2iStart},
		{Name: "DescribeHumanLoop", Kind: Native, Handle: a2iDescribe},
		{Name: "ListHumanLoops", Kind: Native, Handle: a2iList},
		{Name: "StopHumanLoop", Kind: Native, Handle: a2iStop},
		{Name: "DeleteHumanLoop", Kind: Native, Handle: a2iDelete},
	},
	Bounds: []string{
		"StartHumanLoop starts a human loop from a SageMaker flow definition of this Region that has no HumanLoopRequestSource (a custom task type): a flow definition of a built-in Amazon Textract or Amazon Rekognition task type is refused with ValidationException, because the simulator has no AI service response to evaluate its activation conditions against. The flow definition must exist (otherwise ValidationException, the error StartHumanLoop models), its S3OutputPath must be an s3:// URI and its OutputConfig must have no KmsKeyId, which the simulator cannot apply. HumanLoopInput InputContent must be one complete JSON value of at most 3145728 characters, as the model documents. Repeating a start with the same name, flow definition, input and data attributes while the loop is InProgress returns the same HumanLoopArn and changes nothing; any other reuse of a name that exists in the Region answers ConflictException (HTTP 409). At most 5000 loops of one flow definition are InProgress, or 1000 when its work team is the public Mechanical Turk workforce (the documented quotas); beyond that ServiceQuotaExceededException (HTTP 402).",
		"No worker portal, task or work team exists. A loop stays InProgress until the simulator operator completes it with synthetic reviewer answers through the operator-only control POST /_simulator/v1/a2i/human-loops (one answer object per worker, exactly the flow definition's TaskCount answers); this control is not an AWS API and participants cannot call it. Completion writes the documented output.json (flowDefinitionArn, humanAnswers with answerContent, submissionTime and workerId, humanLoopName and inputContent; no workerMetadata, because there is no identity provider) to <S3OutputPath>/<flow definition name>/<YYYY>/<MM>/<DD>/<hh>/<mm>/<ss>/<human loop name>/output.json, the creation time in UTC, as the output data guide documents, with the permissions of the flow definition's RoleArn: a local IAM role that trusts sagemaker.amazonaws.com and whose identity policy allows s3:PutObject on that key in a bucket of the Region. A refusal leaves the loop InProgress and writes nothing. The loop is then Completed with HumanLoopOutput OutputS3Uri. TaskAvailabilityLifetimeInSeconds and TaskTimeLimitInSeconds are not applied: a loop never expires, so the Failed status and the FailureCode and FailureReason members never occur.",
		"StopHumanLoop moves an InProgress loop to Stopped at once (the Stopping status never occurs, the simulator's choice: no worker holds the task); stopping a Stopped loop succeeds and changes nothing, and stopping a Completed loop is ValidationException (the simulator's choice; the references state no rule). DeleteHumanLoop removes a Completed or Stopped loop, as the guide allows deleting a loop whose status is Failed, Completed or Stopped; an InProgress loop is ValidationException. A deleted loop is ResourceNotFoundException (HTTP 404) everywhere and its name is free again; its output.json stays in S3.",
		"ListHumanLoops lists the loops of the Region that name the given FlowDefinitionArn, whether or not the flow definition still exists, filtered by CreationTimeAfter (inclusive) and CreationTimeBefore (exclusive), in creation order (SortOrder Ascending by default, the simulator's choice; Descending reverses it), MaxResults 1 to 100 with 100 when omitted (the simulator's choice) and an opaque NextToken bound to the Region and the other parameters. Authorization follows the service authorization reference: sagemaker:StartHumanLoop on the flow definition ARN, sagemaker:DescribeHumanLoop, sagemaker:StopHumanLoop and sagemaker:DeleteHumanLoop on arn:aws:sagemaker:<region>:<account>:human-loop/<name>, and sagemaker:ListHumanLoops on *, each before any lookup; a denial is AccessDeniedException with HTTP 403. Loops live in the table aws_a2i_human_loops, survive a restart and are isolated by Region; a FlowDefinitionArn of another Region or account is ValidationException on start and lists nothing.",
	},
}

func (q *request) a2iARN(name string) string {
	return fmt.Sprintf("arn:aws:sagemaker:%s:%s:human-loop/%s", q.region, q.e.cfg.Account, name)
}

func a2iNotFound(name string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("Human loop %s does not exist.", name)}
}

func a2iOutput(q *request, out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, _ := enc.project(q.official.Output, out, 0)
	projected, _ := raw.(map[string]any)
	return projected, nil
}

// a2iFlow is the part of a stored SageMaker flow definition a human loop uses.
type a2iFlow struct {
	ARN, Name, Role, Bucket, Prefix string
	TaskCount                       int64
	InFlight                        int
}

// a2iLoadFlow reads the flow definition named by arn in the request Region.
// usable reports why it cannot serve a human loop.
func (q *request) a2iLoadFlow(db querier, arn string) (a2iFlow, string, error) {
	var f a2iFlow
	r, err := findARN(db, "sagemaker", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "flowDefinition" || r.Region != q.region) {
		return f, fmt.Sprintf("Flow definition %s does not exist in %s.", arn, q.region), nil
	}
	if err != nil {
		return f, "", err
	}
	doc := r.Document
	f.ARN, f.Name = r.ARN, r.Name
	if _, builtIn := doc["HumanLoopRequestSource"]; builtIn {
		return f, "The flow definition has a built-in task type (HumanLoopRequestSource); the simulator starts human loops only for custom task types.", nil
	}
	config, _ := doc["HumanLoopConfig"].(map[string]any)
	output, _ := doc["OutputConfig"].(map[string]any)
	f.Role, _ = doc["RoleArn"].(string)
	if n, ok := config["TaskCount"].(json.Number); ok {
		f.TaskCount, _ = n.Int64()
	}
	if team, _ := config["WorkteamArn"].(string); strings.Contains(team, ":workteam/public-crowd/") {
		f.InFlight = a2iInFlightPublic
	} else {
		f.InFlight = a2iInFlightPrivate
	}
	if key, _ := output["KmsKeyId"].(string); key != "" {
		return f, "The flow definition's OutputConfig has a KmsKeyId, which the simulator cannot apply to the output.", nil
	}
	path, _ := output["S3OutputPath"].(string)
	rest, ok := strings.CutPrefix(path, "s3://")
	bucket, prefix, _ := strings.Cut(rest, "/")
	if !ok || !s3BucketName.MatchString(bucket) {
		return f, "The flow definition's S3OutputPath must be an s3:// URI of a bucket.", nil
	}
	f.Bucket, f.Prefix = bucket, strings.Trim(prefix, "/")
	if f.TaskCount < 1 || f.TaskCount > 3 {
		return f, "", errors.New("stored flow definition has no valid TaskCount")
	}
	return f, "", nil
}

var s3BucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// a2iJSON requires one complete JSON value.
func a2iJSON(text string) bool {
	decoder := json.NewDecoder(strings.NewReader(text))
	var v any
	if err := decoder.Decode(&v); err != nil {
		return false
	}
	_, err := decoder.Token()
	return errors.Is(err, io.EOF)
}

func a2iStart(q *request) (map[string]any, error) {
	name, _ := q.input["HumanLoopName"].(string)
	flowARN, _ := q.input["FlowDefinitionArn"].(string)
	input, _ := q.input["HumanLoopInput"].(map[string]any)
	content, _ := input["InputContent"].(string)
	if !a2iJSON(content) {
		return nil, invalid("HumanLoopInput InputContent must be one JSON value.")
	}
	attributes := ""
	if a, ok := q.input["DataAttributes"]; ok {
		data, _ := json.Marshal(stored(a))
		attributes = string(data)
	}
	if err := q.authorize(flowARN); err != nil {
		return nil, err
	}
	arn := q.a2iARN(name)
	var created string
	err := q.commit(func(tx *sql.Tx) error {
		flow, problem, err := q.a2iLoadFlow(tx, flowARN)
		if err != nil {
			return err
		}
		if problem != "" {
			return invalid("%s", problem)
		}
		var status, storedFlow, storedInput, storedAttributes string
		err = tx.QueryRowContext(q.ctx, "SELECT status,flow_arn,input,attributes FROM aws_a2i_human_loops WHERE region=? AND name=?", q.region, name).
			Scan(&status, &storedFlow, &storedInput, &storedAttributes)
		if err == nil {
			if status == "InProgress" && storedFlow == flowARN && storedInput == content && storedAttributes == attributes {
				created = arn
				return nil
			}
			return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("Human loop %s already exists with a different flow definition, input or status.", name)}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var inFlight int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_a2i_human_loops WHERE region=? AND flow_arn=? AND status='InProgress'", q.region, flowARN).Scan(&inFlight); err != nil {
			return err
		}
		if inFlight >= flow.InFlight {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("At most %d human loops of one flow definition can be in progress.", flow.InFlight)}
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_a2i_human_loops(region,name,arn,flow_arn,status,created_ms,input,attributes) VALUES(?,?,?,?,'InProgress',?,?,?)",
			q.region, name, arn, flowARN, q.now().UnixMilli(), content, attributes)
		created = arn
		return err
	})
	if err != nil {
		return nil, err
	}
	return a2iOutput(q, map[string]any{"HumanLoopArn": created})
}

type a2iLoop struct {
	Seq                                    int64
	Name, ARN, Flow, Status, Input, Output string
	Created                                int64
}

const a2iColumns = "seq,name,arn,flow_arn,status,created_ms,input,output_uri"

func a2iScan(s interface{ Scan(...any) error }) (a2iLoop, error) {
	var l a2iLoop
	err := s.Scan(&l.Seq, &l.Name, &l.ARN, &l.Flow, &l.Status, &l.Created, &l.Input, &l.Output)
	return l, err
}

func (q *request) a2iLoad(db querier, name string) (a2iLoop, error) {
	l, err := a2iScan(db.QueryRow("SELECT "+a2iColumns+" FROM aws_a2i_human_loops WHERE region=? AND name=?", q.region, name))
	if errors.Is(err, sql.ErrNoRows) {
		return l, a2iNotFound(name)
	}
	return l, err
}

func a2iTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func (l a2iLoop) view() map[string]any {
	out := map[string]any{"HumanLoopName": l.Name, "HumanLoopArn": l.ARN, "FlowDefinitionArn": l.Flow, "HumanLoopStatus": l.Status, "CreationTime": a2iTime(l.Created)}
	if l.Output != "" {
		out["HumanLoopOutput"] = map[string]any{"OutputS3Uri": l.Output}
	}
	return out
}

func a2iDescribe(q *request) (map[string]any, error) {
	name, _ := q.input["HumanLoopName"].(string)
	if err := q.authorize(q.a2iARN(name)); err != nil {
		return nil, err
	}
	l, err := q.a2iLoad(q.e.store.db, name)
	if err != nil {
		return nil, err
	}
	return a2iOutput(q, l.view())
}

func a2iStop(q *request) (map[string]any, error) {
	name, _ := q.input["HumanLoopName"].(string)
	if err := q.authorize(q.a2iARN(name)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		l, err := q.a2iLoad(tx, name)
		if err != nil {
			return err
		}
		switch l.Status {
		case "Stopped":
			return nil
		case "Completed":
			return invalid("Human loop %s is Completed and cannot be stopped.", name)
		}
		_, err = tx.ExecContext(q.ctx, "UPDATE aws_a2i_human_loops SET status='Stopped' WHERE seq=?", l.Seq)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a2iOutput(q, map[string]any{})
}

func a2iDelete(q *request) (map[string]any, error) {
	name, _ := q.input["HumanLoopName"].(string)
	if err := q.authorize(q.a2iARN(name)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		l, err := q.a2iLoad(tx, name)
		if err != nil {
			return err
		}
		if l.Status == "InProgress" {
			return invalid("Human loop %s is InProgress; stop it before deleting it.", name)
		}
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_a2i_human_loops WHERE seq=?", l.Seq)
		return err
	})
	if err != nil {
		return nil, err
	}
	return a2iOutput(q, map[string]any{})
}

func a2iList(q *request) (map[string]any, error) {
	flowARN, _ := q.input["FlowDefinitionArn"].(string)
	limit := a2iListDefault
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	descending := q.input["SortOrder"] == "Descending"
	scope := q.region + ":" + fingerprint(q.input, "NextToken", "MaxResults")[:16]
	var cursor int64
	if token, ok := q.input["NextToken"].(string); ok {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		parts := strings.Split(string(raw), "|")
		if err != nil || len(parts) != 3 || parts[0] != "a2i1" || parts[1] != scope {
			return nil, invalid("NextToken is not valid for this request.")
		}
		if cursor, err = strconv.ParseInt(parts[2], 10, 64); err != nil || cursor < 0 {
			return nil, invalid("NextToken is not valid for this request.")
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	query := "SELECT " + a2iColumns + " FROM aws_a2i_human_loops WHERE region=? AND flow_arn=?"
	args := []any{q.region, flowARN}
	if t, ok := q.input["CreationTimeAfter"].(time.Time); ok {
		query += " AND created_ms>=?"
		args = append(args, t.UnixMilli())
	}
	if t, ok := q.input["CreationTimeBefore"].(time.Time); ok {
		query += " AND created_ms<?"
		args = append(args, t.UnixMilli())
	}
	if q.input["NextToken"] != nil {
		if descending {
			query += " AND seq<?"
		} else {
			query += " AND seq>?"
		}
		args = append(args, cursor)
	}
	if descending {
		query += " ORDER BY seq DESC"
	} else {
		query += " ORDER BY seq"
	}
	query += " LIMIT ?"
	args = append(args, limit+1)
	rows, err := q.e.store.db.QueryContext(q.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	var last int64
	more := false
	for rows.Next() {
		l, err := a2iScan(rows)
		if err != nil {
			return nil, err
		}
		if len(items) == limit {
			more = true
			break
		}
		v := l.view()
		delete(v, "HumanLoopArn")
		delete(v, "HumanLoopOutput")
		items = append(items, v)
		last = l.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"HumanLoopSummaries": items}
	if more {
		out["NextToken"] = base64.RawURLEncoding.EncodeToString([]byte("a2i1|" + scope + "|" + strconv.FormatInt(last, 10)))
	}
	return a2iOutput(q, out)
}

// A2ICompleteHumanLoop is the simulator operator's synthetic reviewer: it
// completes an InProgress human loop with exactly TaskCount answers and
// writes output.json with the flow definition's role. It is not an AWS API;
// the server exposes it to the operator only.
func (e *Engine) A2ICompleteHumanLoop(ctx context.Context, region, name string, answers []A2IAnswer) (A2ICompletion, error) {
	var done A2ICompletion
	refuse := func(status int, format string, args ...any) error {
		return &A2IControlError{Status: status, Message: fmt.Sprintf(format, args...)}
	}
	if !slices.Contains(e.cfg.Regions, region) {
		return done, refuse(http.StatusBadRequest, "Region %q is not served.", region)
	}
	if len(name) > 63 || !a2iLoopName.MatchString(name) {
		return done, refuse(http.StatusBadRequest, "humanLoopName must be a human loop name.")
	}
	if e.cfg.A2IOutput == nil {
		return done, refuse(http.StatusServiceUnavailable, "The local S3 output bridge of Augmented AI is not configured.")
	}
	for i, a := range answers {
		if a.WorkerID == "" {
			answers[i].WorkerID = fmt.Sprintf("synthetic-reviewer-%d", i+1)
		} else if len(a.WorkerID) > 256 || strings.IndexFunc(a.WorkerID, unicode.IsControl) >= 0 {
			return done, refuse(http.StatusBadRequest, "workerId must be at most 256 characters without control characters.")
		}
		var object map[string]any
		if len(a.AnswerContent) > a2iMaxAnswerBytes || json.Unmarshal(a.AnswerContent, &object) != nil || object == nil {
			return done, refuse(http.StatusBadRequest, "Each answerContent must be a JSON object of at most 1 MiB.")
		}
	}
	q := &request{e: e, region: region, ctx: ctx}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return done, err
	}
	defer tx.Rollback()
	l, err := q.a2iLoad(tx, name)
	if err != nil {
		var f *fault
		if errors.As(err, &f) {
			return done, refuse(http.StatusNotFound, "%s", f.message)
		}
		return done, err
	}
	if l.Status != "InProgress" {
		return done, refuse(http.StatusConflict, "Human loop %s is %s, not InProgress.", name, l.Status)
	}
	flow, problem, err := q.a2iLoadFlow(tx, l.Flow)
	if err != nil {
		return done, err
	}
	if problem != "" {
		return done, refuse(http.StatusConflict, "%s", problem)
	}
	if int64(len(answers)) != flow.TaskCount {
		return done, refuse(http.StatusBadRequest, "The flow definition's TaskCount is %d; supply exactly that many answers.", flow.TaskCount)
	}
	created := time.UnixMilli(l.Created).UTC()
	key := strings.TrimPrefix(flow.Prefix+"/", "/") + flow.Name + "/" + created.Format("2006/01/02/15/04/05") + "/" + l.Name + "/output.json"
	if len(key) > 1024 {
		return done, refuse(http.StatusConflict, "The output key would exceed 1024 bytes.")
	}
	submitted := e.cfg.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	human := make([]any, 0, len(answers))
	for _, a := range answers {
		human = append(human, map[string]any{"answerContent": a.AnswerContent, "submissionTime": submitted, "workerId": a.WorkerID})
	}
	// Every part is a string or JSON already validated, so encoding cannot fail.
	document, _ := json.Marshal(map[string]any{"flowDefinitionArn": l.Flow, "humanAnswers": human, "humanLoopName": l.Name, "inputContent": json.RawMessage(l.Input)})
	err = e.cfg.A2IOutput(ctx, tx, A2IOutput{Region: region, Role: flow.Role, Bucket: flow.Bucket, Key: key, Data: document})
	var p *A2IProblem
	if errors.As(err, &p) {
		return done, refuse(http.StatusConflict, "%s", p.Message)
	}
	if err != nil {
		return done, err
	}
	uri := "s3://" + flow.Bucket + "/" + key
	if _, err := tx.ExecContext(ctx, "UPDATE aws_a2i_human_loops SET status='Completed', output_uri=? WHERE seq=? AND status='InProgress'", uri, l.Seq); err != nil {
		return done, err
	}
	if err := tx.Commit(); err != nil {
		return done, err
	}
	return A2ICompletion{HumanLoopName: l.Name, HumanLoopArn: l.ARN, HumanLoopStatus: "Completed", OutputS3Uri: uri}, nil
}

var a2iLoopName = regexp.MustCompile(`^[a-z0-9](-*[a-z0-9])*$`)
