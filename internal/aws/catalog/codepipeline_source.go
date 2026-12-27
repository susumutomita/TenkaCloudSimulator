package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The source actions of a pipeline that read a repository through a connection
// of AWS CodeConnections, and the changes there that start the pipeline.

// RepositoryCommit is one commit of a repository.
type RepositoryCommit struct {
	Authored time.Time
	Message  string
	Archive  []byte // a ZIP archive of its files, if one was asked for
}

// RepositoryRefusal says why a repository cannot be read.
type RepositoryRefusal struct{ Message string }

func (r *RepositoryRefusal) Error() string { return r.Message }

// CodeRepositories reads the repositories of the connections whose handshake
// the operator completed. A connection is named by its ConnectionName. An
// answer of a repository that is no success is a *RepositoryRefusal.
type CodeRepositories interface {
	Connected(connection, provider string) bool
	// Refs returns the commits of the branches and tags by their full names.
	Refs(ctx context.Context, connection, repository string) (map[string]string, error)
	Commit(ctx context.Context, connection, repository, commit string, archive bool) (RepositoryCommit, error)
	// Clone returns a full clone at a commit, with paths below its top.
	Clone(ctx context.Context, connection, repository, commit string) ([]BuildFile, error)
}

const (
	cpConnectionSource = "Source/CodeStarSourceConnection"
	cpCloneFormat      = "CODEBUILD_CLONE_REF"
	// cpSourcePeriod is how often the branches and tags are compared. A provider
	// cannot send a webhook to a simulator on a private address.
	cpSourcePeriod = 10 * time.Second
	codeStarPrefix = "codestar-connections"

	cpNoRepositories = "The simulator was started without --code-connection."
)

const cpSourceSchema = `CREATE TABLE IF NOT EXISTS aws_codepipeline_sources(
 pipeline TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 action TEXT NOT NULL, source TEXT NOT NULL, refs TEXT NOT NULL, PRIMARY KEY(pipeline,action))`

// cpMigrate adds what started an execution to a database of an earlier version.
func cpMigrate(db *sql.DB) error {
	for _, column := range []string{"trigger_type TEXT NOT NULL DEFAULT 'StartPipelineExecution'", "sources TEXT NOT NULL DEFAULT '{}'"} {
		name, _, _ := strings.Cut(column, " ")
		var found int
		if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('aws_codepipeline_executions') WHERE name=?", name).Scan(&found); err != nil {
			return err
		}
		if found == 0 {
			if _, err := db.Exec("ALTER TABLE aws_codepipeline_executions ADD COLUMN " + column); err != nil {
				return err
			}
		}
	}
	return nil
}

type pipelineRegionKey struct{}

// PipelineRegion is the Region of the pipeline whose action runs, or "".
func PipelineRegion(ctx context.Context) string {
	region, _ := ctx.Value(pipelineRegionKey{}).(string)
	return region
}

type pipelineARNKey struct{}

// PipelineARN is the ARN of the pipeline that uses its role, or "".
func PipelineARN(ctx context.Context) string {
	arn, _ := ctx.Value(pipelineARNKey{}).(string)
	return arn
}

// cpPattern is a filter pattern of a trigger.
func cpPattern(text string) (*regexp.Regexp, bool) {
	var out strings.Builder
	depth := 0
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case strings.HasPrefix(text[i:], "**"):
			out.WriteString(".*")
			i++
		case c == '*':
			out.WriteString("[^/]*")
		case c == '?':
			out.WriteString("[^/]")
		case c == '{':
			depth++
			out.WriteString("(?:")
		case c == '}' && depth > 0:
			depth--
			out.WriteString(")")
		case c == ',' && depth > 0:
			out.WriteString("|")
		case strings.IndexByte(`[]\}`, c) >= 0:
			return nil, false
		default:
			out.WriteString(regexp.QuoteMeta(text[i : i+1]))
		}
	}
	pattern, err := regexp.Compile("(?s)^(?:" + out.String() + ")$")
	return pattern, err == nil && depth == 0
}

// cpFilter selects the names of branches or tags. Excludes win over includes.
type cpFilter struct{ includes, excludes []*regexp.Regexp }

func (f cpFilter) matches(name string) bool {
	has := func(list []*regexp.Regexp) bool {
		return slices.ContainsFunc(list, func(p *regexp.Regexp) bool { return p.MatchString(name) })
	}
	return !has(f.excludes) && (len(f.includes) == 0 || has(f.includes))
}

