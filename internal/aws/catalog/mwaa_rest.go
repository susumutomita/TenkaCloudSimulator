package catalog

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// InvokeRestApi answers a part of the stable REST API (v1) of Apache Airflow
// 2.10.3 from the records of mwaa_dags.go and mwaa_runs.go. There is no Airflow
// web server behind it. An endpoint that is not here answers status 501.

// mwaaAirflowRoles are the roles of Apache Airflow that a policy can name in
// the IAM resource of InvokeRestApi, the most powerful first. edit is whether
// the default role may change DAGs and DAG runs; Public may do nothing.
var mwaaAirflowRoles = []struct {
	name       string
	read, edit bool
}{{"Admin", true, true}, {"Op", true, true}, {"User", true, true}, {"Viewer", true, false}, {"Public", false, false}}

// mwaaProblem is an error response of the Airflow REST API.
type mwaaProblem struct {
	status        int
	title, detail string
}

func (p *mwaaProblem) Error() string { return cmp.Or(p.detail, p.title) }

func mwaaBadRequest(format string, args ...any) error {
	return &mwaaProblem{400, "Bad Request", fmt.Sprintf(format, args...)}
}

func (p *mwaaProblem) fault() *fault {
	section := map[int]string{400: "BadRequest", 403: "PermissionDenied", 404: "NotFound", 409: "AlreadyExists"}[p.status]
	code := "RestApiClientException"
	if p.status >= 500 {
		code = "RestApiServerException"
	}
	var detail any
	if p.detail != "" {
		detail = p.detail
	}
	return &fault{kind: "validation", code: code, message: p.Error(), fields: map[string]any{"RestApiStatusCode": p.status, "RestApiResponse": map[string]any{
		"detail": detail, "status": p.status, "title": p.title,
		"type": "https://airflow.apache.org/docs/apache-airflow/2.10.3/stable-rest-api-ref.html#section/Errors/" + cmp.Or(section, "Unknown"),
	}}}
}

// mwaaCall is one request to the Airflow REST API, in one transaction.
type mwaaCall struct {
	q     *request
	tx    *sql.Tx
	env   row
	path  map[string]string // the parameters of the path
	query map[string][]string
	body  map[string]any
	now   time.Time
	// status is the HTTP status of the answer when it is not 200, and stop the
	// run whose task ends with the request.
	status int
	stop   int64
}

// mwaaRoutes are the served endpoints with their query parameters.
var mwaaRoutes = []struct {
	method, path, query string
	serve               func(*mwaaCall) (any, error)
}{
	{"GET", "dags", "limit offset order_by tags only_active paused dag_id_pattern", (*mwaaCall).listDags},
	{"GET", "dags/{dag}", "", (*mwaaCall).getDag},
	{"PATCH", "dags/{dag}", "update_mask", (*mwaaCall).patchDag},
	{"GET", "dags/{dag}/details", "", (*mwaaCall).getDagDetails},
	{"GET", "dags/{dag}/dagRuns", "limit offset order_by state execution_date_gte execution_date_lte start_date_gte start_date_lte end_date_gte end_date_lte updated_at_gte updated_at_lte", (*mwaaCall).listRuns},
	{"POST", "dags/{dag}/dagRuns", "", (*mwaaCall).postRun},
	{"GET", "dags/{dag}/dagRuns/{run}", "", (*mwaaCall).getRun},
	{"PATCH", "dags/{dag}/dagRuns/{run}", "", (*mwaaCall).patchRun},
	{"DELETE", "dags/{dag}/dagRuns/{run}", "", (*mwaaCall).deleteRun},
	{"GET", "dags/{dag}/dagRuns/{run}/taskInstances", "limit offset state", (*mwaaCall).listInstances},
	{"GET", "dags/{dag}/dagRuns/{run}/taskInstances/{task}", "", (*mwaaCall).getInstance},
	{"GET", "dags/{dag}/dagRuns/{run}/taskInstances/{task}/logs/{try}", "full_content", (*mwaaCall).getLog},
	{"GET", "dags/{dag}/dagRuns/{run}/taskInstances/{task}/xcomEntries", "limit offset xcom_key", (*mwaaCall).listXComs},
	{"GET", "dags/{dag}/dagRuns/{run}/taskInstances/{task}/xcomEntries/{key}", "stringify", (*mwaaCall).getXCom},
	{"GET", "importErrors", "limit offset order_by", (*mwaaCall).listImportErrors},
	{"GET", "importErrors/{error}", "", (*mwaaCall).getImportError},
}

