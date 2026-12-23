package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A task of a Python container runs in the contained interpreter. Its document
// says in _status what is left to do: PROVISIONING when RunTask accepted it,
// PENDING when the worker below found it, RUNNING while its program runs. The
// end replaces _status by _stopMS and _stopCode. A task that the simulator
// cannot run never has _status; it fails by the clock (see ecsTaskStop).
const (
	// ecsUnfinished selects the tasks that the worker has to finish.
	ecsUnfinished = `CASE WHEN json_valid(document) AND json_valid(tags) THEN json_extract(document,'$._status') IS NOT NULL ELSE 0 END`
	// ecsRunBytes and ecsReasonMax leave room in the row of a task for its
	// reasons, so that its end can always be stored. A container reason has at
	// most 1024 characters as documented.
	ecsRunBytes  = 40 << 10
	ecsReasonMax = 1024
)

// ecsProgram is what the simulator runs of a task.
type ecsProgram struct {
	args        []string
	environment map[string]string
	log         *ContainerLog // nil without a log configuration
}

// ecsUnread names a member that is given and not among those that are read.
func ecsUnread(fields map[string]any, read ...string) string {
	for _, member := range slices.Sorted(maps.Keys(fields)) {
		if slices.Contains(read, member) {
			continue
		}
		switch value := fields[member].(type) {
		case nil:
		case bool:
			if value {
				return member
			}
		case string:
			if value != "" {
				return member
			}
		case []any:
			if len(value) != 0 {
				return member
			}
		case map[string]any:
			if len(value) != 0 {
				return member
			}
		default:
			return member
		}
	}
	return ""
}

// ecsTaskProgram reads the program of a task from its task definition and its
// overrides, or says why the simulator cannot run the task.
func ecsTaskProgram(account string, definition, task row) (p ecsProgram, refusal string) {
	containers := refItems(definition.Document, "containerDefinitions[]")
	if len(containers) != 1 {
		return p, "The simulator runs only a task of one container."
	}
	container, _ := containers[0].(map[string]any)
	overrides, _ := task.Document["overrides"].(map[string]any)
	replaced := refItems(overrides, "containerOverrides[]") // all of the one container
	command, variables := refValues(container, "command[]"), refItems(container, "environment[]")
	for _, item := range replaced {
		override, _ := item.(map[string]any)
		if given := refValues(override, "command[]"); len(given) != 0 {
			command = given
		}
		variables = append(variables, refItems(override, "environment[]")...)
	}
	p.args = append(refValues(container, "entryPoint[]"), command...)
	if refusal = containerRefusal(dataText(container["image"]), p.args); refusal != "" {
		return p, refusal
	}
	if container["essential"] == false {
		return p, "The task definition has no essential container."
	}
	unread := func(what string, fields map[string]any, read ...string) {
		if member := ecsUnread(fields, read...); member != "" && refusal == "" {
			refusal = "The simulator does not support " + member + " of " + what + "."
		}
	}
	unread("the container definition", container, "name", "image", "essential", "entryPoint", "command", "environment", "cpu", "memory", "memoryReservation", "logConfiguration")
	unread("the task definition", definition.Document, "taskDefinitionArn", "family", "revision", "status", "registeredAt", "registeredBy", "deregisteredAt", "compatibilities",
		"requiresAttributes", "requiresCompatibilities", "networkMode", "cpu", "memory", "containerDefinitions", "executionRoleArn", "runtimePlatform")
	unread("the task overrides", overrides, "containerOverrides", "cpu", "memory", "executionRoleArn")
	for _, item := range replaced {
		override, _ := item.(map[string]any)
		unread("the container overrides", override, "name", "command", "environment", "cpu", "memory", "memoryReservation")
	}
	if refusal != "" {
		return p, refusal
	}
	if system := dataText(lookupPath(definition.Document, "runtimePlatform.operatingSystemFamily")); system != "" && system != "LINUX" {
		return p, "The simulator runs only containers of the operating system family LINUX."
	}
	cpu, cpuGiven := fargateUnits(dataText(task.Document["cpu"]), "vcpu")
	memory, memoryGiven := fargateUnits(dataText(task.Document["memory"]), "gb")
	if !cpuGiven || !memoryGiven || !fargateSize(cpu, memory) {
		return p, "The cpu and memory of the task are not a supported combination for Fargate."
	}
	var err error
	if p.environment, err = containerEnvironment(variables); err != nil {
		return p, err.Error()
	}
	if configuration, given := container["logConfiguration"].(map[string]any); given {
		role := dataText(overrides["executionRoleArn"])
		if role == "" {
			role = dataText(definition.Document["executionRoleArn"])
		}
		p.log, refusal = ecsTaskLog(configuration, task.Region, ecsRoleARN(account, role), dataText(container["name"])+"/"+task.ID)
	}
	return p, refusal
}

