package functions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

const (
	// maxRunTime is the longest run of a function. The official limits are
	// minutes, but a client of the simulator waits for a run at most 30 seconds.
	maxRunTime = 10 * time.Second
	// maxStart is a run with the start of the interpreter and the wait for it.
	maxStart   = 20 * time.Second
	maxWaiting = 10
)

// usable are the functions that the host of the app loads, with the app settings
// in their bindings. Two of them cannot have one name.
func (e *Engine) usable(a *app, declared []*function) ([]*function, error) {
	if len(declared) > maxFunctions {
		return nil, wrong("An app has at most %d functions in the simulator.", maxFunctions)
	}
	names := map[string]bool{}
	for _, f := range declared {
		if name := strings.ToLower(f.Name); names[name] {
			return nil, wrong("The app has two functions with the name %s.", f.Name)
		} else {
			names[name] = true
		}
	}
	out := []*function{}
	for _, f := range declared {
		if only := a.hostFile.Only; len(only) > 0 && !slices.ContainsFunc(only, func(name string) bool { return strings.EqualFold(name, f.Name) }) {
			continue
		}
		if err := e.starts(a, f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}

// starts finds what starts a function by itself, and checks its queues.
func (e *Engine) starts(a *app, f *function) error {
	for _, b := range f.Bindings {
		var err error
		name := ""
		switch kind := member(b, "type"); kind {
		case "timerTrigger":
			if f.schedule, err = a.resolve(f, member(b, "schedule")); err != nil {
				return err
			}
			if _, ok := parseSchedule(f.schedule); !ok {
				return wrong("The function %s has the schedule %.100q. It must be an NCRONTAB expression with six fields, such as 0 */5 * * * *.", f.Name, f.schedule)
			}
		case "queue", "queueTrigger":
			if name, err = e.queueOf(a, f, b); err != nil {
				return err
			}
			if kind == "queueTrigger" {
				f.queue = name
			}
		}
	}
	if a.disabled(f) {
		f.queue, f.schedule = "", ""
	}
	return nil
}

// output is what guest.py returned.
type output struct {
	payload json.RawMessage
	logs    string
	failed  string // why there is no payload, in words for the owner
	late    bool   // the time limit ended the run
}

// python runs guest.py with an event. An error is one of the simulator, or
// that it has too much to do.
func (e *Engine) python(ctx context.Context, a *app, code []byte, event map[string]any, limit time.Duration, background bool) (*output, error) {
	defer e.waiting.Add(-1)
	if e.waiting.Add(1) > maxWaiting {
		return nil, &failure{429, "Too many functions wait for the interpreter of the simulator."}
	}
	bundled, err := runnable(code)
	if err != nil {
		return nil, wrong("The package does not fit into the interpreter of the simulator: %v.", err)
	}
	data, err := json.Marshal(event)
	if err != nil {
		return nil, err
	}
	if len(data) > pythonruntime.MaxOutputBytes {
		return nil, &failure{413, "The input of the function does not fit into the interpreter of the simulator."}
	}
	interpreter, err := e.cfg.Python(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > maxRunTime {
		limit = maxRunTime
	}
	began := false
	result, err := interpreter.Run(ctx, pythonruntime.Invocation{Code: bundled, Handler: guestHandler, Event: data, Environment: a.environment(),
		Timeout: maxStart, Answer: limit, Background: background, Begin: func() error { began = true; return nil }})
	out := &output{payload: result.Payload, logs: result.Logs}
	switch {
	case err != nil && errors.Is(ctx.Err(), context.Canceled):
		return nil, ctx.Err()
	case errors.Is(err, context.DeadlineExceeded) && !began:
		return nil, &failure{429, "The interpreter of the simulator was busy with other runs."}
	case errors.Is(err, pythonruntime.ErrAnswer), errors.Is(err, context.DeadlineExceeded):
		out.late, out.failed = true, fmt.Sprintf("the time limit of %s was over", limit)
	case err != nil && !began:
		return nil, err
	case err != nil:
		out.failed = "the interpreter ended without an answer: " + err.Error()
	case result.FunctionError:
		var raised struct{ ErrorType, ErrorMessage string }
		if json.Unmarshal(result.Payload, &raised) != nil {
			return nil, errors.New("the interpreter returned an error that cannot be read")
		}
		out.failed = raised.ErrorType + ": " + raised.ErrorMessage
	}
	return out, nil
}

// answer is what a function returned and set.
type answer struct {
	Failed   string
	Response *struct {
		Status  int
		Headers [][2]string
		Body    []byte
	}
	Messages map[string][][]byte
	id       string
	late     bool
}

// call runs a function and keeps the record of the run. The cause says what
// started it.
func (e *Engine) call(ctx context.Context, a *app, f *function, trigger map[string]any, cause string, background bool) (*answer, error) {
	id, started := arm.NewID(), e.now()
	clock := time.Now()
	event := map[string]any{"id": id, "name": f.Name, "module": f.Module, "entry": f.Entry, "directory": "/var/task", "bindings": f.Bindings, "trigger": trigger}
	out, err := e.python(ctx, a, a.code, event, time.Duration(a.hostFile.Seconds)*time.Second, background)
	if err != nil {
		return nil, err
	}
	given := &answer{Failed: out.failed}
	if out.failed == "" && json.Unmarshal(out.payload, given) != nil {
		given = &answer{Failed: "the function returned something that the simulator cannot read"}
	}
	given.id, given.late = id, out.late
	if given.Failed == "" {
		given.Failed = e.deliver(ctx, a, f, given)
	}
	return given, e.keep(ctx, a, f, given, cause, started, time.Since(clock), out.logs)
}

// keep stores the log of a run in the form of the log files of Azure Functions.
func (e *Engine) keep(ctx context.Context, a *app, f *function, given *answer, cause string, started time.Time, took time.Duration, logs string) error {
	const stamp = "2006-01-02T15:04:05.000Z"
	var log strings.Builder
	fmt.Fprintf(&log, "%s [Information] Executing 'Functions.%s' (Reason='%s', Id=%s)\n", started.Format(stamp), f.Name, cause, given.id)
	logs = strings.TrimSpace(strings.ToValidUTF8(strings.ReplaceAll(logs, "\x00", ""), "\uFFFD"))
	if len(logs) > maxLog {
		logs = strings.ToValidUTF8(logs[:maxLog], "") + "\n[Warning] The simulator keeps the first 32 KiB of a log."
	}
	if logs != "" {
		log.WriteString(logs + "\n")
	}
	result, level := "Succeeded", "Information"
	if given.Failed != "" {
		result, level = "Failed", "Error"
	}
	fmt.Fprintf(&log, "%s [%s] Executed 'Functions.%s' (%s, Id=%s, Duration=%dms)\n", started.Add(took).Format(stamp), level, f.Name, result, given.id, took.Milliseconds())
	if given.Failed != "" {
		fmt.Fprintf(&log, "%s [Error] Result: Failure: %s\n", started.Add(took).Format(stamp), cut(given.Failed))
	}
	// The run happened, also when its caller has gone.
	return e.within(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		return record(tx, a.key, run{Name: f.Name, ID: given.id, Started: started.UnixMilli(), Log: log.String()})
	})
}

func cut(text string) string {
	if len(text) > 2000 {
		text = text[:2000]
	}
	return strings.ToValidUTF8(text, "?")
}