func mwaaInvokeRestAPI(q *request) (map[string]any, error) {
	name, method := dataText(q.input["Name"]), dataText(q.input["Method"])
	role, err := q.mwaaRole(name)
	if err != nil {
		return nil, err
	}
	env, err := findBy(q.e.store.db, "mwaa", q.region, "environment", "", name, "name")
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err != nil || !mwaaUsable(env) {
		return nil, &fault{kind: "notfound", message: "The environment " + name + " does not exist or has no Apache Airflow that is available."}
	}
	call := &mwaaCall{q: q, env: env, now: q.e.cfg.Now().UTC().Truncate(time.Microsecond), query: map[string][]string{}}
	call.body, _ = q.input["Body"].(map[string]any)
	answer, err := call.serve(method, dataText(q.input["Path"]), mwaaAirflowRoles[role].read, mwaaAirflowRoles[role].edit)
	if problem := (*mwaaProblem)(nil); errors.As(err, &problem) {
		return nil, problem.fault()
	}
	if err != nil {
		return nil, err
	}
	if call.stop != 0 {
		q.e.mwaaGuest.stop(func(g *containerGuest) bool { return g.arn == env.ARN && g.parent == fmt.Sprint(call.stop) })
	}
	return map[string]any{"RestApiStatusCode": int64(cmp.Or(call.status, http.StatusOK)), "RestApiResponse": answer}, nil
}

// mwaaRole is the most powerful Airflow role of the environment that the
// policies of the caller allow, as an index of mwaaAirflowRoles.
func (q *request) mwaaRole(environment string) (int, error) {
	decision := ""
	for n, role := range mwaaAirflowRoles {
		var err error
		arn := fmt.Sprintf("arn:aws:airflow:%s:%s:role/%s/%s", q.region, q.e.cfg.Account, environment, role.name)
		if decision, err = q.e.cfg.Authorize(q.ctx, q.principal, "airflow:InvokeRestApi", arn); err != nil {
			return 0, err
		}
		if decision == "allowed" {
			return n, q.checkDecision(decision)
		}
	}
	return 0, q.checkDecision(decision)
}

func (c *mwaaCall) serve(method, path string, read, edit bool) (answer any, err error) {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for _, route := range mwaaRoutes {
		pattern := strings.Split(route.path, "/")
		if route.method != method || len(pattern) != len(segments) {
			continue
		}
		c.path = map[string]string{}
		matches := true
		for n, part := range pattern {
			value, err := url.PathUnescape(segments[n])
			if parameter, ok := strings.CutPrefix(part, "{"); ok && err == nil && value != "" {
				c.path[strings.TrimSuffix(parameter, "}")] = value
			} else if part != value {
				matches = false
			}
		}
		if !matches {
			continue
		}
		if !read || method != http.MethodGet && !edit {
			return nil, &mwaaProblem{403, "Forbidden", ""}
		}
		if len(pattern) > 4 && (c.path["dag"] == "~" || c.path["run"] == "~" || c.path["task"] == "~") {
			break // Airflow lists the tasks and XComs of several DAGs or runs with it.
		}
		if c.body == nil && c.q.input["Body"] != nil {
			return nil, mwaaBadRequest("The request body must be a JSON object.")
		}
		if err := c.parameters(strings.Fields(route.query)); err != nil {
			return nil, err
		}
		err := c.q.commit(func(tx *sql.Tx) error {
			c.tx = tx
			answer, err = route.serve(c)
			return err
		})
		return answer, err
	}
	return nil, &mwaaProblem{501, "Not Implemented", "The simulator does not serve " + method + " " + path + " of the Apache Airflow REST API."}
}