// cpWatched says which refs start a pipeline: the branch of the action, or
// those that a filter of a trigger selects.
type cpWatched struct {
	branch         string
	branches, tags []cpFilter
}

func (w *cpWatched) starts(ref string) bool {
	matches := func(filters []cpFilter, name string) bool {
		return slices.ContainsFunc(filters, func(f cpFilter) bool { return f.matches(name) })
	}
	if tag, ok := strings.CutPrefix(ref, "refs/tags/"); ok {
		return matches(w.tags, tag)
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	return ok && (w.branch != "" && branch == w.branch || matches(w.branches, branch))
}

// cpConnectionRefusal names what a connection source declares and no local
// source honours.
func cpConnectionRefusal(a cpAction) string {
	for _, option := range []string{"ConnectionArn", "FullRepositoryId", "BranchName"} {
		if a.config[option] == "" {
			return option + " is required"
		}
	}
	if format := a.config["OutputArtifactFormat"]; format != "" && format != "CODE_ZIP" && format != cpCloneFormat {
		return "OutputArtifactFormat is CODE_ZIP or " + cpCloneFormat
	}
	if detect := a.config["DetectChanges"]; detect != "" && detect != "true" && detect != "false" {
		return "DetectChanges is true or false"
	}
	return ""
}

// cpTriggers reads what starts the pipeline on its own. Git triggers replace
// the change detection of their source action.
func (p *cpPlan) cpTriggers(doc map[string]any) string {
	p.watched, p.sources = map[string]*cpWatched{}, map[string]string{}
	declared := map[string]cpAction{}
	for _, a := range p.stages[0].actions {
		if a.kind() == cpConnectionSource {
			declared[a.name], p.sources[a.name] = a, cpSourceKey(doc, a.name)
			if a.config["DetectChanges"] != "false" {
				p.watched[a.name] = &cpWatched{branch: a.config["BranchName"]}
			}
		}
	}
	triggers := cpList(doc["triggers"])
	if len(triggers) > 0 && doc["pipelineType"] != "V2" {
		return "triggers need the pipeline type V2."
	}
	seen := map[string]bool{}
	for _, item := range triggers {
		trigger := cpObject(item)
		git := cpObject(trigger["gitConfiguration"])
		name := cpText(git["sourceActionName"])
		action, known := declared[name]
		if trigger["providerType"] != "CodeStarSourceConnection" || !known || seen[name] {
			return "each trigger must name another source action with a connection."
		}
		seen[name] = true
		if cpSet(git["pullRequest"]) {
			return "triggers for pull requests are not simulated."
		}
		watched := &cpWatched{}
		if !cpSet(git["push"]) {
			watched.branch = action.config["BranchName"]
		}
		for _, entry := range cpList(git["push"]) {
			push := cpObject(entry)
			if cpSet(push["filePaths"]) {
				return "triggers with filePaths are not simulated."
			}
			if cpSet(push["branches"]) == cpSet(push["tags"]) {
				return "each push filter needs either branches or tags."
			}
			for member, list := range map[string]*[]cpFilter{"branches": &watched.branches, "tags": &watched.tags} {
				if !cpSet(push[member]) {
					continue
				}
				var filter cpFilter
				for key, patterns := range map[string]*[]*regexp.Regexp{"includes": &filter.includes, "excludes": &filter.excludes} {
					for _, text := range cpList(cpObject(push[member])[key]) {
						pattern, ok := cpPattern(cpText(text))
						if !ok {
							return "a trigger has a pattern that is not simulated; use *, **, ? and {a,b}."
						}
						*patterns = append(*patterns, pattern)
					}
				}
				*list = append(*list, filter)
			}
		}
		p.watched[name] = watched
	}
	return ""
}

func (a cpAction) kind() string { return a.category + "/" + a.provider }

// cpUseActions are the IAM actions that let a role use a connection, any of
// which is enough. The older name goes with the older ARN.
func cpUseActions(connection string) []string {
	if strings.HasPrefix(connection, "arn:aws:"+codeStarPrefix+":") {
		return []string{codeStarPrefix + ":UseConnection"}
	}
	return []string{"codeconnections:UseConnection", codeStarPrefix + ":UseConnection"}
}

// cpConnection returns the row of an available connection, or why it is not.
func cpConnection(q querier, arn string) (row, string, error) {
	connection, err := findARN(q, "codeconnections", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return connection, "The connection " + arn + " does not exist.", nil
	}
	if err == nil && connection.Document["ConnectionStatus"] != "AVAILABLE" {
		return connection, "The connection " + arn + " is not available. Its handshake is not complete.", nil
	}
	return connection, "", err
}

// cpFetch is what a source action reads and where its artifact goes. It is part
// of the stored action until the action ends.
type cpFetch struct {
	Connection string `json:"connection"` // its name
	ARN        string `json:"arn"`
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	Commit     string `json:"commit"` // empty for the tip of the branch
	Clone      bool   `json:"clone"`
	Artifact   string `json:"artifact"`
	Bucket     string `json:"bucket"`
	Key        string `json:"key"`
	Source     string `json:"source"` // of the declaration that the action has
}

// cpPin is the revision that a trigger gives a source action.
type cpPin struct {
	Commit string `json:"commit"`
	Branch string `json:"branch,omitempty"`
}

// cpPlanFetch checks a source action as the role of the pipeline.
func (q *request) cpPlanFetch(tx *sql.Tx, plan *cpPlan, e *cpExec, a cpAction) (*cpFetch, *cpResult, error) {
	fail := func(result cpResult) (*cpFetch, *cpResult, error) { return nil, &result, nil }
	decide, refused, err := q.cpDecide(tx, plan)
	if err != nil || refused != nil {
		return nil, refused, err
	}
	f := &cpFetch{ARN: a.config["ConnectionArn"], Repository: a.config["FullRepositoryId"], Branch: a.config["BranchName"],
		Clone: a.config["OutputArtifactFormat"] == cpCloneFormat, Artifact: a.outputs[0], Bucket: plan.bucket, Key: cpArtifactKey(plan, a.outputs[0]), Source: plan.sources[a.name]}
	uses := cpUseActions(f.ARN)
	if !slices.ContainsFunc(uses, func(action string) bool { return decide(action, f.ARN) == "allowed" }) {
		return fail(cpFailed("PermissionError", "The policy of the pipeline role %s does not allow %s on %s.", plan.role, uses[0], f.ARN))
	}
	if decide("s3:PutObject", cpS3ARN(f.Bucket, f.Key)) != "allowed" {
		return fail(cpDenied(plan, "s3:PutObject", f.Bucket, f.Key))
	}
	connection, reason, err := cpConnection(tx, f.ARN)
	if err != nil {
		return nil, nil, err
	}
	if reason == "" && q.e.cfg.Repositories == nil {
		reason = cpNoRepositories
	}
	if reason != "" {
		return fail(cpFailed("ConfigurationError", "%s", reason))
	}
	f.Connection = connection.Name
	var text string
	if err := tx.QueryRowContext(q.ctx, "SELECT sources FROM aws_codepipeline_executions WHERE seq=?", e.seq).Scan(&text); err != nil {
		return nil, nil, err
	}
	pins := map[string]cpPin{}
	if err := json.Unmarshal([]byte(text), &pins); err != nil {
		return nil, nil, err
	}
	if pin, ok := pins[a.name]; ok {
		f.Commit = pin.Commit
		if pin.Branch != "" {
			f.Branch = pin.Branch
		}
	}
	return f, nil, nil
}

// cpFetches are the source actions that this process works on.
type cpFetches struct {
	mu      sync.Mutex
	running map[string]bool
	closed  bool
	stop    context.CancelFunc
	ctx     context.Context
	work    sync.WaitGroup
}

func (f *cpFetches) begin(id string) (context.Context, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.running[id] {
		return nil, false
	}
	if f.running == nil {
		f.running = map[string]bool{}
		f.ctx, f.stop = context.WithCancel(context.Background())
	}
	f.running[id] = true
	f.work.Add(1)
	return f.ctx, true
}

func (f *cpFetches) end(id string) {
	f.mu.Lock()
	delete(f.running, id)
	f.mu.Unlock()
	f.work.Done()
}

// close stops the work. The actions stay in progress and begin again when the
// simulator starts with the same state.
func (f *cpFetches) close() {
	f.mu.Lock()
	f.closed = true
	if f.stop != nil {
		f.stop()
	}
	f.mu.Unlock()
	f.work.Wait()
}

type cpFetchOrder struct {
	pipeline, id string
	action       string
	fetch        cpFetch
}

// cpLaunch reads a repository beside the requests, because it holds no
// transaction for that time.
func (q *request) cpLaunch(order cpFetchOrder) {
	ctx, ok := q.e.fetches.begin(order.id)
	if !ok {
		return
	}
	next := *q
	next.ctx = context.WithValue(context.WithoutCancel(q.ctx), pipelineRegionKey{}, q.region)
	next.cpBuilds, next.cpFetches, next.committed, next.w = nil, nil, nil, nil
	go func() {
		defer q.e.fetches.end(order.id)
		result, refs, data := next.cpRead(ctx, order.fetch)
		if ctx.Err() != nil {
			return
		}
		store := func(tx *sql.Tx, r row) error {
			if refs != nil {
				if err := next.cpRemember(tx, r, order.action, order.fetch.Source, refs, false); err != nil {
					return err
				}
			}
			return next.cpFetched(tx, r, order, result, data)
		}
		err := next.cpWith(order.pipeline, store)
		var gone *fault
		for try := 0; err != nil && !errors.As(err, &gone) && try < 3; try++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			err = next.cpWith(order.pipeline, store)
		}
		if err != nil {
			slog.Error("A source action of a pipeline was not stored", "pipeline", order.pipeline, "error", err)
		}
	}()
}

