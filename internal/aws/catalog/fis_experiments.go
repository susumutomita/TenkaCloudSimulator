package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AWS Fault Injection Service experiments. docs/aws-fis.md records which rule
// comes from which official page. An experiment is one catalog row of kind
// "experiment"; its state is never advanced by a background job but derived
// on every read from the schedule stored at StartExperiment and the engine
// clock. aws_fis_experiments indexes each experiment row by Region, template
// and end time, so the quota count, the retention sweep and one page of
// ListExperiments read only the rows they need instead of decoding every
// experiment of the Region. Releases before StartExperiment existed stored no
// experiment rows, so the index needs no backfill. The only fault is aws:kinesis:stream-provisioned-throughput-exception
// on local Kinesis data streams: its windows live in aws_fis_faults, which
// the Kinesis data plane reads inside its own transaction.

const fisSchema = `
CREATE TABLE IF NOT EXISTS aws_fis_faults(
 experiment INTEGER NOT NULL, action TEXT NOT NULL, stream INTEGER NOT NULL,
 starts INTEGER NOT NULL, ends INTEGER NOT NULL CHECK(ends>starts),
 PRIMARY KEY(experiment, action, stream)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_fis_fault_stream ON aws_fis_faults(stream, starts, ends);
CREATE TABLE IF NOT EXISTS aws_fis_experiments(
 seq INTEGER PRIMARY KEY, region TEXT NOT NULL, id TEXT NOT NULL, template TEXT NOT NULL, ends INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_fis_experiment_ends ON aws_fis_experiments(region, ends);
CREATE INDEX IF NOT EXISTS aws_fis_experiment_template ON aws_fis_experiments(region, template, seq);
CREATE TRIGGER IF NOT EXISTS aws_fis_delete_experiment AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='fis' AND OLD.kind='experiment' BEGIN
 DELETE FROM aws_fis_faults WHERE experiment=OLD.seq;
 DELETE FROM aws_fis_experiments WHERE seq=OLD.seq;
END;`

const (
	fisWait     = "aws:fis:wait"
	fisThrottle = "aws:kinesis:stream-provisioned-throughput-exception"
	fisStream   = "aws:kinesis:stream"

	// Quotas of the "Quotas and limitations for AWS Fault Injection Service"
	// page of the user guide; none is adjustable.
	fisTemplateActions    = 20
	fisTemplateConditions = 5
	fisActiveExperiments  = 5
	fisParallelActions    = 10
	fisMinAction          = time.Minute
	fisMaxAction          = 12 * time.Hour
	fisMaxExperiment      = 12 * time.Hour
	fisRetention          = 120 * 24 * time.Hour
	fisPage               = 100
)

