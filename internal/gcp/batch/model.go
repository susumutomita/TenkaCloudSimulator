// Package batch serves a bounded native subset of the Google Cloud Batch v1
// API. A job runs one Python script per task, for real, in the contained
// WASI interpreter of the process. There is no VM, container, shell, network
// or log storage, and everything that needs one is refused by name.
package batch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Local bounds. Batch allows 100,000 tasks, 1 MB of job definition and 14 days.
const (
	maxBody        = 64 << 10
	maxJobs        = 100 // stored jobs of the project
	maxTasks       = 20  // tasks of a job
	maxVariables   = 32  // environment variables of a job
	maxEnvironment = 4 << 10
	runLimit       = 30 * time.Second // the longest run of the contained interpreter
)

// Documented bounds.
const (
	maxRetries     = 10
	maxPriority    = 99
	maxParallelism = 5000
)

// integer is an int64, which protobuf JSON writes as a string and also reads
// from a number.
type integer int64

func (n integer) MarshalJSON() ([]byte, error) { return json.Marshal(strconv.FormatInt(int64(n), 10)) }

func (n *integer) UnmarshalJSON(raw []byte) error {
	text := string(raw)
	if text == "null" {
		return nil
	}
	if len(text) > 1 && text[0] == '"' {
		text = text[1 : len(text)-1]
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return invalid("priority, taskCount and parallelism must be integers.")
	}
	*n = integer(value)
	return nil
}

// jobSpec is the part of a Job that the caller configures.
type jobSpec struct {
	Priority   integer     `json:"priority,omitempty"`
	TaskGroups []taskGroup `json:"taskGroups"`
}

type taskGroup struct {
	Name             string   `json:"name,omitempty"`
	TaskSpec         taskSpec `json:"taskSpec"`
	TaskCount        integer  `json:"taskCount"`
	Parallelism      integer  `json:"parallelism,omitempty"`
	SchedulingPolicy string   `json:"schedulingPolicy,omitempty"`
}

type taskSpec struct {
	Runnables      []runnable  `json:"runnables"`
	Environment    environment `json:"environment,omitzero"`
	MaxRetryCount  int         `json:"maxRetryCount,omitempty"`
	MaxRunDuration string      `json:"maxRunDuration,omitempty"`
}

type runnable struct {
	Script struct {
		Text string `json:"text"`
	} `json:"script"`
	Environment environment `json:"environment,omitzero"`
	Timeout     string      `json:"timeout,omitempty"`
}

type environment struct {
	Variables map[string]string `json:"variables,omitempty"`
}

func (e environment) IsZero() bool { return len(e.Variables) == 0 }

// shape names the members that the simulator reads. A nil shape is a value,
// which the decoder checks.
type shape map[string]shape

var variables = shape{"variables": nil}
var jobShape = shape{
	// Output only: a returned job can be sent again, and Batch ignores them.
	"name": nil, "uid": nil, "status": nil, "createTime": nil, "updateTime": nil,
	"priority": nil,
	"taskGroups": {
		"name": nil, "taskCount": nil, "parallelism": nil, "schedulingPolicy": nil,
		"taskSpec": {
			"environment": variables, "maxRetryCount": nil, "maxRunDuration": nil,
			"runnables": {"script": {"text": nil}, "environment": variables, "timeout": nil},
		},
	},
}

