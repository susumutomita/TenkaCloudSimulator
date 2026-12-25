package automation

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
)

// manage follows the runbooks and schedules of the resource catalog and serves
// the operations below them and below the accounts.
func (e *Engine) manage() error {
	err := errors.Join(e.cfg.Catalog.After("Microsoft.Automation/automationAccounts/runbooks", written),
		e.cfg.Catalog.After("Microsoft.Automation/automationAccounts/schedules", scheduled))
	for operation, do := range map[string]func(*arm.Call) (int, any, error){
		"Runbook_GetContent":                  e.getContent,
		"Runbook_Publish":                     e.publish,
		"RunbookDraft_Get":                    e.getDraft,
		"RunbookDraft_GetContent":             e.getDraftContent,
		"RunbookDraft_ReplaceContent":         e.replaceContent,
		"RunbookDraft_UndoEdit":               e.undoEdit,
		"Job_Create":                          e.createJob,
		"Job_Get":                             e.getJob,
		"Job_GetOutput":                       e.getOutput,
		"Job_GetRunbookContent":               e.getJobContent,
		"Job_ListByAutomationAccount":         e.listJobs,
		"Job_Stop":                            e.stopJob,
		"JobStream_Get":                       e.getStream,
		"JobStream_ListByJob":                 e.listStreams,
		"JobSchedule_Create":                  e.createLink,
		"JobSchedule_Get":                     e.getLink,
		"JobSchedule_Delete":                  e.deleteLink,
		"JobSchedule_ListByAutomationAccount": e.listLinks,
	} {
		err = errors.Join(err, e.cfg.Catalog.Serve("Microsoft.Automation/"+operation, do))
	}
	return err
}

func written(tx *sql.Tx, w arm.Written) error {
	if !w.Created {
		return nil
	}
	_, err := tx.Exec("INSERT INTO azure_automation_runbooks(runbook) VALUES(?)", w.Key)
	return err
}

func scheduled(tx *sql.Tx, w arm.Written) error {
	next := time.Time{}
	if text := member(w.Document, "properties", "nextRun"); text != "" {
		var err error
		if next, err = time.Parse(time.RFC3339Nano, text); err != nil {
			return err
		}
	}
	return setNext(tx, w.Key, next)
}

func bad(format string, args ...any) error {
	return arm.Refuse(http.StatusBadRequest, "BadRequest", format, args...)
}

func missing(kind, name string) error {
	return arm.Refuse(http.StatusNotFound, "NotFound", "The %s '%.200s' was not found.", kind, name)
}

// texts are the draft and the published text of a runbook.
type texts struct{ draft, published sql.NullString }

func read(tx *sql.Tx, runbook string) (t texts, err error) {
	err = tx.QueryRow("SELECT draft,published FROM azure_automation_runbooks WHERE runbook=?", runbook).Scan(&t.draft, &t.published)
	return t, err
}

// edit changes the texts of the runbook of a call, and its state with them.
func (e *Engine) edit(c *arm.Call, change func(*texts) error) error {
	return e.within(c.Context, func(tx *sql.Tx) error {
		t, err := read(tx, c.Key)
		if err != nil {
			return err
		}
		if err := change(&t); err != nil {
			return err
		}
		size := len(t.draft.String) + len(t.published.String)
		var stored int
		if err := tx.QueryRow("SELECT coalesce(sum(size),0) FROM azure_automation_runbooks WHERE runbook<>?", c.Key).Scan(&stored); err != nil {
			return err
		}
		if stored+size > maxContentBytes {
			return arm.Refuse(http.StatusConflict, "QuotaExceeded", "The simulator keeps at most 16 MiB of text for all runbooks.")
		}
		if _, err := tx.Exec("UPDATE azure_automation_runbooks SET draft=?,published=?,size=? WHERE runbook=?", t.draft, t.published, size, c.Key); err != nil {
			return err
		}
		return e.cfg.Catalog.Edit(tx, c.Key, func(document map[string]any) {
			properties, _ := document["properties"].(map[string]any)
			at := c.Now.Format(time.RFC3339Nano)
			properties["lastModifiedTime"] = at
			if !t.draft.Valid {
				properties["state"] = "Published"
				delete(properties, "draft")
				return
			}
			if properties["state"] = "New"; t.published.Valid {
				properties["state"] = "Edit"
			}
			if draft, there := properties["draft"].(map[string]any); there {
				draft["lastModifiedTime"] = at
			} else {
				properties["draft"] = map[string]any{"inEdit": true, "creationTime": at, "lastModifiedTime": at}
			}
		})
	})
}