func fisInvalid(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

func fisMissing(format string, args ...any) error {
	return Failure("ResourceNotFoundException", fmt.Sprintf(format, args...))
}

func fisQuota(format string, args ...any) error {
	return Failure("ServiceQuotaExceededException", fmt.Sprintf(format, args...))
}

// fisTemplateQuotas applies the documented per-template quotas to a create or
// update request.
func fisTemplateQuotas(input map[string]any) error {
	if actions, _ := input["actions"].(map[string]any); len(actions) > fisTemplateActions {
		return fisQuota("An experiment template may have at most %d actions.", fisTemplateActions)
	}
	if conditions, _ := input["stopConditions"].([]any); len(conditions) > fisTemplateConditions {
		return fisQuota("An experiment template may have at most %d stop conditions.", fisTemplateConditions)
	}
	return nil
}

// fisInitTemplate completes the experiment options of a new template with
// the documented defaults for the members the request left out.
func fisInitTemplate(document map[string]any) {
	options := map[string]any{"accountTargeting": "single-account", "emptyTargetResolutionMode": "fail"}
	supplied, _ := document["experimentOptions"].(map[string]any)
	for key, value := range supplied {
		options[key] = value
	}
	document["experimentOptions"] = options
}

// fisPatchOptions keeps the account targeting of a template whose update
// names only the empty target resolution mode.
func fisPatchOptions(previous, document map[string]any) error {
	before, _ := previous["experimentOptions"].(map[string]any)
	options, _ := document["experimentOptions"].(map[string]any)
	merged := map[string]any{}
	for key, value := range before {
		merged[key] = value
	}
	for key, value := range options {
		merged[key] = value
	}
	document["experimentOptions"] = merged
	return nil
}

// fisAuthorizeActions authorizes a template write on the ARN of every action
// it names: the service authorization reference lists the action resource
// type beside the experiment template for both operations.
func (q *request) fisAuthorizeActions() error {
	if q.op.Name != "CreateExperimentTemplate" && q.op.Name != "UpdateExperimentTemplate" {
		return nil
	}
	actions, _ := q.input["actions"].(map[string]any)
	ids := []string{}
	for _, value := range actions {
		action, _ := value.(map[string]any)
		if id, _ := action["actionId"].(string); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := q.authorizeAction("fis:"+q.op.Name, fmt.Sprintf("arn:aws:fis:%s:%s:action/%s", q.region, q.e.cfg.Account, id)); err != nil {
			return err
		}
	}
	return nil
}

// fisPassRole checks iam:PassRole on the experiment role that a template
// write names: the service authorization reference lists it as a dependent
// action of CreateExperimentTemplate and UpdateExperimentTemplate. An update
// that does not name a role passes none.
func (q *request) fisPassRole() error {
	if q.op.Name != "CreateExperimentTemplate" && q.op.Name != "UpdateExperimentTemplate" {
		return nil
	}
	role, _ := q.input["roleArn"].(string)
	if role == "" {
		return nil
	}
	return q.authorizeAction("iam:PassRole", role)
}

var fisDurationPattern = regexp.MustCompile(`^PT(?:([0-9]{1,5})H)?(?:([0-9]{1,5})M)?(?:([0-9]{1,5})S)?$`)

// fisDuration parses the ISO 8601 form the actions reference shows (PT1M):
// hours, minutes and seconds as whole numbers.
func fisDuration(text string) (time.Duration, bool) {
	parts := fisDurationPattern.FindStringSubmatch(text)
	if parts == nil || parts[1]+parts[2]+parts[3] == "" {
		return 0, false
	}
	var total time.Duration
	for i, unit := range []time.Duration{time.Hour, time.Minute, time.Second} {
		if parts[i+1] != "" {
			n, _ := strconv.Atoi(parts[i+1])
			total += time.Duration(n) * unit
		}
	}
	return total, true
}

type fisWindow struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type fisResolved struct {
	Target string `json:"target"`
	Type   string `json:"type"`
	ARN    string `json:"arn"`
	// Stream is the catalog sequence of the resolved stream incarnation.
	Stream int64 `json:"stream"`
}

type fisFailure struct {
	Code     string `json:"code"`
	Location string `json:"location"`
	Reason   string `json:"reason"`
}

// fisStored is the document of one experiment row. Outcome is fixed when the
// experiment starts or is stopped: "run" (scheduled; running or completed by
// the clock), "skipped" (actions mode skip-all), "failed" (target resolution)
// or "stopped". Ends is the time the experiment reached or will reach its end.
type fisStored struct {
	Experiment map[string]any       `json:"experiment"`
	Outcome    string               `json:"outcome"`
	Start      int64                `json:"start"`
	Ends       int64                `json:"ends"`
	Stopped    int64                `json:"stopped"`
	Windows    map[string]fisWindow `json:"windows"`
	Resolved   []fisResolved        `json:"resolved"`
	Failure    *fisFailure          `json:"failure,omitempty"`
}

func fisLoad(r row) (fisStored, error) {
	var st fisStored
	data, err := json.Marshal(r.Document)
	if err != nil {
		return st, err
	}
	if err = json.Unmarshal(data, &st); err != nil {
		return st, fmt.Errorf("stored FIS experiment %s is damaged: %w", r.ID, err)
	}
	actions, _ := st.Experiment["actions"].(map[string]any)
	valid := st.Experiment != nil && st.Start > 0 && st.Ends >= st.Start
	switch st.Outcome {
	case "run", "stopped":
		valid = valid && len(st.Windows) == len(actions) && len(actions) > 0
		for name, w := range st.Windows {
			if _, ok := actions[name]; !ok || w.Start < st.Start || w.End <= w.Start {
				valid = false
			}
		}
		if st.Outcome == "stopped" {
			valid = valid && st.Stopped >= st.Start && st.Stopped == st.Ends
		}
	case "skipped":
	case "failed":
		valid = valid && st.Failure != nil
	default:
		valid = false
	}
	if !valid {
		return st, fmt.Errorf("stored FIS experiment %s is damaged", r.ID)
	}
	return st, nil
}

func (st fisStored) document() (map[string]any, error) {
	data, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var document map[string]any
	err = decoder.Decode(&document)
	return document, err
}

// expired reports whether AWS would have removed the experiment: stopped,
// completed and failed experiments are removed after 120 days.
func (st fisStored) expired(now time.Time) bool {
	return st.Ends+fisRetention.Milliseconds() <= now.UnixMilli()
}

// running reports whether the experiment counts as active at now.
func (st fisStored) running(now time.Time) bool {
	return st.Outcome == "run" && now.UnixMilli() < st.Ends
}

func fisTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// view renders the experiment as it is at now.
func (st fisStored) view(r row, account string, now time.Time) map[string]any {
	at := now.UnixMilli()
	out := map[string]any{}
	for key, value := range st.Experiment {
		out[key] = value
	}
	tags := map[string]any{}
	for key, value := range r.Tags {
		tags[key] = value
	}
	out["tags"] = tags
	out["startTime"] = fisTime(st.Start)
	state := map[string]any{}
	switch {
	case st.Outcome == "failed":
		state["status"], state["reason"] = "failed", st.Failure.Reason
		state["error"] = map[string]any{"accountId": account, "code": st.Failure.Code, "location": st.Failure.Location}
	case st.Outcome == "stopped":
		state["status"], state["reason"] = "stopped", "Experiment stopped by StopExperiment."
	case st.Outcome == "run" && at < st.Ends:
		state["status"], state["reason"] = "running", "Experiment is running."
	default:
		state["status"], state["reason"] = "completed", "Experiment completed."
	}
	if state["status"] != "running" {
		out["endTime"] = fisTime(st.Ends)
	}
	out["state"] = state
	static, _ := st.Experiment["actions"].(map[string]any)
	actions := map[string]any{}
	for name, value := range static {
		action := map[string]any{}
		source, _ := value.(map[string]any)
		for key, item := range source {
			action[key] = item
		}
		w := st.Windows[name]
		status, reason := "pending", "Initial state"
		switch st.Outcome {
		case "skipped":
			status, reason = "skipped", "Action was skipped because the experiment ran in the skip-all actions mode."
		case "run", "stopped":
			limit := at
			if st.Outcome == "stopped" {
				limit = st.Stopped
			}
			switch {
			case w.End <= limit:
				status, reason = "completed", "Action was completed."
				action["startTime"], action["endTime"] = fisTime(w.Start), fisTime(w.End)
			case w.Start <= limit && st.Outcome == "stopped":
				status, reason = "stopped", "Action was stopped by StopExperiment."
				action["startTime"], action["endTime"] = fisTime(w.Start), fisTime(st.Stopped)
			case w.Start <= limit:
				status, reason = "running", "Action is running."
				action["startTime"] = fisTime(w.Start)
			case st.Outcome == "stopped":
				status, reason = "cancelled", "The experiment stopped before the action started."
			}
		}
		action["state"] = map[string]any{"status": status, "reason": reason}
		actions[name] = action
	}
	out["actions"] = actions
	return out
}

func (q *request) fisExperimentARN(id string) string {
	return fmt.Sprintf("arn:aws:fis:%s:%s:experiment/%s", q.region, q.e.cfg.Account, id)
}

func (q *request) fisProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("FIS output does not fit the official shape")
	}
	return value.(map[string]any), nil
}

