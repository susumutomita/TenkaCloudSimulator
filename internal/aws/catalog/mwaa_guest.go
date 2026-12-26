package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// MWAAAnswer is what the interpreter answered to one event of mwaa_airflow.py.
// The Python of a user runs beside that module and can make it say anything, so
// folder and try, which check every part, are the only readers.
type MWAAAnswer []byte

// errMWAAAnswer is an answer that no unchanged mwaa_airflow.py gives.
var errMWAAAnswer = errors.New("The code changed what its interpreter answers, so the simulator could not use the answer.")

const (
	mwaaTasksMax   = 50
	mwaaRetriesMax = 10
	mwaaXComBytes  = 16 << 10
	mwaaTraceBytes = 8 << 10
	mwaaDay        = 24 * time.Hour
	// The schedule of a DAG is followed from its dates. mwaaLastYear leaves room
	// for the boundary after any of them.
	mwaaFirstYear = 1970
	mwaaLastYear  = cronLastYear - mwaaCronYears
)

func mwaaDated(at time.Time) bool { return at.Year() >= mwaaFirstYear && at.Year() <= mwaaLastYear }

// mwaaJSON writes JSON whose size is that of its text: without the escapes for
// HTML, which make a character six.
func mwaaJSON(value any) ([]byte, error) {
	var text bytes.Buffer
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return bytes.TrimSuffix(text.Bytes(), []byte("\n")), err
}

// mwaaKey is what Airflow accepts as the ID of a DAG or a task.
var mwaaKey = regexp.MustCompile(`\A[A-Za-z0-9_.-]{1,250}\z`)

// folder reads the DAGs of files and why others could not be read. A DAG that
// the simulator cannot use is an import error of its file.
func (a MWAAAnswer) folder(files []string) (mwaaParsed, error) {
	var parsed mwaaParsed
	var answer struct {
		Dags   []json.RawMessage `json:"dags"`
		Errors []mwaaImportError `json:"errors"`
	}
	if json.Unmarshal(a, &answer) != nil || answer.Dags == nil {
		return parsed, errMWAAAnswer
	}
	for _, problem := range answer.Errors {
		if !slices.Contains(files, problem.File) {
			return mwaaParsed{}, errMWAAAnswer
		}
		problem.Trace = mwaaEnd(problem.Trace, mwaaTraceBytes)
		parsed.Errors = append(parsed.Errors, problem)
	}
	for n, document := range answer.Dags {
		var of struct {
			File string `json:"file"`
		}
		if json.Unmarshal(document, &of) != nil || !slices.Contains(files, of.File) {
			return mwaaParsed{}, errMWAAAnswer
		}
		var dag mwaaDag
		err := json.Unmarshal(document, &dag)
		if n >= mwaaDagsRead {
			err = fmt.Errorf("it reads at most %d DAGs of a folder.", mwaaDagsRead)
		} else if err == nil {
			err = dag.check()
		}
		if err != nil {
			parsed.Errors = append(parsed.Errors, mwaaImportError{File: of.File, Trace: mwaaEnd("The simulator cannot use a DAG of this file: "+err.Error(), mwaaTraceBytes)})
			continue
		}
		parsed.Dags = append(parsed.Dags, dag)
	}
	return parsed, nil
}