func (e *Engine) replaceContent(c *arm.Call) (int, any, error) {
	if len(c.Text) > maxContent {
		return 0, nil, arm.Refuse(http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "A runbook has at most 64 KiB in the simulator.")
	}
	if strings.ContainsRune(c.Text, 0) {
		return 0, nil, bad("The runbook has a NUL character. Send its text in UTF-8.")
	}
	return http.StatusAccepted, nil, e.edit(c, func(t *texts) error {
		t.draft = sql.NullString{String: c.Text, Valid: true}
		return nil
	})
}

func (e *Engine) publish(c *arm.Call) (int, any, error) {
	return http.StatusAccepted, nil, e.edit(c, func(t *texts) error {
		if !t.draft.Valid {
			return bad("The runbook has no draft to publish. Send its text to draft/content first.")
		}
		t.published, t.draft = t.draft, sql.NullString{}
		return nil
	})
}

func (e *Engine) undoEdit(c *arm.Call) (int, any, error) {
	return http.StatusOK, map[string]any{"statusCode": "OK", "requestId": arm.NewID()}, e.edit(c, func(t *texts) error {
		if !t.published.Valid {
			return bad("The runbook was never published, so there is no text to go back to.")
		}
		t.draft = sql.NullString{}
		return nil
	})
}

func (e *Engine) getDraft(c *arm.Call) (int, any, error) {
	properties, _ := c.Document["properties"].(map[string]any)
	if draft, there := properties["draft"].(map[string]any); there {
		return http.StatusOK, draft, nil
	}
	return http.StatusOK, map[string]any{"inEdit": false}, nil
}

func (e *Engine) getDraftContent(c *arm.Call) (int, any, error) {
	return e.text(c, "draft", func(t texts) sql.NullString { return t.draft })
}

func (e *Engine) getContent(c *arm.Call) (int, any, error) {
	return e.text(c, "published text", func(t texts) sql.NullString { return t.published })
}

func (e *Engine) text(c *arm.Call, kind string, of func(texts) sql.NullString) (int, any, error) {
	var t texts
	err := e.within(c.Context, func(tx *sql.Tx) (err error) {
		t, err = read(tx, c.Key)
		return err
	})
	if err == nil && !of(t).Valid {
		err = missing(kind+" of the runbook", member(c.Document, "name"))
	}
	return http.StatusOK, arm.Text(of(t).String), err
}

// job makes a job of an account from the properties that name its runbook and
// its parameters.
func (e *Engine) job(tx *sql.Tx, account string, properties map[string]any) (*job, error) {
	if member(properties, "runOn") != "" {
		return nil, bad("Member 'properties.runOn' is not supported by the simulator: there are no Hybrid Runbook Workers.")
	}
	name := member(properties, "runbook", "name")
	if name == "" || len(name) > 128 {
		return nil, bad("Member 'properties.runbook.name' must name a runbook of the account.")
	}
	key := account + "/runbooks/" + strings.ToLower(name)
	document, err := e.cfg.Catalog.Lookup(tx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, missing("runbook", name)
	}
	if err != nil {
		return nil, err
	}
	t, err := read(tx, key)
	if err != nil {
		return nil, err
	}
	if !t.published.Valid {
		return nil, bad("The runbook '%s' is not published.", name)
	}
	given, _ := properties["parameters"].(map[string]any)
	if len(given) > maxParameters {
		return nil, bad("A job has at most %d parameters.", maxParameters)
	}
	parameters, size := map[string]string{}, 0
	for name, value := range given {
		parameters[name], _ = value.(string)
		size += len(name) + len(parameters[name])
	}
	if size > maxParameter {
		return nil, bad("The parameters of a job have at most 32 KiB in the simulator.")
	}
	settings, _ := document["properties"].(map[string]any)
	return &job{account: account, ID: arm.NewID(), Runbook: member(document, "name"), Content: t.published.String, Parameters: parameters,
		Verbose: settings["logVerbose"] == true, Status: "New", Created: e.now().UnixMilli()}, nil
}