// cpRead reads the commit of a source action and prepares its artifact.
func (q *request) cpRead(ctx context.Context, f cpFetch) (cpResult, map[string]string, []byte) {
	refused := func(err error) (cpResult, map[string]string, []byte) {
		var refusal *RepositoryRefusal
		if !errors.As(err, &refusal) {
			slog.Error("A repository was not read", "error", err)
			return cpFailed("JobFailed", "The simulator could not read the repository %s.", f.Repository), nil, nil
		}
		return cpFailed("ConfigurationError", "[%s] %s", f.Repository, refusal.Message), nil, nil
	}
	if q.e.cfg.Repositories == nil {
		// An earlier start with a connection left the action in progress.
		return cpFailed("ConfigurationError", cpNoRepositories), nil, nil
	}
	var refs map[string]string
	if f.Commit == "" {
		var err error
		if refs, err = q.e.cfg.Repositories.Refs(ctx, f.Connection, f.Repository); err != nil {
			return refused(err)
		}
		if f.Commit = refs["refs/heads/"+f.Branch]; f.Commit == "" {
			return cpFailed("ConfigurationError", "[%s] No branch %s was found.", f.Repository, f.Branch), refs, nil
		}
	}
	commit, err := q.e.cfg.Repositories.Commit(ctx, f.Connection, f.Repository, f.Commit, !f.Clone)
	if err != nil {
		return refused(err)
	}
	data := commit.Archive
	if f.Clone {
		if data, err = json.Marshal(cbCloneReference{Connection: f.ARN, Repository: f.Repository, Branch: f.Branch, Commit: f.Commit}); err != nil {
			return refused(err)
		}
	}
	return cpResult{
		artifacts: []any{cpArtifact(f.Artifact, f.Bucket, f.Key)},
		variables: map[string]any{"AuthorDate": commit.Authored.UTC().Format(time.RFC3339), "BranchName": f.Branch, "CommitId": f.Commit,
			"CommitMessage": commit.Message, "ConnectionArn": f.ARN, "FullRepositoryName": f.Repository},
		revision: map[string]any{"name": f.Artifact, "revisionId": f.Commit},
	}, refs, data
}