// parameters reads the query parameters and refuses one that is not served.
func (c *mwaaCall) parameters(served []string) error {
	given, _ := c.q.input["QueryParameters"].(map[string]any)
	for name, value := range given {
		if !slices.Contains(served, name) {
			return mwaaBadRequest("The simulator does not support the query parameter %s here.", name)
		}
		values, several := value.([]any)
		if !several {
			values = []any{value}
		}
		for _, item := range values {
			switch item.(type) {
			case string, bool, json.Number:
				c.query[name] = append(c.query[name], fmt.Sprint(item))
			case nil:
			default:
				return mwaaBadRequest("The query parameter %s needs a string, a number, a boolean or a list of them.", name)
			}
		}
	}
	return nil
}

func (c *mwaaCall) first(name string) string {
	if values := c.query[name]; len(values) != 0 {
		return values[0]
	}
	return ""
}

// flag reads a boolean query parameter. It is nil when it is not given.
func (c *mwaaCall) flag(name string) (*bool, error) {
	text := c.first(name)
	if text == "" {
		return nil, nil
	}
	value, err := strconv.ParseBool(strings.ToLower(text))
	if err != nil {
		return nil, mwaaBadRequest("Wrong type, expected 'boolean' for query parameter '%s'", name)
	}
	return &value, nil
}

// mwaaPage takes the page of items that limit and offset name. 100 is the
// default and the maximum of Airflow.
func mwaaPage[T any](c *mwaaCall, items []T, show func(T) any) ([]any, error) {
	limit, offset := 100, 0
	for name, value := range map[string]*int{"limit": &limit, "offset": &offset} {
		if text := c.first(name); text != "" {
			n, err := strconv.Atoi(text)
			if err != nil {
				return nil, mwaaBadRequest("Wrong type, expected 'integer' for query parameter '%s'", name)
			}
			if n < 0 {
				return nil, mwaaBadRequest("Page %s must be a positive integer", name)
			}
			*value = n
		}
	}
	if limit == 0 || limit > 100 {
		limit = 100
	}
	offset = min(offset, len(items))
	page := []any{}
	for _, item := range items[offset:min(offset+limit, len(items))] {
		page = append(page, show(item))
	}
	return page, nil
}

// mwaaSort orders items by the attribute that order_by names, with - before it
// for the descending order.
func mwaaSort[T any](c *mwaaCall, items []T, fallback string, keys map[string]func(T) string) error {
	name, descending := strings.CutPrefix(cmp.Or(c.first("order_by"), fallback), "-")
	key := keys[name]
	if key == nil {
		return mwaaBadRequest("Ordering with '%s' is disallowed or the attribute does not exist on the model", name)
	}
	slices.SortStableFunc(items, func(a, b T) int {
		if descending {
			a, b = b, a
		}
		return strings.Compare(key(a), key(b))
	})
	return nil
}

func mwaaAt(at *time.Time) any {
	if at == nil {
		return nil
	}
	return mwaaISO(*at)
}

func (c *mwaaCall) dag() (mwaaStoredDag, error) {
	dag, found, err := mwaaFindDag(c.tx, c.env.Seq, c.path["dag"])
	if err == nil && !found {
		err = &mwaaProblem{404, "DAG not found", "The DAG with dag_id: " + c.path["dag"] + " was not found"}
	}
	return dag, err
}

func (c *mwaaCall) listDags() (any, error) {
	dags, err := mwaaDags(c.tx, c.env.Seq)
	if err != nil {
		return nil, err
	}
	active, err := c.flag("only_active")
	if err != nil {
		return nil, err
	}
	paused, err := c.flag("paused")
	if err != nil {
		return nil, err
	}
	pattern, tags := strings.ToLower(c.first("dag_id_pattern")), c.query["tags"]
	dags = slices.DeleteFunc(dags, func(d mwaaStoredDag) bool {
		return (active == nil || *active) && !d.active || paused != nil && *paused != d.paused || !strings.Contains(strings.ToLower(d.ID), pattern) ||
			len(tags) != 0 && !slices.ContainsFunc(tags, func(tag string) bool { return slices.Contains(d.Tags, tag) })
	})
	if err := mwaaSort(c, dags, "dag_id", map[string]func(mwaaStoredDag) string{"dag_id": func(d mwaaStoredDag) string { return d.ID }}); err != nil {
		return nil, err
	}
	page, err := mwaaPage(c, dags, func(d mwaaStoredDag) any { return d.show() })
	return map[string]any{"dags": page, "total_entries": len(dags)}, err
}