// ecsTaskLog reads the log configuration of a container. stream is the name of
// the log stream after its prefix, <container name>/<task ID> as documented.
func ecsTaskLog(configuration map[string]any, region, role, stream string) (*ContainerLog, string) {
	options, _ := configuration["options"].(map[string]any)
	if configuration["logDriver"] != "awslogs" {
		return nil, "The simulator supports only the log driver awslogs."
	}
	if member := ecsUnread(configuration, "logDriver", "options"); member != "" {
		return nil, "The simulator does not support " + member + " of the log configuration."
	}
	// The mode and the buffer decide what a running program waits for. Here the
	// output is written after the program ended.
	if option := ecsUnread(options, "awslogs-group", "awslogs-region", "awslogs-stream-prefix", "awslogs-create-group", "mode", "max-buffer-size"); option != "" {
		return nil, "The simulator does not support the log option " + option + "."
	}
	for _, option := range []string{"awslogs-group", "awslogs-region", "awslogs-stream-prefix"} {
		if dataText(options[option]) == "" {
			return nil, "The log driver awslogs needs the option " + option + " on Fargate."
		}
	}
	create := false
	if text := dataText(options["awslogs-create-group"]); text != "" {
		var err error
		if create, err = strconv.ParseBool(text); err != nil {
			return nil, "The log option awslogs-create-group must be true or false."
		}
	}
	switch {
	case options["awslogs-region"] != region:
		return nil, "The simulator writes the output of a task only to a log group in the Region of the task."
	case options["awslogs-group"] == batchLogGroup && strings.Contains("/"+stream, "/default/"):
		// Only the newest streams with such a name are kept (Config.ContainerLog).
		return nil, "The simulator keeps the log streams of containers named default in " + batchLogGroup + " for AWS Batch."
	case role == "":
		return nil, "The log driver awslogs needs an execution role on Fargate."
	}
	return &ContainerLog{Region: region, Group: dataText(options["awslogs-group"]), Stream: dataText(options["awslogs-stream-prefix"]) + "/" + stream, Role: role, CreateGroup: create}, ""
}

// ecsAccept decides what happens to a new task: the worker runs it, or it fails
// to start when its provisioning ends.
func ecsAccept(account string, definition, task row, now int64) error {
	_, refusal := ecsTaskProgram(account, definition, task)
	document, _, err := encodeRow(task)
	if err != nil {
		return err
	}
	if refusal == "" && len(document) > ecsRunBytes {
		refusal = fmt.Sprintf("The simulator runs only a task whose description has at most %d bytes.", ecsRunBytes)
	}
	if refusal == "" {
		task.Document["_status"] = "PROVISIONING"
		return nil
	}
	task.Document["_failMS"], task.Document["_failReason"] = now+ecsStartWindowMS, containerEnd{reason: refusal}.describe(ecsReasonMax)
	return nil
}

func ecsEnter(document map[string]any, status string) {
	document["_status"], document["_changes"] = status, ecsInt(document, "_changes")+1
}

// ecsStop records that a task stopped.
func ecsStop(document map[string]any, now int64, code string) {
	delete(document, "_status")
	document["_stopMS"], document["_stopCode"], document["_changes"] = now, code, ecsInt(document, "_changes")+1
}

// ecsFinish records the end of a run. StopTask stopped the task when it asked
// for the end, whatever the program did then.
func ecsFinish(document map[string]any, now int64, end containerEnd) {
	code, reason := "EssentialContainerExited", end.status
	if !end.began {
		code, reason = "TaskFailedToStart", end.reason
	}
	if end.exit != nil {
		document["_exitCode"] = *end.exit
	}
	if text := end.describe(ecsReasonMax); text != "" {
		document["_containerReason"] = text
	}
	if ecsInt(document, "_stoppingMS") != 0 {
		code = "UserInitiated"
	} else {
		document["_stopReason"] = containerEnd{reason: reason}.describe(ecsReasonMax)
	}
	ecsStop(document, now, code)
}