// cpFetched ends a source action, unless it was abandoned.
func (q *request) cpFetched(tx *sql.Tx, r row, order cpFetchOrder, result cpResult, data []byte) error {
	var text string
	var seq, execution int64
	err := tx.QueryRowContext(q.ctx, "SELECT seq,execution,detail FROM aws_codepipeline_actions WHERE id=? AND status='InProgress'", order.id).Scan(&seq, &execution, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if result.code == "" {
		failed, err := q.cpWrite(tx, order.fetch.Bucket, order.fetch.Key, data)
		if err != nil {
			return err
		}
		if failed != nil {
			result = *failed
		}
	}
	detail, err := cpDetail(text)
	if err != nil {
		return err
	}
	delete(detail, "fetch")
	status := result.record(detail)
	encoded, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	now := q.now().UnixMilli()
	if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_actions SET status=?,update_ms=?,detail=? WHERE seq=?", status, now, string(encoded), seq)); err != nil {
		return err
	}
	if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_codepipeline_executions SET update_ms=? WHERE seq=?", now, execution)); err != nil {
		return err
	}
	return q.cpAdvance(tx, r)
}

// cpSourceKey tells whether the refs that were seen belong to the repository
// and the filters that an action has now.
func cpSourceKey(doc map[string]any, action string) string {
	for _, item := range cpList(cpObject(cpList(doc["stages"])[0])["actions"]) {
		if declared := cpObject(item); declared["name"] == action {
			return fingerprint(map[string]any{"configuration": declared["configuration"], "triggers": doc["triggers"]})
		}
	}
	return ""
}