func (d *mwaaStoredDag) show() map[string]any {
	tags, owners := []any{}, []string{}
	for _, tag := range d.Tags {
		tags = append(tags, map[string]any{"name": tag})
	}
	for _, task := range d.Tasks {
		owners = append(owners, task.Owner)
	}
	slices.Sort(owners)
	var schedule, description any
	switch d.Schedule.Kind {
	case "none":
		description = "Never, external triggers only"
	case "delta":
		seconds := int64(d.Schedule.Seconds)
		schedule = map[string]any{"__type": "TimeDelta", "days": seconds / 86400, "seconds": seconds % 86400, "microseconds": int64(d.Schedule.Seconds*1e6) % 1e6}
	default:
		schedule = map[string]any{"__type": "CronExpression", "value": d.Schedule.Text}
	}
	if d.Schedule.Kind == "once" {
		description = "Once, as soon as possible"
	}
	return map[string]any{
		"dag_id": d.ID, "dag_display_name": d.Display, "root_dag_id": nil, "is_paused": d.paused, "is_active": d.active, "is_subdag": false,
		"last_parsed_time": mwaaISO(d.parsed), "last_pickled": nil, "last_expired": nil, "scheduler_lock": nil, "pickle_id": nil, "default_view": "grid",
		"fileloc": mwaaDagsFolder + "/" + d.File, "owners": slices.Compact(owners), "description": d.Description, "schedule_interval": schedule,
		"timetable_description": description, "tags": tags, "max_active_tasks": d.MaxTasks, "max_active_runs": d.MaxRuns, "max_consecutive_failed_dag_runs": 0,
		"has_task_concurrency_limits": false, "has_import_errors": d.broken, "next_dagrun": mwaaAt(d.from), "next_dagrun_data_interval_start": mwaaAt(d.from),
		"next_dagrun_data_interval_end": mwaaAt(d.to), "next_dagrun_create_after": mwaaAt(d.to),
	}
}

func (c *mwaaCall) getDag() (any, error) {
	dag, err := c.dag()
	if err != nil {
		return nil, err
	}
	return dag.show(), nil
}

func (c *mwaaCall) getDagDetails() (any, error) {
	dag, err := c.dag()
	if err != nil {
		return nil, err
	}
	shown, params := dag.show(), map[string]any{}
	for name, value := range dag.Params {
		params[name] = map[string]any{"__class": "airflow.models.param.Param", "value": value, "description": nil, "schema": map[string]any{}}
	}
	for name, value := range map[string]any{"timezone": "UTC", "catchup": false, "orientation": "LR", "concurrency": dag.MaxTasks, "dataset_expression": nil,
		"start_date": mwaaAt(dag.Start), "end_date": mwaaAt(dag.End), "dag_run_timeout": nil, "doc_md": dag.Doc, "params": params, "is_paused_upon_creation": dag.Paused,
		"template_searchpath": nil, "render_template_as_native_obj": false, "last_parsed": mwaaISO(dag.parsed)} {
		shown[name] = value
	}
	return shown, nil
}

func (c *mwaaCall) patchDag() (any, error) {
	for _, mask := range c.query["update_mask"] {
		if mask != "is_paused" {
			return nil, mwaaBadRequest("Only `is_paused` field can be updated through the REST API")
		}
	}
	paused, given := c.body["is_paused"].(bool)
	if !given || len(c.body) != 1 {
		return nil, mwaaBadRequest("The body needs the one property is_paused, a boolean.")
	}
	dag, found, err := mwaaFindDag(c.tx, c.env.Seq, c.path["dag"])
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, &mwaaProblem{404, fmt.Sprintf("Dag with id: '%s' not found", c.path["dag"]), ""}
	}
	if err := exactlyOne(c.tx.Exec("UPDATE mwaa_dags SET paused=? WHERE env=? AND dag_id=?", paused, c.env.Seq, dag.ID)); err != nil {
		return nil, err
	}
	if err := errors.Join(mwaaPlan(c.tx, c.env.Seq, dag, c.now), mwaaLook(c.tx, c.env.Seq, c.now)); err != nil {
		return nil, err
	}
	return c.getDag()
}

