package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Builds that run their commands in a container. The catalog admits a build,
// keeps its phases and decides what runs next. A BuildHost, supplied by the
// provider, owns the container and every AWS request of the build.

// Simulator limits, not AWS quotas: the container builds that work at once, the
// containers with those of builds that wait for a build they started, and the
// builds that can wait for their turn.
const (
	cbMaxWorking    = 8
	cbMaxContainers = 4 * cbMaxWorking
	cbMaxQueued     = 5 * cbMaxWorking
)

// cbMaxQueuedMinutes is the longest queuedTimeoutInMinutes, from the model.
const cbMaxQueuedMinutes = 480

const (
	cbSourceDir = "/codebuild/output/src/src"
	// cbStateFile holds the environment, the options and the working directory
	// that a command leaves for a shell that starts after it.
	cbStateFile = "/codebuild/output/tmp/env.sh"
	// cbTrapFile holds the EXIT trap of the build, and cbTrapsFile the answer
	// of the shell to the question which traps it has.
	cbTrapFile  = "/codebuild/output/tmp/trap.sh"
	cbTrapsFile = "/codebuild/output/tmp/traps.sh"
)

// BuildOrder names one admitted container build.
type BuildOrder struct {
	Region, Role, Project, ID, ARN string
	// Image is the project's CodeBuild image name.
	Image string
	// LogGroup is empty when the build has no CloudWatch Logs.
	LogGroup, LogStream string
	// Privileged is set for a project in privileged mode if the operator
	// allows it.
	Privileged bool
}

// BuildWatcher is a BuildHost that tells the operator how far its build is.
type BuildWatcher interface {
	Reached(phase string)
	// Ended gets the status of the build and the message of the first phase
	// that did not succeed.
	Ended(status, message string)
}

// BuildConnector is a BuildHost that can say if the service role of its build
// allows an action on a resource.
type BuildConnector interface {
	Allows(ctx context.Context, action, resource string) error
}

// BuildFile is a file or a directory for the build container.
type BuildFile struct {
	Path      string
	Mode      int64
	Directory bool
	Data      []byte
	// Link is the target of a symbolic link, which only a clone of a
	// repository has.
	Link string
}

// BuildFailure fails a build phase with a documented status code.
type BuildFailure struct{ Code, Message string }

func (f *BuildFailure) Error() string { return f.Code + ": " + f.Message }

// BuildHost gives one build its container and its service role. All requests
// to AWS services are made as that role.
type BuildHost interface {
	// Open starts the container and the log. It returns the environment that
	// AWS clients in the container need.
	Open(context.Context) (map[string]string, error)
	Log(line string)
	// Hide keeps a value out of the log.
	Hide(value string)
	Object(ctx context.Context, bucket, key string) ([]byte, error)
	Store(ctx context.Context, bucket, key string, data []byte, metadata map[string]string) error
	Parameter(ctx context.Context, name string) (string, error)
	Secret(ctx context.Context, id, stage, version string) (string, error)
	Place(context.Context, []BuildFile) error
	// Run runs a script with a shell of the container and returns its exit
	// status. An environment is added to that of the image, and without one a
	// shell starts empty. A script with a writer has a shell of its own. The
	// others share one, and their output goes to the log. An environment starts
	// a new shared shell, and so does the first script after one that ended it.
	Run(ctx context.Context, shell, script string, env map[string]string, output io.Writer) (int, error)
	// Files streams a directory of the container as a TAR archive whose names
	// are relative to it.
	Files(ctx context.Context, dir string) (io.ReadCloser, error)
	Close()
}

var (
	errBuildStopped  = errors.New("the build was stopped")
	errBuildTimeout  = errors.New("the build timed out")
	errBuildShutdown = errors.New("the simulator stops")
)

// BuildContainers runs admitted builds until Close.
type BuildContainers struct {
	// Privileged lets a project use its privileged mode. Set it before the
	// first build.
	Privileged bool

	images map[string]bool
	host   func(BuildOrder) BuildHost
	mu     sync.Mutex
	closed bool
	// active holds every admitted build until its container is gone, and queue
	// those of them that wait for their turn, in the order of admission.
	active map[string]*cbSlot
	queue  []*cbSlot
	work   sync.WaitGroup
}