// RunECSTasks runs the tasks that RunTask accepted, the oldest first and one at
// a time, until ctx ends. RunTask wakes it, so nothing is read while no task
// waits.
func (e *Engine) RunECSTasks(ctx context.Context) {
	if e == nil || e.cfg.ContainerPython == nil {
		return
	}
	// Report the stored tasks that cannot be read once; the worker leaves them out.
	if _, err := readableRows(e.store.db, "service='ecs' AND kind='task'"); err != nil {
		log.Printf("Amazon ECS could not read its stored tasks: %v", err)
	}
	for ctx.Err() == nil {
		worked, err := e.runECSTask(ctx)
		if worked && err == nil {
			continue
		}
		var again <-chan time.Time
		if err != nil && ctx.Err() == nil {
			log.Printf("Amazon ECS could not run its next task: %v", err)
			again = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
		case <-e.ecsWake:
		case <-again:
		}
	}
}

func (e *Engine) wakeECSTasks() {
	select {
	case e.ecsWake <- struct{}{}:
	default: // It is awake already.
	}
}

// runECSTask runs the next task and reports whether there may be another.
func (e *Engine) runECSTask(ctx context.Context) (bool, error) {
	task, program, err := e.takeECSTask(ctx)
	if err != nil || task == nil {
		return false, err
	}
	output, end := e.runContainer(ctx, &e.ecsGuest, *task, program.args, program.environment, func(ctx context.Context) error { return e.beginECSTask(ctx, task.ARN, program.log) })
	if !end.began && ctx.Err() != nil {
		return false, nil // The next start of the simulator takes the task again.
	}
	// The end of a run is recorded even while the simulator is stopping.
	ctx = context.WithoutCancel(ctx)
	err = e.changeStored(ctx, "ecs", task.ARN, func(tx *sql.Tx, stored *row) error {
		if stored.Document["_status"] == nil {
			return nil // StopTask ended the task while it waited.
		}
		if end.began && program.log != nil {
			if err := e.keepOutput(ctx, tx, *program.log, output, &end); err != nil {
				return err
			}
		}
		ecsFinish(stored.Document, e.cfg.Now().UnixMilli(), end)
		return nil
	})
	if errors.Is(err, errContainerWithdrawn) {
		err = nil // The stopped task was deleted.
	}
	return true, err
}

// takeECSTask makes every waiting task PENDING, ends the run that a stop of the
// simulator interrupted, and returns the task that waited longest.
func (e *Engine) takeECSTask(ctx context.Context) (next *row, program ecsProgram, err error) {
	const lost = "The simulator stopped during the run or could not record its end."
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, program, err
	}
	defer tx.Rollback()
	tasks, err := readableRows(tx, "service='ecs' AND kind='task' AND "+ecsUnfinished)
	if err != nil {
		return nil, program, err
	}
	now := e.cfg.Now().UnixMilli()
	for i := range tasks {
		task := &tasks[i]
		changes := ecsInt(task.Document, "_changes")
		switch task.Document["_status"] {
		case "RUNNING":
			// The worker comes here only between two runs.
			ecsFinish(task.Document, now, containerEnd{began: true, reason: lost, status: lost})
		case "PENDING":
		default:
			ecsEnter(task.Document, "PENDING")
		}
		if next == nil && task.Document["_status"] == "PENDING" {
			refusal := "The task definition of the task cannot be read."
			if definition, err := findARN(tx, "ecs", dataText(task.Document["taskDefinitionArn"])); err == nil {
				program, refusal = ecsTaskProgram(e.cfg.Account, definition, *task)
			}
			if refusal == "" {
				next = task
			} else {
				ecsFinish(task.Document, now, containerEnd{reason: refusal})
			}
		}
		if ecsInt(task.Document, "_changes") != changes {
			if err := updateUnchecked(tx, *task); err != nil {
				return nil, program, err
			}
		}
	}
	return next, program, tx.Commit()
}

// beginECSTask records that the interpreter starts a task. Its log stream is
// created first, because without one the container does not start on Fargate.
func (e *Engine) beginECSTask(ctx context.Context, arn string, to *ContainerLog) error {
	return e.changeStored(ctx, "ecs", arn, func(tx *sql.Tx, stored *row) error {
		if stored.Document["_status"] != "PENDING" {
			return errContainerWithdrawn
		}
		if to != nil {
			refused := "CloudWatch Logs is not served by this simulator."
			if e.cfg.ContainerLog != nil {
				var err error
				if refused, err = e.containerLog(ctx, tx, *to); err != nil {
					return err
				}
			}
			if refused != "" {
				return &containerNotStarted{refused}
			}
		}
		stored.Document["_startedMS"] = e.cfg.Now().UnixMilli()
		ecsEnter(stored.Document, "RUNNING")
		return nil
	})
}