func (r *mwaaRun) show() any {
	return map[string]any{
		"dag_id": r.dag, "dag_run_id": r.name, "logical_date": mwaaISO(r.logical), "execution_date": mwaaISO(r.logical), "state": r.state, "run_type": r.Type,
		"external_trigger": r.External, "conf": r.Conf, "note": r.Note, "start_date": mwaaAt(r.Started), "end_date": mwaaAt(r.Ended),
		"data_interval_start": mwaaISO(r.From), "data_interval_end": mwaaISO(r.To), "last_scheduling_decision": mwaaAt(r.Decided),
	}
}

func (c *mwaaCall) run() (mwaaRun, error) {
	runs, err := mwaaRuns(c.tx, "env=? AND dag_id=? AND run_id=?", c.env.Seq, c.path["dag"], c.path["run"])
	if err != nil {
		return mwaaRun{}, err
	}
	if len(runs) == 0 {
		return mwaaRun{}, &mwaaProblem{404, "DAGRun not found", fmt.Sprintf("DAGRun with DAG ID: '%s' and DagRun ID: '%s' not found", c.path["dag"], c.path["run"])}
	}
	return runs[0], nil
}

func (c *mwaaCall) listRuns() (any, error) {
	if c.path["dag"] != "~" {
		if _, err := c.dag(); err != nil {
			return nil, err
		}
	}
	runs, err := mwaaRuns(c.tx, "env=?1 AND (?2='~' OR dag_id=?2)", c.env.Seq, c.path["dag"])
	if err != nil {
		return nil, err
	}
	times := map[string]func(mwaaRun) *time.Time{
		"execution_date": func(r mwaaRun) *time.Time { return &r.logical }, "updated_at": func(r mwaaRun) *time.Time { return &r.Updated },
		"start_date": func(r mwaaRun) *time.Time { return r.Started }, "end_date": func(r mwaaRun) *time.Time { return r.Ended },
	}
	keys := map[string]func(mwaaRun) string{
		"id": func(r mwaaRun) string { return fmt.Sprintf("%020d", r.id) }, "state": func(r mwaaRun) string { return r.state },
		"dag_id": func(r mwaaRun) string { return r.dag }, "dag_run_id": func(r mwaaRun) string { return r.name },
	}
	for name, read := range times {
		keys[name] = func(r mwaaRun) string {
			if at := read(r); at != nil {
				return at.Format("2006-01-02T15:04:05.000000")
			}
			return ""
		}
		for suffix, wrong := range map[string]int{"_gte": -1, "_lte": 1} {
			if text := c.first(name + suffix); text != "" {
				bound, err := mwaaMoment(name+suffix, text)
				if err != nil {
					return nil, err
				}
				runs = slices.DeleteFunc(runs, func(r mwaaRun) bool { at := read(r); return at == nil || at.Compare(bound) == wrong })
			}
		}
	}
	if states := c.query["state"]; len(states) != 0 {
		runs = slices.DeleteFunc(runs, func(r mwaaRun) bool { return !slices.Contains(states, r.state) })
	}
	if err := mwaaSort(c, runs, "id", keys); err != nil {
		return nil, err
	}
	page, err := mwaaPage(c, runs, func(r mwaaRun) any { return r.show() })
	return map[string]any{"dag_runs": page, "total_entries": len(runs)}, err
}

// mwaaMoment reads a date and time with its offset, which Airflow needs.
func mwaaMoment(name string, value any) (time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, strings.Replace(dataText(value), " ", "+", 1))
	if err != nil || !mwaaDated(at) {
		return at, mwaaBadRequest("Incorrect datetime argument for %s: it needs a date, a time and an offset, as in 2026-01-31T00:00:00Z, in the years %d to %d.", name, mwaaFirstYear, mwaaLastYear)
	}
	return at.UTC().Truncate(time.Microsecond), nil
}

// mwaaRunID is the default of the setting allowed_run_id_pattern of Airflow.
var mwaaRunID = regexp.MustCompile(`^[A-Za-z0-9_.~:+-]{1,250}$`)