type cbSlot struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	// parent is the build that started this one, if any, and children counts
	// the running builds that this one started.
	parent   *cbSlot
	children int
	running  bool
	turn     chan struct{} // closed when the build begins to run
}

// CodeBuildSession begins the name of the role session of a build. The UUID of
// the build follows.
const CodeBuildSession = "AWSCodeBuild-"

type roleSessionKey struct{}

// WithRoleSession names the role session that a request was signed with.
func WithRoleSession(ctx context.Context, session string) context.Context {
	return context.WithValue(ctx, roleSessionKey{}, session)
}

// RoleSession is the name that WithRoleSession gave, or empty.
func RoleSession(ctx context.Context) string {
	session, _ := ctx.Value(roleSessionKey{}).(string)
	return session
}

// BuildImageOption returns the name in options that covers a CodeBuild image.
// A name with an asterisk at its end covers every image with that beginning. The
// exact name wins, and then the longest.
func BuildImageOption(options iter.Seq[string], image string) (name string, ok bool) {
	for option := range options {
		beginning, open := strings.CutSuffix(option, "*")
		if option == image {
			return option, true
		}
		if open && strings.HasPrefix(image, beginning) && len(option) > len(name) {
			name, ok = option, true
		}
	}
	return name, ok
}

func NewBuildContainers(images []string, host func(BuildOrder) BuildHost) *BuildContainers {
	c := &BuildContainers{images: map[string]bool{}, host: host, active: map[string]*cbSlot{}}
	for _, image := range images {
		c.images[image] = true
	}
	return c
}

// reserve admits a build before its row is visible, so that StopBuild always
// finds it, and reports whether the build has to wait for its turn. The limits
// count the builds of all Regions, and a stopped build counts until its
// container is gone. launch or release must follow.
func (c *BuildContainers) reserve(ctx context.Context, id string) (queued bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false, errBuildShutdown
	}
	slot := &cbSlot{turn: make(chan struct{})}
	if uuid, ok := strings.CutPrefix(RoleSession(ctx), CodeBuildSession); ok && uuid != "" {
		for name, parent := range c.active {
			if strings.HasSuffix(name, ":"+uuid) {
				slot.parent = parent
			}
		}
	}
	c.queue = append(c.queue, slot)
	c.advance()
	if len(c.queue) > cbMaxQueued {
		c.queue = c.queue[:cbMaxQueued]
		return false, &fault{kind: "limit", code: "AccountLimitExceededException", message: "The simulator runs at most " + strconv.Itoa(cbMaxWorking) + " container builds at once and lets " + strconv.Itoa(cbMaxQueued) + " more wait."}
	}
	slot.ctx, slot.cancel = context.WithCancelCause(context.Background())
	c.active[id] = slot
	c.work.Add(1)
	return !slot.running, nil
}

// advance starts the builds of the queue whose turn it is. A build that started
// others can wait for them, so it does not count as working while one of them
// runs, and its first one takes its place at once. Otherwise builds that fill
// the limit and wait for builds in the queue would never end.
func (c *BuildContainers) advance() {
	containers, working := 0, 0
	for _, slot := range c.active {
		if slot.running {
			containers++
			if slot.children == 0 {
				working++
			}
		}
	}
	var waiting []*cbSlot
	for _, slot := range c.queue {
		more := 1
		if parent := slot.parent; parent != nil && parent.running && parent.children == 0 {
			more = 0
		}
		if containers == cbMaxContainers || working+more > cbMaxWorking {
			waiting = append(waiting, slot)
			continue
		}
		containers, working = containers+1, working+more
		if slot.parent != nil {
			slot.parent.children++
		}
		slot.running = true
		close(slot.turn)
	}
	c.queue = waiting
}

func (c *BuildContainers) release(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	slot, reserved := c.active[id]
	if !reserved {
		return
	}
	slot.cancel(nil)
	delete(c.active, id)
	c.queue = slices.DeleteFunc(c.queue, func(waiting *cbSlot) bool { return waiting == slot })
	if slot.running && slot.parent != nil {
		slot.parent.children--
	}
	slot.running = false
	// The builds that it leaves behind belong to the build that started it.
	// Otherwise that one would count again while they still have its place.
	for _, child := range c.active {
		if child.parent == slot {
			child.parent = slot.parent
			if child.running && child.parent != nil {
				child.parent.children++
			}
		}
	}
	c.advance()
	c.work.Done()
}

