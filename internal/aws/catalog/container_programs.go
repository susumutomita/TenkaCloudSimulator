package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

// AWS Batch jobs, Amazon ECS tasks and Amazon EKS Pods on Fargate and AWS App
// Runner services run the command of one container in the contained interpreter.
// This file has what they share: which containers that is, one run and how it
// ended, and the log stream. When a run begins and what follows from its end is up
// to batch_worker.go, ecs_worker.go, eks_pods.go and apprunner_runs.go.
const (
	// containerRunLimit is the most that the interpreter gives one run.
	containerRunLimit = 30 * time.Second
	// containerLogLines bounds the events of one run, which leaves room in the
	// CloudWatch Logs store that the whole team shares.
	containerLogLines = 500
	containerLogBytes = pythonruntime.MaxLogBytes // where the interpreter cuts the output of a run
	// The interpreter takes at most 64 variables of 8 KiB together; the rest is
	// for the variables that a service sets.
	containerVariables     = 50
	containerVariableBytes = 7 << 10
	// containerLost is the reason of a run whose end is not known.
	containerLost = "The simulator stopped during the run or could not record its end."
)

var (
	// containerImage are the names of the official Docker image of the Python
	// release that the simulator's interpreter is.
	containerImage  = regexp.MustCompile(`^((docker\.io/)?library/|public\.ecr\.aws/docker/library/)?python:3\.12(` + regexp.QuoteMeta(strings.TrimPrefix(pythonruntime.Version, "3.12")) + `)?(-(slim|(slim-)?(bookworm|trixie)|alpine))?$`)
	containerPython = regexp.MustCompile(`^(/usr/local/bin/)?python(3(\.12)?)?$`)
)

// ContainerRunner runs the programs of containers.
type ContainerRunner interface {
	Run(context.Context, pythonruntime.Invocation) (pythonruntime.Result, error)
}

// ContainerLog is a step in the log stream of one run, taken with the execution
// role: the creation of the stream or, with Messages, the output of the run.
type ContainerLog struct {
	Region, Group, Stream, Role string
	// CreateGroup creates a log group that does not exist: ServiceLinked with
	// the service-linked role of the service, else with the execution role.
	CreateGroup, ServiceLinked bool
	// ServiceOwned is a group that the service itself creates and writes, with its
	// service-linked role and without a Role. Its Messages need no earlier step.
	ServiceOwned bool
	Messages     []string
}

// containerRefusal is why the simulator cannot run a container, or nothing.
func containerRefusal(image string, args []string) string {
	switch {
	case !containerImage.MatchString(image):
		return "The simulator has no container runtime and cannot run the image " + image + ". It runs the official image python:3.12 with its own Python " + pythonruntime.Version + "."
	case len(args) < 3 || !containerPython.MatchString(args[0]) || args[1] != "-c":
		return "The simulator cannot run the command of the container. It runs only [\"python3\", \"-c\", \"<source>\", \"<argument>\"...]."
	}
	return ""
}

// containerEnvironment is the environment that a list of name and value pairs
// gives, where a later pair replaces an earlier one.
func containerEnvironment(variables []any) (map[string]string, error) {
	all, size := map[string]string{}, 0
	for _, item := range variables {
		variable, _ := item.(map[string]any)
		name, value := dataText(variable["name"]), dataText(variable["value"])
		if name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, 0) {
			return nil, invalid("An environment variable needs a name without = and no NUL character.")
		}
		all[name] = value
	}
	for name, value := range all {
		size += len(name) + len(value)
	}
	if len(all) > containerVariables || size > containerVariableBytes {
		return nil, invalid("The simulator allows at most %d environment variables of %d bytes together.", containerVariables, containerVariableBytes)
	}
	return all, nil
}

// workEverySecond takes the steps of a worker every second, as long as there is
// another one, until ctx ends. failed introduces an error in the process log.
func workEverySecond(ctx context.Context, failed string, step func(context.Context) (bool, error)) {
	everyTick(ctx, time.Second, func() {
		for ctx.Err() == nil {
			worked, err := step(ctx)
			if err != nil {
				log.Printf("%s: %v", failed, err)
			}
			if err != nil || !worked {
				return
			}
		}
	})
}

// workWhenWoken takes the steps of a worker that a request wakes, as long as
// there is another one, until ctx ends. failed introduces an error in the
// process log, and the step is tried again after a second.
func workWhenWoken(ctx context.Context, woken <-chan struct{}, failed string, step func(context.Context) (bool, error)) {
	for ctx.Err() == nil {
		worked, err := step(ctx)
		if worked && err == nil {
			continue
		}
		var again <-chan time.Time
		if err != nil && ctx.Err() == nil {
			log.Printf("%s: %v", failed, err)
			again = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
		case <-woken:
		case <-again:
		}
	}
}

func wake(worker chan<- struct{}) {
	select {
	case worker <- struct{}{}:
	default: // It is awake already.
	}
}

// containerGuest is the run that a service has or waits for, for the request
// that stops it.
type containerGuest struct {
	arn, region, parent string
	stop                context.CancelFunc
}

// containerSlot holds the one run that a service has at a time.
type containerSlot struct {
	current atomic.Pointer[containerGuest]
}

func (s *containerSlot) stop(match func(*containerGuest) bool) {
	if guest := s.current.Load(); guest != nil && match(guest) {
		guest.stop()
	}
}