func (c *mwaaCall) postRun() (any, error) {
	dag, found, err := mwaaFindDag(c.tx, c.env.Seq, c.path["dag"])
	if err != nil {
		return nil, err
	}
	if !found || !dag.active {
		return nil, &mwaaProblem{404, "DAG not found", fmt.Sprintf("DAG with dag_id: '%s' not found", c.path["dag"])}
	}
	if dag.broken {
		return nil, &mwaaProblem{400, "DAG cannot be triggered", fmt.Sprintf("DAG with dag_id: '%s' has import errors", dag.ID)}
	}
	run := mwaaRun{env: c.env.Seq, dag: dag.ID, logical: c.now, Type: "manual", External: true, Conf: json.RawMessage("{}")}
	bounds := map[string]time.Time{}
	for name, value := range c.body {
		var err error
		switch name {
		case "dag_run_id":
			if run.name = dataText(value); !mwaaRunID.MatchString(run.name) {
				err = mwaaBadRequest("The dag_run_id needs 1 to 250 letters, digits and the characters _.~:+-")
			} else if strings.HasPrefix(run.name, "scheduled__") {
				err = mwaaBadRequest("A manual DAG run cannot use ID '%s' since it is reserved for scheduled runs", run.name)
			}
		case "logical_date", "execution_date":
			if _, both := bounds["logical"]; both {
				return nil, mwaaBadRequest("Use only one of logical_date and execution_date.")
			}
			run.logical, err = mwaaMoment(name, value)
			bounds["logical"] = run.logical
		case "data_interval_start", "data_interval_end":
			bounds[name], err = mwaaMoment(name, value)
		case "conf":
			_, object := value.(map[string]any)
			if run.Conf, err = mwaaJSON(value); err != nil || !object || len(run.Conf) > mwaaConfBytes {
				err = mwaaBadRequest("The conf needs an object of at most %d KiB, the simulator's limit.", mwaaConfBytes>>10)
			}
		case "note":
			note, text := value.(string)
			if run.Note = &note; !text || len([]rune(note)) > 1000 {
				err = mwaaBadRequest("The note needs a string of at most 1000 characters.")
			}
		default:
			err = mwaaBadRequest("The body has the unknown or read-only property %s.", name)
		}
		if err != nil {
			return nil, err
		}
	}
	run.name = cmp.Or(run.name, "manual__"+mwaaISO(run.logical))
	run.From, run.To = dag.manual(run.logical)
	start, from := bounds["data_interval_start"]
	end, to := bounds["data_interval_end"]
	if from != to || from && end.Before(start) {
		return nil, mwaaBadRequest("Both 'data_interval_start' and 'data_interval_end' must be specified together, in this order")
	}
	if from {
		run.From, run.To = start, end
	}
	switch err := mwaaAddRun(c.tx, &run, dag.mwaaDag, c.now); {
	case errors.Is(err, errMWAARunsFull):
		return nil, mwaaBadRequest("%s", err)
	case errors.Is(err, errMWAARunExists):
		return nil, &mwaaProblem{409, "Conflict", fmt.Sprintf("DAGRun with DAG ID: '%s' and DAGRun ID: '%s' or DAGRun logical date: '%s' already exists", dag.ID, run.name, mwaaISO(run.logical))}
	case err != nil:
		return nil, err
	}
	return run.show(), nil
}

func (c *mwaaCall) getRun() (any, error) {
	run, err := c.run()
	if err != nil {
		return nil, err
	}
	return run.show(), nil
}

// patchRun ends a run. With failed, its running task fails and stops, and the
// ones that wait are skipped; with success, every task is a success.
func (c *mwaaCall) patchRun() (any, error) {
	run, err := c.run()
	if problem := (*mwaaProblem)(nil); errors.As(err, &problem) {
		return nil, &mwaaProblem{404, fmt.Sprintf("Dag Run id %s not found in dag %s", c.path["run"], c.path["dag"]), ""}
	}
	if err != nil {
		return nil, err
	}
	state := dataText(c.body["state"])
	if len(c.body) != 1 || !slices.Contains([]string{"success", "failed", "queued"}, state) {
		return nil, mwaaBadRequest("The body needs the one property state, which is success, failed or queued.")
	}
	if state == "queued" {
		return nil, &mwaaProblem{501, "Not Implemented", "The simulator does not queue a DAG run again."}
	}
	instances, err := mwaaInstances(c.tx, "run=? ORDER BY position", run.id)
	if err != nil {
		return nil, err
	}
	for _, i := range instances {
		next := state
		switch {
		case state == "failed" && mwaaEnded(i.state) || i.state == state:
			continue
		case state == "failed" && i.state != "running":
			next = "skipped"
		}
		i.end(next, c.now)
		if err := i.save(c.tx); err != nil {
			return nil, err
		}
	}
	run.end(state, c.now)
	c.stop = run.id
	return run.show(), run.save(c.tx, c.now, nil)
}