// launch runs a reserved build, which waits for its turn itself. One that was
// stopped since then ends at once.
func (c *BuildContainers) launch(id string, run func(ctx context.Context, turn <-chan struct{})) {
	c.mu.Lock()
	slot := c.active[id]
	c.mu.Unlock()
	go func() {
		defer c.release(id)
		run(slot.ctx, slot.turn)
	}()
}

func (c *BuildContainers) stop(id string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if slot, running := c.active[id]; running {
		slot.cancel(errBuildStopped)
	}
}

// Close ends every build and waits until its container is gone.
func (c *BuildContainers) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	for _, slot := range c.active {
		slot.cancel(errBuildShutdown)
	}
	c.mu.Unlock()
	c.work.Wait()
}

// cbRun is the stored course of a container build. Its status is empty while
// the build runs, and the end of the row is then the timeout of the build, or of
// its wait in the queue.
type cbRun struct {
	Status    string         `json:"status,omitempty"`
	Phases    []cbRunPhase   `json:"phases"`
	Exported  []any          `json:"exported,omitempty"`
	Artifacts map[string]any `json:"artifacts,omitempty"`
}

type cbRunPhase struct {
	Kind    string `json:"kind"`
	Status  string `json:"status"`
	Start   int64  `json:"start"`
	End     int64  `json:"end,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// latest is the latest possible end of a build. Its timeout begins when it
// leaves the queue.
func (run *cbRun) latest(start, timeout int64) int64 {
	for _, phase := range run.Phases {
		if phase.Kind == "QUEUED" && phase.Status == "IN_PROGRESS" {
			return start + cbMaxQueuedMinutes*60000
		} else if phase.Kind == "QUEUED" {
			start = max(start, phase.End)
		}
	}
	return start + timeout*60000
}

// view reads the build at now. A build that reached its timeout is over even
// before its container reports the end.
func (run *cbRun) view(end, stop, now int64) cbView {
	view := cbView{status: "IN_PROGRESS"}
	final := run.Status
	switch {
	case stop >= 0:
		final, end = "STOPPED", stop
	case final == "" && now >= end:
		final = "TIMED_OUT"
	}
	for _, phase := range run.Phases {
		view.current = phase.Kind
		if phase.Status == "IN_PROGRESS" && final != "" {
			phase.Status, phase.End = final, max(end, phase.Start)
		}
		view.phases = append(view.phases, cbPhaseView{kind: phase.Kind, status: phase.Status, start: phase.Start, end: phase.End, code: phase.Code, message: phase.Message})
	}
	if final != "" {
		view.status, view.complete, view.end, view.current = final, true, end, "COMPLETED"
	}
	return view
}

// cbAbandon ends the container builds of an earlier process. Their containers
// ended with that process, so no result can follow.
func cbAbandon(db *sql.DB, now int64) error {
	rows, err := db.Query("SELECT region, id, plan FROM aws_codebuild_builds WHERE substr(plan,1,1)='{' AND stop_ms IS NULL AND end_ms>?", now)
	if err != nil {
		return err
	}
	defer rows.Close()
	type open struct{ region, id, plan string }
	var builds []open
	for rows.Next() {
		var b open
		if err := rows.Scan(&b.region, &b.id, &b.plan); err != nil {
			return err
		}
		builds = append(builds, b)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, b := range builds {
		var run cbRun
		// A damaged row stays as it is, and reading that build reports it.
		if json.Unmarshal([]byte(b.plan), &run) != nil || run.Status != "" {
			continue
		}
		run.Status = "FAULT"
		plan, err := json.Marshal(run)
		if err != nil {
			return err
		}
		if _, err := db.Exec("UPDATE aws_codebuild_builds SET plan=?, end_ms=? WHERE region=? AND id=?", string(plan), now, b.region, b.id); err != nil {
			return err
		}
	}
	return nil
}

// cbVariable is a project or request variable that the build may have to resolve.
type cbVariable struct{ name, value, kind string }

type cbContainerJob struct {
	image      string
	privileged bool
	bucket     string
	key        string
	buildspec  string
	spec       *cbBuildspec
	variables  []cbVariable
	artifacts  map[string]any
	notices    []string
	pipeline   *cbPipeline // of a build that is an action of a pipeline
}

// cbPipeline is what an action of a pipeline sets for its build. Its artifacts
// replace the source and the artifacts of the project.
type cbPipeline struct {
	name        string
	bucket, key string // of the input artifact
	output      string // the key of the output artifact in the bucket, or empty
	revision    string // of the source in the input artifact, or empty
}

// cbContainerBuild checks that a container can run a build of the project and
// returns its settings. A member that would have no effect is refused.
func cbContainerBuild(project, input map[string]any, pipeline *cbPipeline, containers *BuildContainers) (*cbSettings, error) {
	refuse := func(member, reason string) (*cbSettings, error) {
		return nil, cbInvalid("The simulator cannot run a build of this project: %s %s.", member, reason)
	}
	if member := cbUnservedMember(project); member != "" {
		return refuse(member, "is set, and a container build does not support it")
	}
	environment, _ := project["environment"].(map[string]any)
	if kind := dataText(environment["type"]); kind != "LINUX_CONTAINER" && kind != "ARM_CONTAINER" {
		return refuse("environment.type", "must be LINUX_CONTAINER or ARM_CONTAINER")
	}
	for _, member := range slices.Sorted(maps.Keys(environment)) {
		if !slices.Contains(cbEnvironmentMembers, member) && cbFilled(environment[member]) {
			return refuse("environment."+member, "is set, and a container build does not support it")
		}
	}
	job := &cbContainerJob{image: dataText(environment["image"]), pipeline: pipeline}
	job.privileged = environment["privilegedMode"] == true && containers.Privileged
	// A build must work without its cache, as the first one of a project does.
	if cache, _ := project["cache"].(map[string]any); cache != nil && dataText(cache["type"]) != "NO_CACHE" {
		job.notices = append(job.notices, "cache has no effect: the simulator restores and saves nothing, so every build starts without a cache")
	}
	if environment["privilegedMode"] == true && !job.privileged {
		job.notices = append(job.notices, "privilegedMode has no effect: the simulator was started without --build-privileged")
	}
	if _, ok := BuildImageOption(maps.Keys(containers.images), job.image); !ok {
		return refuse("environment.image", strconv.Quote(job.image)+" has no local image; start the simulator with --build-image "+job.image+"=<local image>")
	}
	for _, raw := range []any{environment["environmentVariables"], input["environmentVariablesOverride"]} {
		variables, _ := raw.([]any)
		for _, item := range variables {
			v, _ := item.(map[string]any)
			variable := cbVariable{dataText(v["name"]), dataText(v["value"]), dataText(v["type"])}
			if !cbEnvName.MatchString(variable.name) || strings.ContainsRune(variable.value, 0) {
				return refuse("environmentVariables", "holds an invalid name or value")
			}
			job.variables = append(job.variables, variable)
		}
	}
	source, _ := project["source"].(map[string]any)
	artifacts, _ := project["artifacts"].(map[string]any)
	if pipeline != nil {
		source = map[string]any{"type": "CODEPIPELINE", "buildspec": dataText(source["buildspec"])}
		artifacts = map[string]any{"type": "CODEPIPELINE"}
	}
	for _, member := range slices.Sorted(maps.Keys(source)) {
		if !slices.Contains([]string{"type", "location", "buildspec"}, member) && cbFilled(source[member]) && source[member] != false {
			return refuse("source."+member, "is not supported by a container build")
		}
	}
	job.buildspec = dataText(source["buildspec"])
	if override := dataText(input["buildspecOverride"]); override != "" {
		job.buildspec = override
	}
	switch dataText(source["type"]) {
	case "NO_SOURCE":
		var err error
		if job.spec, err = cbContainerSpec(job.buildspec); err != nil {
			return refuse("the buildspec", "is outside what the simulator runs: "+err.Error())
		}
	case "S3":
		if !cbSourceLocation(dataText(source["location"])) {
			return refuse("source.location", "must name a supported bucket/object key")
		}
		job.bucket, job.key, _ = strings.Cut(dataText(source["location"]), "/")
	case "CODEPIPELINE":
		if pipeline == nil {
			return refuse("source.type", "is CODEPIPELINE, so only an action of a pipeline can start the build")
		}
		job.bucket, job.key = pipeline.bucket, pipeline.key
	default:
		return refuse("source.type", "must be NO_SOURCE or S3, or CODEPIPELINE for an action of a pipeline")
	}
	switch dataText(artifacts["type"]) {
	case "NO_ARTIFACTS":
	case "S3":
		if !cbSourceLocation(dataText(artifacts["location"]) + "/object") {
			return refuse("artifacts.location", "must name a bucket")
		}
		job.artifacts = artifacts
	case "CODEPIPELINE":
		if pipeline == nil {
			return refuse("artifacts.type", "is CODEPIPELINE, so only an action of a pipeline can start the build")
		}
	default:
		return refuse("artifacts.type", "must be NO_ARTIFACTS or S3, or CODEPIPELINE for an action of a pipeline")
	}
	logs, _ := project["logsConfig"].(map[string]any)
	if override, sent := input["logsConfigOverride"].(map[string]any); sent {
		logs = override
	}
	if s3, set := logs["s3Logs"].(map[string]any); set && dataText(s3["status"]) != "DISABLED" {
		return refuse("logsConfig.s3Logs.status", "must be DISABLED")
	}
	settings := &cbSettings{container: job}
	if member, reason := settings.limits(project, input); member != "" {
		return refuse(member, reason)
	}
	built := map[string]any{}
	for member, value := range source {
		built[member] = value
	}
	built["buildspec"] = job.buildspec
	settings.snapshot = map[string]any{"source": built, "environment": environment}
	if logs != nil {
		settings.snapshot["logs"] = logs
	}
	if pipeline != nil {
		settings.snapshot["initiator"] = pipeline.initiator()
		if pipeline.revision != "" {
			settings.snapshot["resolvedSourceVersion"] = pipeline.revision
		}
	}
	settings.keep(project)
	return settings, nil
}

// cbContainerLogs is the LogsLocation of a build: the documented default
// group and stream, or the configured group and a stream below its prefix.
func cbContainerLogs(logs map[string]any, name, uuid string) map[string]any {
	out := map[string]any{}
	for member, value := range logs {
		out[member] = value
	}
	cloudWatch, _ := logs["cloudWatchLogs"].(map[string]any)
	if dataText(cloudWatch["status"]) == "DISABLED" {
		return out
	}
	group, stream := dataText(cloudWatch["groupName"]), uuid
	if group == "" {
		group = "/aws/codebuild/" + name
	}
	if prefix := dataText(cloudWatch["streamName"]); prefix != "" {
		stream = prefix + "/" + uuid
	}
	out["groupName"], out["streamName"] = group, stream
	if cloudWatch == nil {
		out["cloudWatchLogs"] = map[string]any{"status": "ENABLED"}
	}
	return out
}

func (p *cbPipeline) initiator() string { return "codepipeline/" + p.name }

// cbLaunch runs the container build of a committed admission.
func (q *request) cbLaunch(admission *cbAdmission) {
	b, job := admission.build, admission.container
	logs, _ := b.snapshot["logs"].(map[string]any)
	containers := q.e.cfg.BuildContainers
	// The caller still reads the phases of b while the build goes on.
	run := &cbContainerRun{q: &request{e: q.e, region: q.region, ctx: context.Background()}, job: job, id: b.id, end: b.end, state: cbRun{Phases: slices.Clone(b.run.Phases)},
		number: b.number, project: b.project, arn: q.cbBuildARN(b.id), projectARN: q.cbProjectARN(b.project),
		host: containers.host(BuildOrder{Region: q.region, Role: dataText(b.snapshot["serviceRole"]), Project: b.project, ID: b.id, ARN: q.cbBuildARN(b.id),
			Image: job.image, LogGroup: dataText(logs["groupName"]), LogStream: dataText(logs["streamName"]), Privileged: job.privileged}),
		start: b.start, timeout: b.timeout * 60000, encryptionKey: dataText(b.snapshot["encryptionKey"]), logStream: dataText(logs["streamName"])}
	containers.launch(b.id, func(ctx context.Context, turn <-chan struct{}) {
		run.main(ctx, turn)
		if admission.done != nil {
			admission.done()
		}
	})
}