// fisFind reads one experiment of the request's Region that AWS would still
// retain. The ARN is built from the identifier, so nothing is matched by name.
func (q *request) fisFind(db querier, id string, now time.Time) (row, fisStored, error) {
	r, err := findARN(db, "fis", q.fisExperimentARN(id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, fisStored{}, fisMissing("Experiment %s does not exist.", id)
	}
	if err != nil {
		return r, fisStored{}, err
	}
	st, err := fisLoad(r)
	if err == nil && st.expired(now) {
		err = fisMissing("Experiment %s does not exist.", id)
	}
	return r, st, err
}

// fisPlan is what StartExperiment derives from a template before it writes.
type fisPlan struct {
	windows map[string]fisWindow
	// streams lists, per throttling action, the target name it injects into.
	streams map[string]string
	targets map[string][]string
	ends    int64
}

// fisRunnable checks that the simulator can run every part of a stored
// template truthfully and schedules its actions from start. Templates are
// stored without these checks, so they are applied here, on use.
func fisRunnable(template map[string]any, start int64) (fisPlan, error) {
	plan := fisPlan{windows: map[string]fisWindow{}, streams: map[string]string{}, targets: map[string][]string{}, ends: start}
	if options, _ := template["experimentOptions"].(map[string]any); options["accountTargeting"] != "single-account" {
		return plan, fisInvalid("The simulator runs single-account experiments only.")
	}
	conditions, _ := template["stopConditions"].([]any)
	if len(conditions) > fisTemplateConditions {
		return plan, fisInvalid("The template has more than %d stop conditions.", fisTemplateConditions)
	}
	for _, item := range conditions {
		if condition, _ := item.(map[string]any); condition["source"] != "none" {
			return plan, fisInvalid("The simulator does not evaluate CloudWatch alarm stop conditions; start only templates whose stop condition source is none.")
		}
	}
	for _, member := range []string{"logConfiguration", "experimentReportConfiguration"} {
		if _, ok := template[member]; ok {
			return plan, fisInvalid("The simulator writes no experiment logs or reports; start only templates without %s.", member)
		}
	}
	targets, _ := template["targets"].(map[string]any)
	for name, value := range targets {
		target, _ := value.(map[string]any)
		if target["resourceType"] != fisStream {
			return plan, fisInvalid("Target %s has resource type %v; the simulator resolves %s only.", name, target["resourceType"], fisStream)
		}
		for _, member := range []string{"resourceTags", "filters", "parameters"} {
			if _, ok := target[member]; ok {
				return plan, fisInvalid("Target %s uses %s; the simulator resolves targets by resourceArns only.", name, member)
			}
		}
		if target["selectionMode"] != "ALL" {
			return plan, fisInvalid("Target %s uses selection mode %v; the simulator does not sample targets and supports ALL only.", name, target["selectionMode"])
		}
		arns, _ := target["resourceArns"].([]any)
		if len(arns) == 0 {
			return plan, fisInvalid("Target %s names no resource ARN.", name)
		}
		for _, item := range arns {
			if arn, _ := item.(string); !slices.Contains(plan.targets[name], arn) {
				plan.targets[name] = append(plan.targets[name], arn)
			}
		}
	}
	actions, _ := template["actions"].(map[string]any)
	if len(actions) == 0 || len(actions) > fisTemplateActions {
		return plan, fisInvalid("An experiment needs 1 to %d actions.", fisTemplateActions)
	}
	lengths := map[string]time.Duration{}
	after := map[string][]string{}
	for name, value := range actions {
		action, _ := value.(map[string]any)
		id, _ := action["actionId"].(string)
		parameters, _ := action["parameters"].(map[string]any)
		bound, _ := action["targets"].(map[string]any)
		allowed := []string{"duration"}
		switch id {
		case fisWait:
			if len(bound) != 0 {
				return plan, fisInvalid("Action %s: %s takes no target.", name, fisWait)
			}
		case fisThrottle:
			allowed = append(allowed, "percentage")
			target, _ := bound["KinesisStreams"].(string)
			if len(bound) != 1 || plan.targets[target] == nil {
				return plan, fisInvalid("Action %s must name one target of this template under the key KinesisStreams.", name)
			}
			plan.streams[name] = target
			percentage, _ := parameters["percentage"].(string)
			n, err := strconv.Atoi(percentage)
			if err != nil || n < 1 || n > 100 || strconv.Itoa(n) != percentage {
				return plan, fisInvalid("Action %s: percentage must be a whole number from 1 to 100.", name)
			}
			if n != 100 {
				return plan, fisInvalid("Action %s: the simulator does not sample requests and injects the fault into every call, so percentage must be 100.", name)
			}
		default:
			return plan, fisInvalid("Action %s uses %s; the simulator runs %s and %s only.", name, id, fisWait, fisThrottle)
		}
		for key := range parameters {
			if !slices.Contains(allowed, key) {
				return plan, fisInvalid("Action %s: %s has no parameter %s.", name, id, key)
			}
		}
		text, _ := parameters["duration"].(string)
		length, ok := fisDuration(text)
		if !ok || length < fisMinAction || length > fisMaxAction {
			return plan, fisInvalid("Action %s: duration must be an ISO 8601 duration such as PT1M, from one minute to 12 hours.", name)
		}
		lengths[name] = length
		list, _ := action["startAfter"].([]any)
		for _, item := range list {
			previous, _ := item.(string)
			if _, ok := actions[previous]; !ok || previous == name {
				return plan, fisInvalid("Action %s starts after %s, which is not another action of the template.", name, previous)
			}
			after[name] = append(after[name], previous)
		}
	}
	// An action starts when every action it follows has ended, or with the
	// experiment. Names are scheduled in sorted order so a cycle is reported
	// for the same action every time.
	names := make([]string, 0, len(actions))
	for name := range actions {
		names = append(names, name)
	}
	sort.Strings(names)
	visiting := map[string]bool{}
	var schedule func(string) (int64, error)
	schedule = func(name string) (int64, error) {
		if w, ok := plan.windows[name]; ok {
			return w.End, nil
		}
		if visiting[name] {
			return 0, fisInvalid("Action %s is part of a startAfter cycle.", name)
		}
		visiting[name] = true
		begin := start
		for _, previous := range after[name] {
			end, err := schedule(previous)
			if err != nil {
				return 0, err
			}
			begin = max(begin, end)
		}
		end := begin + lengths[name].Milliseconds()
		plan.windows[name] = fisWindow{begin, end}
		plan.ends = max(plan.ends, end)
		return end, nil
	}
	for _, name := range names {
		if _, err := schedule(name); err != nil {
			return plan, err
		}
	}
	if plan.ends-start > fisMaxExperiment.Milliseconds() {
		return plan, fisQuota("The actions of this template run for more than the 12 hours one experiment may last.")
	}
	for _, name := range names {
		parallel := 0
		for _, other := range plan.windows {
			if w := plan.windows[name]; other.Start <= w.Start && w.Start < other.End {
				parallel++
			}
		}
		if parallel > fisParallelActions {
			return plan, fisQuota("More than %d actions of this template would run in parallel.", fisParallelActions)
		}
	}
	return plan, nil
}

// fisSnapshot copies the members of a template that an experiment reports.
func fisSnapshot(template map[string]any, mode string) map[string]any {
	options := map[string]any{"actionsMode": mode}
	stored, _ := template["experimentOptions"].(map[string]any)
	for key, value := range stored {
		options[key] = value
	}
	out := map[string]any{"experimentOptions": options, "targetAccountConfigurationsCount": int64(0)}
	for _, member := range []string{"roleArn", "targets", "actions", "stopConditions"} {
		if value, ok := template[member]; ok {
			out[member] = value
		}
	}
	return out
}

func (q *request) fisReplayed(db querier, token string) (string, string, error) {
	var request, arn string
	err := db.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service='fis' AND region=? AND operation='StartExperiment' AND token=? AND created>?", q.region, token, q.now().Unix()-idempotencyLifetime).Scan(&request, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return request, arn, err
}

func fisStartExperiment(q *request) (map[string]any, error) {
	templateID := q.input["experimentTemplateId"].(string)
	token := q.input["clientToken"].(string)
	mode := "run-all"
	if options, ok := q.input["experimentOptions"].(map[string]any); ok {
		if text, ok := options["actionsMode"].(string); ok {
			mode = text
		}
	}
	// The model's patterns accept U+0000 in a client token and in tags; the
	// simulator refuses it before anything is authorized or stored.
	if strings.ContainsRune(token, 0) {
		return nil, fisInvalid("The client token must not contain U+0000.")
	}
	if tags, _ := q.input["tags"].(map[string]any); tags != nil {
		for key, value := range tags {
			if text, _ := value.(string); strings.ContainsRune(key, 0) || strings.ContainsRune(text, 0) {
				return nil, fisInvalid("Tag keys and values must not contain U+0000.")
			}
		}
	}
	request := fingerprint(q.input, "clientToken")
	if err := q.authorize(fmt.Sprintf("arn:aws:fis:%s:%s:experiment-template/%s", q.region, q.e.cfg.Account, templateID)); err != nil {
		return nil, err
	}
	// A repeated client token names the experiment it created, so that one is
	// the experiment resource the caller must be allowed to start.
	_, known, err := q.fisReplayed(q.e.store.db, token)
	if err != nil {
		return nil, err
	}
	id, err := newID("alnum:14:EXP", "")
	if err != nil {
		return nil, err
	}
	arn := q.fisExperimentARN(id)
	if known != "" {
		arn = known
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	// The service authorization reference lists fis:TagResource as a
	// dependent action of StartExperiment: a start that tags its experiment
	// must also be allowed to tag it.
	if tags, _ := q.input["tags"].(map[string]any); len(tags) > 0 {
		if err := q.authorizeAction("fis:TagResource", arn); err != nil {
			return nil, err
		}
	}
	now := q.now()
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		previous, existing, err := q.fisReplayed(tx, token)
		if err != nil {
			return err
		}
		if existing != known {
			return Failure("ConflictException", "The client token was used by a concurrent request; send the request again.")
		}
		if existing != "" {
			if previous != request {
				return Failure("ConflictException", "The client token was already used with different parameters.")
			}
			r, err := findARN(tx, "fis", existing)
			if errors.Is(err, sql.ErrNoRows) {
				return Failure("ConflictException", "The experiment started with this client token no longer exists.")
			}
			if err != nil {
				return err
			}
			st, err := fisLoad(r)
			if err != nil {
				return err
			}
			out = map[string]any{"experiment": st.view(r, q.e.cfg.Account, now)}
			return nil
		}
		template, err := findBy(tx, "fis", q.region, "experimentTemplate", "", templateID, "id")
		if errors.Is(err, sql.ErrNoRows) {
			return fisMissing("Experiment template %s does not exist.", templateID)
		}
		if err != nil {
			return err
		}
		plan, err := fisRunnable(template.Document, now.UnixMilli())
		if err != nil {
			return err
		}
		// Experiments AWS would have removed stop using the metadata budget.
		if _, err = tx.Exec(`DELETE FROM aws_catalog_resources WHERE service='fis' AND region=? AND kind='experiment' AND parent='' AND id IN (SELECT id FROM aws_fis_experiments WHERE region=? AND ends<=?)`, q.region, q.region, now.UnixMilli()-fisRetention.Milliseconds()); err != nil {
			return err
		}
		// Only a scheduled experiment ends after the clock: failed, previewed and
		// stopped ones ended when they were stored.
		var active int
		if err = tx.QueryRow(`SELECT count(*) FROM aws_fis_experiments WHERE region=? AND ends>?`, q.region, now.UnixMilli()).Scan(&active); err != nil {
			return err
		}
		if active >= fisActiveExperiments {
			return fisQuota("At most %d experiments may be active in a Region.", fisActiveExperiments)
		}
		experiment := fisSnapshot(template.Document, mode)
		experiment["id"], experiment["arn"], experiment["experimentTemplateId"] = id, arn, template.ID
		experiment["creationTime"] = now.Format(time.RFC3339Nano)
		st := fisStored{Experiment: experiment, Outcome: "run", Start: now.UnixMilli(), Ends: plan.ends, Windows: plan.windows}
		names := make([]string, 0, len(plan.targets))
		for name := range plan.targets {
			names = append(names, name)
		}
		sort.Strings(names)
		prefix := fmt.Sprintf("arn:aws:kinesis:%s:%s:stream/", q.region, q.e.cfg.Account)
		for _, name := range names {
			for _, target := range plan.targets[name] {
				stream, err := findARN(tx, "kinesis", target)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if err != nil || !strings.HasPrefix(target, prefix) {
					if st.Failure == nil {
						st.Failure = &fisFailure{"InvalidTarget", "Target " + name, "Target resolution failed: " + target + " is not a Kinesis data stream of this account and Region."}
					}
					continue
				}
				st.Resolved = append(st.Resolved, fisResolved{name, fisStream, target, stream.Seq})
			}
		}
		switch {
		case st.Failure != nil:
			st.Outcome, st.Ends, st.Windows, st.Resolved = "failed", st.Start, nil, nil
		case mode == "skip-all":
			st.Outcome, st.Ends, st.Windows = "skipped", st.Start, nil
		}
		document, err := st.document()
		if err != nil {
			return err
		}
		r := row{Service: "fis", Region: q.region, Kind: "experiment", ID: id, ARN: arn, Document: document, Tags: map[string]string{}}
		if tags, ok := q.input["tags"].(map[string]any); ok {
			for key, value := range tags {
				r.Tags[key], _ = value.(string)
			}
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err = insertRow(tx, r); err != nil {
			return err
		}
		if err = exactlyOne(tx.Exec("INSERT INTO aws_fis_experiments VALUES(?,?,?,?,?)", r.Seq, q.region, id, template.ID, st.Ends)); err != nil {
			return err
		}
		if st.Outcome == "run" {
			for _, resolved := range st.Resolved {
				for action, target := range plan.streams {
					if target != resolved.Target {
						continue
					}
					w := plan.windows[action]
					if err = exactlyOne(tx.Exec("INSERT INTO aws_fis_faults VALUES(?,?,?,?,?)", r.Seq, action, resolved.Stream, w.Start, w.End)); err != nil {
						return err
					}
				}
			}
		}
		if _, err = tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", now.Unix()-idempotencyLifetime); err != nil {
			return err
		}
		var tokens int
		if err = tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&tokens); err != nil {
			return err
		}
		if tokens >= maxIdempotencyRows {
			return &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
		}
		if err = exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", "fis", q.region, "StartExperiment", token, request, arn, now.Unix())); err != nil {
			return err
		}
		out = map[string]any{"experiment": st.view(r, q.e.cfg.Account, now)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.fisProject(out)
}

func fisGetExperiment(q *request) (map[string]any, error) {
	id := q.input["id"].(string)
	if err := q.authorize(q.fisExperimentARN(id)); err != nil {
		return nil, err
	}
	now := q.now()
	r, st, err := q.fisFind(q.e.store.db, id, now)
	if err != nil {
		return nil, err
	}
	return q.fisProject(map[string]any{"experiment": st.view(r, q.e.cfg.Account, now)})
}

func fisStopExperiment(q *request) (map[string]any, error) {
	id := q.input["id"].(string)
	if err := q.authorize(q.fisExperimentARN(id)); err != nil {
		return nil, err
	}
	now := q.now()
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, st, err := q.fisFind(tx, id, now)
		if err != nil {
			return err
		}
		if !st.running(now) {
			return fisInvalid("Experiment %s is not running.", id)
		}
		st.Outcome, st.Stopped, st.Ends = "stopped", now.UnixMilli(), now.UnixMilli()
		if r.Document, err = st.document(); err != nil {
			return err
		}
		if err = updateRow(tx, r); err != nil {
			return err
		}
		if err = exactlyOne(tx.Exec("UPDATE aws_fis_experiments SET ends=? WHERE seq=?", st.Ends, r.Seq)); err != nil {
			return err
		}
		// The fault ends with the experiment: windows that have not begun are
		// removed and the open ones end now.
		if _, err = tx.Exec("DELETE FROM aws_fis_faults WHERE experiment=? AND starts>=?", r.Seq, st.Stopped); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE aws_fis_faults SET ends=? WHERE experiment=? AND ends>?", st.Stopped, r.Seq, st.Stopped); err != nil {
			return err
		}
		out = map[string]any{"experiment": st.view(r, q.e.cfg.Account, now)}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.fisProject(out)
}