func (c *mwaaCall) deleteRun() (any, error) {
	run, err := c.run()
	if err != nil {
		return nil, err
	}
	c.status, c.stop = http.StatusNoContent, run.id
	return map[string]any{}, exactlyOne(c.tx.Exec("DELETE FROM mwaa_runs WHERE id=?", run.id))
}

func (i *mwaaInstance) show(run mwaaRun) any {
	var state, duration any
	if i.state != "" {
		state = i.state
	}
	if i.Started != nil && i.Ended != nil {
		duration = i.Ended.Sub(*i.Started).Seconds()
	}
	return map[string]any{
		"dag_id": run.dag, "dag_run_id": run.name, "task_id": i.ID, "task_display_name": i.Display, "map_index": -1, "rendered_map_index": nil,
		"execution_date": mwaaISO(run.logical), "start_date": mwaaAt(i.Started), "end_date": mwaaAt(i.Ended), "duration": duration, "state": state,
		"try_number": i.Tries, "max_tries": i.Retries, "operator": i.Operator, "queued_when": mwaaAt(i.Queued), "priority_weight": i.Weight,
		"hostname": "", "unixname": "", "pool": "default_pool", "pool_slots": 1, "queue": "default", "pid": nil, "executor": nil, "executor_config": "{}",
		"note": nil, "sla_miss": nil, "rendered_fields": map[string]any{}, "trigger": nil, "triggerer_job": nil,
	}
}

func (c *mwaaCall) listInstances() (any, error) {
	run, err := c.run()
	if err != nil {
		return nil, err
	}
	instances, err := mwaaInstances(c.tx, "run=? ORDER BY position", run.id)
	if err != nil {
		return nil, err
	}
	if states := c.query["state"]; len(states) != 0 {
		instances = slices.DeleteFunc(instances, func(i *mwaaInstance) bool { return !slices.Contains(states, cmp.Or(i.state, "none")) })
	}
	page, err := mwaaPage(c, instances, func(i *mwaaInstance) any { return i.show(run) })
	return map[string]any{"task_instances": page, "total_entries": len(instances)}, err
}

func (c *mwaaCall) instance(title string) (mwaaRun, *mwaaInstance, error) {
	missing := &mwaaProblem{404, title, ""}
	run, err := c.run()
	if problem := (*mwaaProblem)(nil); errors.As(err, &problem) {
		return run, nil, missing
	}
	if err != nil {
		return run, nil, err
	}
	found, err := mwaaInstances(c.tx, "run=? AND task_id=?", run.id, c.path["task"])
	if err != nil {
		return run, nil, err
	}
	if len(found) == 0 {
		return run, nil, missing
	}
	return run, found[0], nil
}

func (c *mwaaCall) getInstance() (any, error) {
	run, i, err := c.instance("Task instance not found")
	if err != nil {
		return nil, err
	}
	return i.show(run), nil
}

// getLog returns the log of a try as Airflow does: the text of a Python list of
// pairs of a host and its lines. There is no continuation token.
func (c *mwaaCall) getLog() (any, error) {
	run, i, err := c.instance("TaskInstance not found")
	if err != nil {
		return nil, err
	}
	try, err := strconv.Atoi(c.path["try"])
	if err != nil || try < 0 {
		return nil, mwaaBadRequest("Wrong type, expected 'integer' for path parameter 'task_try_number'")
	}
	content := "*** The simulator has no log of this try. A task that runs no code has none, and any other gets it when the try ends.\n"
	if err := c.tx.QueryRow("SELECT content FROM mwaa_logs WHERE run=? AND task_id=? AND try=?", run.id, i.ID, try).Scan(&content); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return map[string]any{"continuation_token": nil, "content": "[('', " + mwaaPython(content) + ")]"}, nil
}