func (e *Engine) createJob(c *arm.Call) (int, any, error) {
	name := c.Values["jobName"]
	if len(name) > 100 {
		return 0, nil, bad("The name of a job has at most 100 characters.")
	}
	properties, _ := c.Body["properties"].(map[string]any)
	var j *job
	err := e.within(c.Context, func(tx *sql.Tx) (err error) {
		if j, err = e.job(tx, c.Key, properties); err != nil {
			return err
		}
		j.Name, j.Changed = name, j.Created
		return j.create(tx)
	})
	if err != nil {
		return 0, nil, err
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
	return http.StatusCreated, child(c, "Jobs", j.Name, j.properties()), nil
}

// child shows an item below the account of a call.
func child(c *arm.Call, kind, name string, properties any) map[string]any {
	return map[string]any{"id": member(c.Document, "id") + "/" + strings.ToLower(kind[:1]) + kind[1:] + "/" + name, "name": name,
		"type": "Microsoft.Automation/AutomationAccounts/" + kind, "properties": properties}
}

// summary are the members of a job in a list.
func (j *job) summary() map[string]any {
	state := "Processing"
	if j.Status == "Failed" {
		state = "Failed"
	} else if j.Ended > 0 {
		state = "Succeeded"
	}
	out := map[string]any{"jobId": j.ID, "runbook": map[string]any{"name": j.Runbook}, "status": j.Status, "provisioningState": state,
		"creationTime": moment(j.Created), "lastModifiedTime": moment(j.Changed)}
	for member, at := range map[string]int64{"startTime": j.Started, "endTime": j.Ended} {
		if at > 0 {
			out[member] = moment(at)
		}
	}
	if j.Schedule != "" {
		out["startedBy"] = j.Schedule
	}
	return out
}

func (j *job) properties() map[string]any {
	out := j.summary()
	out["lastStatusModifiedTime"], out["parameters"] = moment(j.Changed), j.Parameters
	if j.Problem != "" {
		out["exception"] = j.Problem
	}
	return out
}

// find reads the job of a call.
func (e *Engine) find(c *arm.Call) (*job, error) {
	var found []*job
	err := e.within(c.Context, func(tx *sql.Tx) (err error) {
		found, err = jobs(tx, complete, "WHERE account=? AND name=?", c.Key, c.Values["jobName"])
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, missing("job", c.Values["jobName"])
	}
	return found[0], nil
}

func (e *Engine) getJob(c *arm.Call) (int, any, error) {
	j, err := e.find(c)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, child(c, "Jobs", j.Name, j.properties()), nil
}

func (e *Engine) listJobs(c *arm.Call) (int, any, error) {
	var found []*job
	err := e.within(c.Context, func(tx *sql.Tx) (err error) {
		found, err = jobs(tx, summary, "WHERE account=? ORDER BY seq DESC", c.Key)
		return err
	})
	list := []any{}
	for _, j := range found {
		list = append(list, child(c, "Jobs", j.Name, j.summary()))
	}
	return http.StatusOK, map[string]any{"value": list}, err
}

func (e *Engine) getOutput(c *arm.Call) (int, any, error) {
	j, err := e.find(c)
	if err != nil {
		return 0, nil, err
	}
	var out strings.Builder
	for _, s := range j.Streams {
		if s.Type == "Output" {
			out.WriteString(s.Text)
		}
	}
	return http.StatusOK, arm.Text(out.String()), nil
}

func (e *Engine) getJobContent(c *arm.Call) (int, any, error) {
	j, err := e.find(c)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, arm.Text(j.Content), nil
}

// stopJob withdraws a job that waits, or ends the interpreter of one that runs.
func (e *Engine) stopJob(c *arm.Call) (int, any, error) {
	j, err := e.find(c)
	if err != nil {
		return 0, nil, err
	}
	err = e.within(c.Context, func(tx *sql.Tx) error {
		changed, err := tx.Exec(`UPDATE azure_automation_jobs SET ended=CASE status WHEN 'New' THEN ?1 ELSE 0 END, changed=?1,
 status=CASE status WHEN 'New' THEN 'Stopped' ELSE 'Stopping' END WHERE seq=?2 AND ended=0`, c.Now.UnixMilli(), j.seq)
		if err != nil {
			return err
		}
		if n, err := changed.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, arm.Refuse(http.StatusConflict, "Conflict", "The job '%s' has ended.", j.Name))
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	if r := e.current.Load(); r != nil && r.seq == j.seq {
		r.stop()
	}
	return http.StatusOK, nil, nil
}

// record shows one stream record of a job. All of them have the time of the end
// of the job, because the interpreter gives its output then.
func (j *job) record(c *arm.Call, i int, full bool) map[string]any {
	id := fmt.Sprintf("%s_%05d", j.ID, i+1)
	s := j.Streams[i]
	text := strings.TrimSuffix(s.Text, "\n")
	short := text
	if len(short) > 200 {
		short = strings.ToValidUTF8(short[:200], "")
	}
	properties := map[string]any{"jobStreamId": id, "time": moment(j.Ended), "streamType": s.Type, "summary": short}
	if full {
		properties["streamText"], properties["value"] = text, map[string]any{"value": text}
	}
	return map[string]any{"id": member(c.Document, "id") + "/jobs/" + j.Name + "/streams/" + id, "properties": properties}
}

func (e *Engine) listStreams(c *arm.Call) (int, any, error) {
	j, err := e.find(c)
	if err != nil {
		return 0, nil, err
	}
	list := []any{}
	for i := range j.Streams {
		list = append(list, j.record(c, i, false))
	}
	return http.StatusOK, map[string]any{"value": list}, nil
}

func (e *Engine) getStream(c *arm.Call) (int, any, error) {
	j, err := e.find(c)
	if err != nil {
		return 0, nil, err
	}
	for i := range j.Streams {
		if strings.EqualFold(fmt.Sprintf("%s_%05d", j.ID, i+1), c.Values["jobStreamId"]) {
			return http.StatusOK, j.record(c, i, true), nil
		}
	}
	return 0, nil, missing("job stream", c.Values["jobStreamId"])
}

// link starts a runbook with the times of a schedule. Azure calls it a job
// schedule.
type link struct {
	account, id string
	Properties  map[string]any
}

func links(tx *sql.Tx, where string, args ...any) ([]link, error) {
	rows, err := tx.Query("SELECT account,id,properties FROM azure_automation_links "+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []link{}
	for rows.Next() {
		var l link
		var properties string
		if err := rows.Scan(&l.account, &l.id, &properties); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(properties), &l.Properties); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (e *Engine) createLink(c *arm.Call) (int, any, error) {
	id := strings.ToLower(c.Values["jobScheduleId"])
	given, _ := c.Body["properties"].(map[string]any)
	schedule := member(given, "schedule", "name")
	if schedule == "" || len(schedule) > 128 {
		return 0, nil, bad("Member 'properties.schedule.name' must name a schedule of the account.")
	}
	var properties map[string]any
	err := e.within(c.Context, func(tx *sql.Tx) error {
		// The job that the schedule will start is made once now, so that what
		// is wrong with it is said here.
		j, err := e.job(tx, c.Key, given)
		if err != nil {
			return err
		}
		key := c.Key + "/schedules/" + strings.ToLower(schedule)
		document, err := e.cfg.Catalog.Lookup(tx, key)
		if errors.Is(err, sql.ErrNoRows) {
			return missing("schedule", schedule)
		}
		if err != nil {
			return err
		}
		var known bool
		var count, stored int
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM azure_automation_links WHERE account=?1 AND id=?2),
 (SELECT count(*) FROM azure_automation_links WHERE account=?1), (SELECT coalesce(sum(size),0) FROM azure_automation_links)`, c.Key, id).Scan(&known, &count, &stored); err != nil {
			return err
		}
		properties = map[string]any{"jobScheduleId": id, "schedule": map[string]any{"name": member(document, "name")}, "runbook": map[string]any{"name": j.Runbook}, "parameters": j.Parameters}
		data := encode(properties)
		size := rowBytes + len(data)
		if known {
			return arm.Refuse(http.StatusConflict, "Conflict", "The job schedule '%s' exists. Every one needs an ID of its own.", id)
		}
		if count >= maxLinks || stored+size > maxLinkBytes {
			return arm.Refuse(http.StatusConflict, "QuotaExceeded", "The simulator keeps at most %d job schedules in an account and 4 MiB in all accounts.", maxLinks)
		}
		_, err = tx.Exec("INSERT INTO azure_automation_links(account,id,schedule,runbook,properties,size) VALUES(?,?,?,?,?,?)",
			c.Key, id, key, c.Key+"/runbooks/"+strings.ToLower(j.Runbook), data, size)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusCreated, child(c, "JobSchedules", id, properties), nil
}

// linked reads the job schedules of the account of a call: all, or one.
func (e *Engine) linked(c *arm.Call, id string) (found []link, err error) {
	err = e.within(c.Context, func(tx *sql.Tx) error {
		found, err = links(tx, "WHERE account=?1 AND (?2='' OR id=?2) ORDER BY id", c.Key, id)
		return err
	})
	if err == nil && id != "" && len(found) == 0 {
		err = missing("job schedule", id)
	}
	return found, err
}

func (e *Engine) getLink(c *arm.Call) (int, any, error) {
	found, err := e.linked(c, strings.ToLower(c.Values["jobScheduleId"]))
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, child(c, "JobSchedules", found[0].id, found[0].Properties), nil
}

func (e *Engine) listLinks(c *arm.Call) (int, any, error) {
	found, err := e.linked(c, "")
	list := []any{}
	for _, l := range found {
		list = append(list, child(c, "JobSchedules", l.id, l.Properties))
	}
	return http.StatusOK, map[string]any{"value": list}, err
}

func (e *Engine) deleteLink(c *arm.Call) (int, any, error) {
	id := strings.ToLower(c.Values["jobScheduleId"])
	return http.StatusOK, nil, e.within(c.Context, func(tx *sql.Tx) error {
		changed, err := tx.Exec("DELETE FROM azure_automation_links WHERE account=? AND id=?", c.Key, id)
		if err != nil {
			return err
		}
		if n, err := changed.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, missing("job schedule", id))
		}
		return nil
	})
}