// fisPageOf cuts one page out of items. The token binds the operation, the
// Region and the request's filters, and carries the offset of the next item.
func (q *request) fisPageOf(items []any, scope string) ([]any, string, error) {
	limit := int64(fisPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	var after int64
	if token, ok := q.input["nextToken"].(string); ok {
		if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok || after > int64(len(items)) {
			return nil, "", fisInvalid("The nextToken is not valid for this request.")
		}
	}
	end := min(after+limit, int64(len(items)))
	next := ""
	if end < int64(len(items)) {
		next = pageToken(q.op.Name, q.region, scope, end)
	}
	return items[after:end], next, nil
}

// fisListExperiments reads one page: the index selects the page's
// experiments by Region, template filter, retention and creation order, and
// only those rows are decoded. The token carries the sequence of the last
// experiment returned.
func fisListExperiments(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	filter, filtered := q.input["experimentTemplateId"].(string)
	limit := int64(fisPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	var after int64
	if token, ok := q.input["nextToken"].(string); ok {
		if after, ok = pageAfter(token, q.op.Name, q.region, filter); !ok {
			return nil, fisInvalid("The nextToken is not valid for this request.")
		}
	}
	query := "SELECT id FROM aws_fis_experiments WHERE region=? AND ends>? AND seq>?"
	args := []any{q.region, q.region, now.UnixMilli() - fisRetention.Milliseconds(), after}
	if filtered {
		query += " AND template=?"
		args = append(args, filter)
	}
	args = append(args, limit+1)
	rows, err := fisQueryRows(q.e.store.db, "SELECT "+columns+" FROM aws_catalog_resources WHERE service='fis' AND region=? AND kind='experiment' AND parent='' AND id IN ("+query+" ORDER BY seq LIMIT ?) ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	next := ""
	if int64(len(rows)) > limit {
		rows = rows[:limit]
		next = pageToken(q.op.Name, q.region, filter, rows[limit-1].Seq)
	}
	items := []any{}
	for _, r := range rows {
		st, err := fisLoad(r)
		if err != nil {
			return nil, err
		}
		items = append(items, st.view(r, q.e.cfg.Account, now))
	}
	out := map[string]any{"experiments": items}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fisProject(out)
}

func fisQueryRows(db querier, query string, args ...any) ([]row, error) {
	result, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	out := []row{}
	for result.Next() {
		r, err := scanRow(result)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, result.Err()
}

func fisListResolvedTargets(q *request) (map[string]any, error) {
	id := q.input["experimentId"].(string)
	if err := q.authorize(q.fisExperimentARN(id)); err != nil {
		return nil, err
	}
	_, st, err := q.fisFind(q.e.store.db, id, q.now())
	if err != nil {
		return nil, err
	}
	filter, filtered := q.input["targetName"].(string)
	items := []any{}
	for _, resolved := range st.Resolved {
		if filtered && resolved.Target != filter {
			continue
		}
		items = append(items, map[string]any{"targetName": resolved.Target, "resourceType": resolved.Type, "targetInformation": map[string]any{"arn": resolved.ARN}})
	}
	page, next, err := q.fisPageOf(items, id+"\x00"+filter)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"resolvedTargets": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fisProject(out)
}

// fisRetired reports whether a tagged FIS row is an experiment that AWS
// would have removed. A damaged experiment row stays reachable for tags.
func fisRetired(r row, now time.Time) bool {
	if r.Kind != "experiment" {
		return false
	}
	st, err := fisLoad(r)
	return err == nil && st.expired(now)
}

// fisKinesisFault answers a Kinesis data request on a stream that a running
// experiment throttles at now. It runs in the Kinesis transaction.
func (q *request) fisKinesisFault(tx *sql.Tx, stream row, now time.Time) error {
	switch q.op.Name {
	case "GetRecords", "GetShardIterator", "PutRecord", "PutRecords":
	default:
		return nil
	}
	var active bool
	if err := tx.QueryRowContext(q.ctx, "SELECT EXISTS(SELECT 1 FROM aws_fis_faults WHERE stream=? AND starts<=? AND ends>?)", stream.Seq, now.UnixMilli(), now.UnixMilli()).Scan(&active); err != nil {
		return err
	}
	if active {
		return Failure("ProvisionedThroughputExceededException", "An AWS FIS experiment is injecting ProvisionedThroughputExceededException into requests for this stream.")
	}
	return nil
}