// checkShape refuses, by its path, the first member that the simulator does
// not read. The struct decoder would accept a repeated member and one in
// another letter case, and could not name the path.
func checkShape(d *json.Decoder, known shape, path string) error {
	if known == nil {
		return d.Decode(new(json.RawMessage))
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('['):
		if strings.HasSuffix(path, "]") {
			return invalid(path + " must be an object.")
		}
		for i := 0; d.More(); i++ {
			if err := checkShape(d, known, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			child, read := known[name]
			if !read {
				return invalid(fmt.Sprintf("%s.%.64s is not supported: the simulator runs one Python script per task, without VMs, containers, volumes or stored logs.", path, name))
			}
			if seen[name] {
				return invalid(path + "." + name + " appears twice.")
			}
			seen[name] = true
			if err := checkShape(d, child, path+"."+name); err != nil {
				return err
			}
		}
	default:
		return nil // The struct decoder checks the type of a scalar.
	}
	_, err = d.Token()
	return err
}

func decodeJob(raw []byte) (jobSpec, error) {
	var spec jobSpec
	var refusal *apiError
	if !jsonwire.ValidUnicode(raw) {
		return spec, invalid("The job must be valid UTF-8 JSON.")
	}
	err := checkShape(json.NewDecoder(bytes.NewReader(raw)), jobShape, "job")
	if err == nil {
		err = json.Unmarshal(raw, &spec)
	}
	var wrong *json.UnmarshalTypeError
	switch {
	case errors.As(err, &refusal):
		return spec, refusal
	case errors.As(err, &wrong):
		return spec, invalid(strings.TrimSuffix("job."+wrong.Field, ".") + " has the wrong JSON type.")
	case err != nil:
		return spec, invalid("The request body must be one JSON object, a Job.")
	}
	return spec, spec.accept()
}

// The interpreter lines of a script that the simulator can run. Batch runs a
// script without one with /bin/sh.
var pythonLine = regexp.MustCompile(`^#![ \t]*(/usr/bin/env[ \t]+|/usr/bin/|/usr/local/bin/)python3(\.12)?[ \t]*(\n|$)`)
var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// accept checks a decoded job and fills in what Batch defaults.
func (s *jobSpec) accept() error {
	if s.Priority < 0 || s.Priority > maxPriority {
		return invalid("job.priority must be from 0 to 99.")
	}
	if len(s.TaskGroups) != 1 {
		return invalid("job.taskGroups must hold exactly one task group.")
	}
	group := &s.TaskGroups[0]
	group.Name = ""
	if group.TaskCount == 0 {
		group.TaskCount = 1
	}
	if group.TaskCount < 1 || group.TaskCount > maxTasks {
		return invalid("taskCount must be from 1 to 20 in the simulator.")
	}
	if group.Parallelism < 0 || group.Parallelism > maxParallelism {
		return invalid("parallelism must be from 1 to 5000.")
	}
	switch group.SchedulingPolicy {
	case "SCHEDULING_POLICY_UNSPECIFIED":
		group.SchedulingPolicy = ""
	case "", "AS_SOON_AS_POSSIBLE":
	case "IN_ORDER":
		if group.Parallelism > 1 {
			return invalid("parallelism must be 1 if schedulingPolicy is IN_ORDER.")
		}
	default:
		return invalid("schedulingPolicy must be AS_SOON_AS_POSSIBLE or IN_ORDER.")
	}
	task := &group.TaskSpec
	if task.MaxRetryCount < 0 || task.MaxRetryCount > maxRetries {
		return invalid("maxRetryCount must be from 0 to 10.")
	}
	if len(task.Runnables) != 1 {
		return invalid("taskSpec.runnables must hold exactly one script runnable in the simulator.")
	}
	run := &task.Runnables[0]
	if !pythonLine.MatchString(run.Script.Text) {
		return invalid("script.text must begin with a Python 3 line such as #!/usr/bin/env python3: the simulator has no shell or other interpreter.")
	}
	for _, limit := range [][2]string{{"maxRunDuration", task.MaxRunDuration}, {"timeout", run.Timeout}} {
		if _, err := runTime(limit[1]); err != nil {
			return invalid(limit[0] + " must be a duration such as 2.5s, more than 0s and at most 30s in the simulator.")
		}
	}
	count, size := 0, 0
	for _, set := range []environment{task.Environment, run.Environment} {
		for name, value := range set.Variables {
			if !variableName.MatchString(name) || strings.HasPrefix(name, "BATCH_") || strings.ContainsRune(value, 0) {
				return invalid(fmt.Sprintf("Environment variable %.64q must be a name of letters, digits and underscores that does not begin with BATCH_, and its value cannot contain a null character.", name))
			}
			count, size = count+1, size+len(name)+len(value)
		}
	}
	if count > maxVariables || size > maxEnvironment {
		return invalid("A job has at most 32 environment variables and 4 KiB of them in the simulator.")
	}
	return nil
}

var durationText = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,9})?s$`)

// runTime reads a time limit; without one, the limit of the interpreter holds.
func runTime(text string) (time.Duration, error) {
	if text == "" {
		return runLimit, nil
	}
	limit, err := time.ParseDuration(text)
	if err != nil || !durationText.MatchString(text) || limit <= 0 || limit > runLimit {
		return 0, errors.New("unsupported duration")
	}
	return limit, nil
}

// limit is the longest time that the script may run in one attempt.
func (s *jobSpec) limit() time.Duration {
	task := s.TaskGroups[0].TaskSpec
	whole, _ := runTime(task.MaxRunDuration)
	one, _ := runTime(task.Runnables[0].Timeout)
	return min(whole, one)
}