// containerEnd is how a run ended.
type containerEnd struct {
	began  bool
	exit   *int   // of the program, if it ended itself
	reason string // of the container, when the program did not end itself
	note   string // about the output, for the reason of the container
	status string // of the whole job or task
	final  bool   // another run would end the same way
}

// describe is the reason of the container in at most limit characters.
func (e containerEnd) describe(limit int) string {
	reason := []rune(strings.TrimSpace(e.reason + " " + e.note))
	return string(reason[:min(len(reason), limit)])
}

var errContainerWithdrawn = errors.New("the job or task was stopped or deleted before its run began")

// containerNotStarted is why the container of a run could not start.
type containerNotStarted struct{ reason string }

func (f *containerNotStarted) Error() string { return f.reason }

// runContainer runs the command of a container for the job or task owner, whose
// begin records that the run starts. A run takes turns with the other
// background runs of the process, and no transaction is open while it lasts.
// When ctx ended before the run began, it can be tried again.
func (e *Engine) runContainer(ctx context.Context, slot *containerSlot, owner row, args []string, environment map[string]string, begin func(context.Context) error) (string, containerEnd) {
	guest, stop := context.WithCancel(ctx)
	defer stop()
	slot.current.Store(&containerGuest{owner.ARN, owner.Region, owner.Parent, stop})
	defer slot.current.Store(nil)
	began := false
	output, err := e.runProgram(guest, args, environment, func() error {
		refused := begin(guest)
		began = refused == nil
		return refused
	})
	return output, containerOutcome(guest, began, err)
}

// containerSource is the program of a command that containerRefusal accepts.
func containerSource(args []string) pythonruntime.Program {
	return pythonruntime.Program{Source: args[2], Argv: append([]string{"-c"}, args[3:]...)}
}

func (e *Engine) runProgram(ctx context.Context, args []string, environment map[string]string, begin func() error) (string, error) {
	interpreter, err := e.cfg.ContainerPython(ctx)
	if err != nil {
		return "", err
	}
	in, err := containerSource(args).Invocation()
	if err != nil {
		return "", err
	}
	in.Environment, in.Timeout, in.Background, in.Begin = environment, containerRunLimit, true, begin
	result, err := interpreter.Run(ctx, in)
	return result.Logs, err
}

// containerOutcome is how a run ended, given its error.
func containerOutcome(guest context.Context, began bool, err error) containerEnd {
	if status, exited := pythonruntime.ExitCode(err); exited && began {
		status &= 0xff
		return containerEnd{began: true, exit: &status, status: "Essential container in task exited"}
	}
	var refused *containerNotStarted
	if errors.As(err, &refused) {
		return containerEnd{reason: "ResourceInitializationError: " + refused.reason, status: "Task failed to start"}
	}
	end := containerEnd{began: began, reason: "The sandbox stopped the program, which has at most 256 KiB of output."}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		end.reason, end.final = fmt.Sprintf("The program ran over the limit of the simulator, %s.", containerRunLimit), true
	case guest.Err() != nil || errors.Is(err, errContainerWithdrawn):
		end.reason = "The program was stopped by a request or with the simulator."
	case !began:
		log.Printf("The interpreter for a container could not start: %v", err)
		end.reason, end.final = "The simulator could not start its interpreter for the container.", true
	}
	end.status = end.reason
	return end
}

// containerLog takes a step in a log stream and returns why it was refused.
func (e *Engine) containerLog(ctx context.Context, tx *sql.Tx, to ContainerLog) (string, error) {
	return attemptDelivery(ctx, tx, func() error { return e.cfg.ContainerLog(ctx, tx, to) })
}

// keepOutput puts the output of a run in its log stream, one event for each
// line, and notes output that is not there. Whoever ran it cut it at limit bytes.
func (e *Engine) keepOutput(ctx context.Context, tx *sql.Tx, to ContainerLog, output string, limit int, end *containerEnd) error {
	lines := slices.DeleteFunc(strings.Split(strings.ToValidUTF8(output, "\uFFFD"), "\n"), func(line string) bool { return line == "" })
	if len(lines) == 0 {
		return nil
	}
	if len(output) >= limit || len(lines) > containerLogLines {
		lines, end.note = lines[:min(len(lines), containerLogLines)], fmt.Sprintf("The log stream has at most the first %d bytes and %d lines.", limit, containerLogLines)
	}
	to.Messages = lines
	refused, err := e.containerLog(ctx, tx, to)
	if refused != "" {
		end.note = "The output was not stored: " + refused
	}
	return err
}

// changeStored changes the row of a job or task for its worker, in its own
// transaction. It leaves the aggregate budget to the requests that add rows:
// work must be able to end when the catalog is full. A row that no longer
// exists answers errContainerWithdrawn.
func (e *Engine) changeStored(ctx context.Context, service, arn string, change func(*sql.Tx, *row) error) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	found, err := findARN(tx, service, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return errContainerWithdrawn
	}
	if err != nil {
		return err
	}
	if err := change(tx, &found); err != nil {
		return err
	}
	if err := updateUnchecked(tx, found); err != nil {
		return err
	}
	return tx.Commit()
}

// readableRows reads the rows that a condition selects, oldest first. A row that
// cannot be read is logged and left out, so it stops no other job or task.
func readableRows(q querier, where string, args ...any) ([]row, error) {
	rows, err := q.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE "+where+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			log.Printf("The catalog leaves out a stored job or task: %v", err)
			continue
		}
		found = append(found, r)
	}
	return found, rows.Err()
}