// cpRemember stores the refs that were seen, either only the first ones of a
// source or the newest. An update of the pipeline during the read can have changed
// the source. Then the refs say nothing about the present one.
func (q *request) cpRemember(tx *sql.Tx, r row, action, source string, refs map[string]string, replace bool) error {
	if source != cpSourceKey(r.Document, action) {
		return nil
	}
	text, err := json.Marshal(refs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_codepipeline_sources(pipeline,action,source,refs) VALUES(?,?,?,?)
 ON CONFLICT(pipeline,action) DO UPDATE SET source=excluded.source,refs=excluded.refs WHERE ? OR source<>excluded.source`, r.ARN, action, source, string(text), replace)
	return err
}

// RunPipelineSources starts pipelines whose sources changed until ctx ends, and
// continues source actions that an earlier process left. It also sends the events
// that wait.
func (e *Engine) RunPipelineSources(ctx context.Context) {
	if e == nil || e.cfg.Repositories == nil && e.cfg.PipelineEvents == nil || e.bySpec("codepipeline") == nil {
		return
	}
	defer e.fetches.close()
	everyTick(ctx, cpSourcePeriod, func() {
		e.cpSend()
		if e.cfg.Repositories != nil {
			e.cpWatch(ctx)
		}
	})
}

func (e *Engine) bySpec(model string) *binding {
	for _, b := range e.bindings {
		if b.spec.Model == model {
			return b
		}
	}
	return nil
}

func (e *Engine) cpWatch(ctx context.Context) {
	pipelines, err := listKind(e.store.db, "codepipeline", "pipeline")
	if err != nil {
		slog.Error("The sources of pipelines were not checked", "error", err)
		return
	}
	seen := map[[2]string]map[string]string{}
	for _, r := range pipelines {
		q := &request{e: e, b: e.bySpec("codepipeline"), region: r.Region, ctx: context.WithValue(ctx, pipelineRegionKey{}, r.Region)}
		if err := q.cpCheck(r, seen); err != nil && ctx.Err() == nil {
			slog.Warn("The sources of a pipeline were not checked", "pipeline", r.ARN, "error", err)
		}
	}
}

// cpCheck starts a pipeline for each of its refs that changed.
func (q *request) cpCheck(r row, seen map[[2]string]map[string]string) error {
	name := cpText(r.Document["name"])
	var open int
	if err := q.e.store.db.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codepipeline_actions WHERE pipeline=? AND status='InProgress' AND json_extract(detail,'$.fetch') IS NOT NULL", r.ARN).Scan(&open); err != nil {
		return err
	}
	if open > 0 {
		if err := q.cpWith(name, func(*sql.Tx, row) error { return nil }); err != nil {
			return err
		}
	}
	plan, err := cpPlanOf(r.Document, q.region)
	if err != nil {
		return nil // Only a pipeline that can run starts.
	}
	for _, a := range plan.stages[0].actions {
		if plan.watched[a.name] == nil {
			continue
		}
		connection, reason, err := cpConnection(q.e.store.db, a.config["ConnectionArn"])
		if err != nil {
			return err
		}
		if reason != "" {
			continue
		}
		repository := [2]string{connection.Name, a.config["FullRepositoryId"]}
		refs, read := seen[repository]
		if !read {
			if refs, err = q.e.cfg.Repositories.Refs(q.ctx, repository[0], repository[1]); err != nil {
				return err
			}
			seen[repository] = refs
		}
		if err := q.cpChanged(name, a, plan.sources[a.name], refs); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) cpChanged(name string, a cpAction, source string, refs map[string]string) error {
	arn := q.cpARN(name)
	known := func(db querier, r row) (map[string]string, error) {
		var text string
		err := db.QueryRow("SELECT refs FROM aws_codepipeline_sources WHERE pipeline=? AND action=? AND source=?", arn, a.name, cpSourceKey(r.Document, a.name)).Scan(&text)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		before := map[string]string{}
		return before, json.Unmarshal([]byte(text), &before)
	}
	r, err := findARN(q.e.store.db, "codepipeline", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if source != cpSourceKey(r.Document, a.name) {
		return nil
	}
	if before, err := known(q.e.store.db, r); err != nil || before != nil && maps.Equal(before, refs) {
		return err
	}
	return q.cpWith(name, func(tx *sql.Tx, r row) error {
		if source != cpSourceKey(r.Document, a.name) {
			return nil
		}
		before, err := known(tx, r)
		if err != nil {
			return err
		}
		if err := q.cpRemember(tx, r, a.name, source, refs, true); err != nil {
			return err
		}
		plan, err := cpPlanOf(r.Document, q.region)
		if before == nil || err != nil || plan.watched[a.name] == nil {
			return nil
		}
		for _, ref := range slices.Sorted(maps.Keys(refs)) {
			if refs[ref] == before[ref] || !plan.watched[a.name].starts(ref) {
				continue
			}
			pin := cpPin{Commit: refs[ref]}
			if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				pin.Branch = branch
			}
			start := cpStarted{kind: "WebhookV2", detail: a.config["ConnectionArn"], pins: map[string]cpPin{a.name: pin}}
			var refusal *fault
			if _, err := q.cpBegin(tx, r, start); err != nil && !errors.As(err, &refusal) {
				return err
			}
			// The first of several changes takes the source stage before the next.
			if err := q.cpAdvance(tx, r); err != nil {
				return err
			}
		}
		return nil
	})
}

// cpStarted says what starts an execution.
type cpStarted struct {
	kind, detail string
	token        any
	pins         map[string]cpPin
}

// cpBegin adds an execution of a pipeline that can run.
func (q *request) cpBegin(tx *sql.Tx, r row, started cpStarted) (string, error) {
	plan, err := cpPlanOf(r.Document, q.region)
	if err != nil {
		return "", err
	}
	if plan.mode == "QUEUED" {
		var active int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_codepipeline_executions WHERE pipeline=? AND place<>'done'", r.ARN).Scan(&active); err != nil {
			return "", err
		}
		if active >= cpMaxQueuedExecutions {
			return "", &fault{kind: "limit", code: "ConcurrentPipelineExecutionsLimitExceededException", message: "The pipeline has reached the limit of 50 concurrent executions."}
		}
	}
	pins := []byte("{}")
	if len(started.pins) > 0 {
		if pins, err = json.Marshal(started.pins); err != nil {
			return "", err
		}
	}
	id := newID("uuid", "")
	version, _ := cpInt(r.Document["version"])
	now := q.now().UnixMilli()
	return id, exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_codepipeline_executions(id,pipeline,version,mode,status,stage,place,trigger_type,trigger_detail,sources,token,start_ms,update_ms)
 VALUES(?,?,?,?,'InProgress',0,'waiting',?,?,?,?,?,?)`, id, r.ARN, version, plan.mode, started.kind, started.detail, string(pins), started.token, now, now))
}

// cpFirst starts a new pipeline that has a connection source, as AWS starts
// every new pipeline. The pipeline exists by now, so a failure does not undo it.
func (q *request) cpFirst(pipeline map[string]any) {
	sources := cpList(cpObject(cpList(pipeline["stages"])[0])["actions"])
	if !slices.ContainsFunc(sources, func(a any) bool {
		return cpObject(cpObject(a)["actionTypeId"])["provider"] == "CodeStarSourceConnection"
	}) {
		return
	}
	name := cpText(pipeline["name"])
	err := q.cpWith(name, func(tx *sql.Tx, r row) error {
		if _, err := q.cpBegin(tx, r, cpStarted{kind: "CreatePipeline", detail: q.cpCaller()}); err != nil {
			return err
		}
		return q.cpAdvance(tx, r)
	})
	if err != nil {
		slog.Warn("A new pipeline did not start", "pipeline", name, "error", err)
	}
}