// check refuses a DAG that the worker could not follow.
func (d *mwaaDag) check() error {
	switch {
	case !mwaaKey.MatchString(d.ID):
		return errors.New("its dag_id needs 1 to 250 letters, digits, dashes, dots and underscores.")
	case len(d.Tasks) > mwaaTasksMax:
		return fmt.Errorf("it has more than %d tasks.", mwaaTasksMax)
	case d.MaxTasks < 1 || d.MaxRuns < 1:
		return errors.New("max_active_tasks and max_active_runs need to be at least 1.")
	}
	for _, at := range []*time.Time{d.Start, d.End} {
		if at != nil && !mwaaDated(*at) {
			return fmt.Errorf("its start_date or end_date is not in the years %d to %d.", mwaaFirstYear, mwaaLastYear)
		}
	}
	within := func(seconds float64) bool { return seconds >= 0 && seconds <= mwaaDay.Seconds() }
	tasks := map[string]*mwaaTask{}
	for n := range d.Tasks {
		t := &d.Tasks[n]
		if !mwaaKey.MatchString(t.ID) || tasks[t.ID] != nil {
			return errors.New("each task_id needs 1 to 250 letters, digits, dashes, dots and underscores, and no other task can have it.")
		}
		tasks[t.ID] = t
		switch {
		case mwaaRules[t.Rule] == nil:
			return fmt.Errorf("the trigger_rule of the task %s is not known.", t.ID)
		case t.Retries < 0 || t.Retries > mwaaRetriesMax:
			return fmt.Errorf("the task %s has more than %d retries.", t.ID, mwaaRetriesMax)
		case !within(t.RetryDelay) || t.Timeout != nil && !within(*t.Timeout):
			return fmt.Errorf("the retry_delay or the execution_timeout of the task %s is more than a day.", t.ID)
		case t.Weight < 1 || t.Weight > mwaaTasksMax:
			return fmt.Errorf("the weight of the task %s is not the number of tasks after it.", t.ID)
		}
	}
	up, down := func(t *mwaaTask) []string { return t.Up }, func(t *mwaaTask) []string { return t.Down }
	for id, t := range tasks {
		for _, link := range []struct{ to, back func(*mwaaTask) []string }{{up, down}, {down, up}} {
			known := map[string]bool{}
			for _, other := range link.to(t) {
				if tasks[other] == nil || known[other] || !slices.Contains(link.back(tasks[other]), id) {
					return fmt.Errorf("the task %s is linked to %s, which has no such link or is not in the DAG.", id, other)
				}
				known[other] = true
			}
		}
	}
	_, err := d.Schedule.intervals()
	return err
}

// mwaaOutcome is what one try of a task gave, as mwaa_airflow.py reports it.
type mwaaOutcome struct {
	State string `json:"state"` // success, failed or skipped
	Final bool   `json:"final"` // it has no further try
	XComs []struct {
		Key   string `json:"key"`
		Value string `json:"value"` // JSON
		Shown string `json:"shown"`
	} `json:"xcoms"`
	Skip []string `json:"skip"`
}

// try reads the outcome of a try in a run that has these tasks.
func (a MWAAAnswer) try(tasks []string) (mwaaOutcome, error) {
	var out mwaaOutcome
	if json.Unmarshal(a, &out) != nil || !slices.Contains([]string{"success", "failed", "skipped"}, out.State) {
		return mwaaOutcome{}, errMWAAAnswer
	}
	keys := map[string]bool{}
	for _, x := range out.XComs {
		if x.Key == "" || utf8.RuneCountInString(x.Key) > 512 || keys[x.Key] || !json.Valid([]byte(x.Value)) || len(x.Value) > mwaaXComBytes || utf8.RuneCountInString(x.Shown) > mwaaXComBytes {
			return mwaaOutcome{}, errMWAAAnswer
		}
		keys[x.Key] = true
	}
	for _, id := range out.Skip {
		if !slices.Contains(tasks, id) {
			return mwaaOutcome{}, errMWAAAnswer
		}
	}
	return out, nil
}

// mwaaReading names, in what the interpreter printed, the file that it began to
// read last. It has none when all were read.
const mwaaReading = "_tcsim_airflow reads "

// mwaaStoppedAt is the index of the file that was being read when the code
// stopped the interpreter, or -1.
func mwaaStoppedAt(logs string, files []string) int {
	at := strings.LastIndex("\n"+logs, "\n"+mwaaReading)
	if at < 0 {
		return -1
	}
	name, _, _ := strings.Cut(logs[at+len(mwaaReading):], "\n")
	return slices.Index(files, name)
}

// mwaaEnd is the end of a text in at most limit bytes.
func mwaaEnd(text string, limit int) string {
	return strings.ToValidUTF8(text[max(0, len(text)-limit):], "")
}