// mwaaPython is the literal that Python prints for a string.
func mwaaPython(text string) string {
	quote := '\''
	if strings.Contains(text, "'") && !strings.Contains(text, `"`) {
		quote = '"'
	}
	var out strings.Builder
	out.WriteRune(quote)
	for _, r := range text {
		switch {
		case r == quote || r == '\\':
			out.WriteRune('\\')
			out.WriteRune(r)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r == '\t':
			out.WriteString(`\t`)
		case unicode.IsPrint(r):
			out.WriteRune(r)
		case r < 0x100:
			_, _ = fmt.Fprintf(&out, `\x%02x`, r)
		case r < 0x10000:
			_, _ = fmt.Fprintf(&out, `\u%04x`, r)
		default:
			_, _ = fmt.Fprintf(&out, `\U%08x`, r)
		}
	}
	out.WriteRune(quote)
	return out.String()
}

func (x mwaaXCom) show(run mwaaRun) map[string]any {
	return map[string]any{"key": x.key, "timestamp": mwaaISO(x.at), "execution_date": mwaaISO(run.logical), "map_index": -1, "task_id": x.task, "dag_id": run.dag}
}

func (c *mwaaCall) listXComs() (any, error) {
	run, i, err := c.instance("Task instance not found")
	if err != nil {
		return nil, err
	}
	xcoms, err := mwaaXComs(c.tx, run.id)
	if err != nil {
		return nil, err
	}
	key := c.first("xcom_key")
	xcoms = slices.DeleteFunc(xcoms, func(x mwaaXCom) bool { return x.task != i.ID || key != "" && x.key != key })
	slices.SortFunc(xcoms, func(a, b mwaaXCom) int { return strings.Compare(a.key, b.key) })
	page, err := mwaaPage(c, xcoms, func(x mwaaXCom) any { return x.show(run) })
	return map[string]any{"xcom_entries": page, "total_entries": len(xcoms)}, err
}

func (c *mwaaCall) getXCom() (any, error) {
	run, i, err := c.instance("XCom entry not found")
	if err != nil {
		return nil, err
	}
	stringify, err := c.flag("stringify")
	if err != nil {
		return nil, err
	}
	xcoms, err := mwaaXComs(c.tx, run.id)
	if err != nil {
		return nil, err
	}
	for _, x := range xcoms {
		if x.task != i.ID || x.key != c.path["key"] {
			continue
		}
		shown := x.show(run)
		shown["value"] = x.shown
		if stringify != nil && !*stringify {
			shown["value"] = json.RawMessage(x.value)
		}
		return shown, nil
	}
	return nil, &mwaaProblem{404, "XCom entry not found", ""}
}

func (e mwaaImportError) show() any {
	return map[string]any{"import_error_id": e.id, "timestamp": mwaaISO(e.at), "filename": strings.TrimSuffix(mwaaDagsFolder+"/"+e.File, "/"), "stack_trace": e.Trace}
}

func (c *mwaaCall) listImportErrors() (any, error) {
	problems, err := mwaaImportErrors(c.tx, c.env.Seq)
	if err != nil {
		return nil, err
	}
	if err := mwaaSort(c, problems, "import_error_id", map[string]func(mwaaImportError) string{
		"import_error_id": func(e mwaaImportError) string { return fmt.Sprintf("%020d", e.id) },
		"timestamp":       func(e mwaaImportError) string { return e.at.Format("2006-01-02T15:04:05.000000") },
		"filename":        func(e mwaaImportError) string { return e.File },
	}); err != nil {
		return nil, err
	}
	page, err := mwaaPage(c, problems, mwaaImportError.show)
	return map[string]any{"import_errors": page, "total_entries": len(problems)}, err
}

func (c *mwaaCall) getImportError() (any, error) {
	problems, err := mwaaImportErrors(c.tx, c.env.Seq)
	if err != nil {
		return nil, err
	}
	for _, problem := range problems {
		if fmt.Sprint(problem.id) == c.path["error"] {
			return problem.show(), nil
		}
	}
	return nil, &mwaaProblem{404, "Import error not found", fmt.Sprintf("The ImportError with import_error_id: `%s` was not found", c.path["error"])}
}
