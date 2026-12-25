package functions

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/queue"
)

const (
	// lease hides a message while its function runs, as Azure does.
	lease = 10 * time.Minute
	// late is the delay from which a run of a timer is past due.
	late = time.Minute
	// pause keeps an app from filling the time of the others after a failure of
	// the simulator.
	pause   = 30 * time.Second
	maxSent = 100 // messages of one run
	poison  = "-poison"
)

// job is one thing that the simulator starts by itself: the functions of an app
// are read again, a timer is due, or a queue is looked at.
type job struct {
	app, name, queue, schedule string
	last, next                 int64
}

const jobs = `SELECT app,'','','',0,0 FROM azure_function_apps WHERE stale=1
UNION ALL SELECT app,name,queue,schedule,last,next FROM azure_functions WHERE next BETWEEN 1 AND ?
UNION ALL SELECT app,name,queue,schedule,last,next FROM azure_functions WHERE queue<>''`

// Run starts the functions with a timer or a queue until the context ends. One
// function runs at a time, and timers go first.
func (e *Engine) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	resting := map[string]time.Time{}
	for {
		if e.round(ctx, resting) && ctx.Err() == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// round does each job once and reports whether there was anything to do. A
// failure in one app does not stop the others.
func (e *Engine) round(ctx context.Context, resting map[string]time.Time) bool {
	var found []job
	err := e.within(ctx, func(tx *sql.Tx) error {
		rows, err := tx.Query(jobs, e.now().UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j job
			if err := rows.Scan(&j.app, &j.name, &j.queue, &j.schedule, &j.last, &j.next); err != nil {
				return err
			}
			found = append(found, j)
		}
		return rows.Err()
	})
	worked := false
	for _, j := range found {
		if time.Now().Before(resting[j.app]) || ctx.Err() != nil {
			continue
		}
		delete(resting, j.app)
		did, failed := e.do(ctx, j)
		if failed != nil && ctx.Err() == nil {
			resting[j.app] = time.Now().Add(pause)
			err = failed
		}
		worked = worked || did
	}
	if err != nil && ctx.Err() == nil {
		log.Printf("azure functions: a function could not be started: %v", err)
	}
	return worked
}

// do does a job. It reports false when there was nothing to do, for example
// because the app is stopped.
func (e *Engine) do(ctx context.Context, j job) (bool, error) {
	var a *app
	var m *queue.Message
	claimed := int64(0)
	err := e.within(ctx, func(tx *sql.Tx) error {
		document, err := e.cfg.Catalog.Lookup(tx, j.app)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // The app was deleted meanwhile.
		}
		if err != nil {
			return err
		}
		var stale bool
		if err := tx.QueryRow("SELECT stale FROM azure_function_apps WHERE app=?", j.app).Scan(&stale); err != nil {
			return err
		}
		if stopped, _ := access(document); stale != (j.name == "") || stopped && !stale {
			return nil
		}
		switch {
		case j.queue != "":
			if m, err = e.queues.Receive(tx, j.queue, lease); err != nil || m == nil {
				return err
			}
		case j.schedule != "":
			// The next time is stored first, so that a run cannot happen twice.
			s, _ := parseSchedule(j.schedule)
			if next := s.next(e.now()); !next.IsZero() {
				claimed = next.UnixMilli()
			}
			if _, err := tx.Exec("UPDATE azure_functions SET last=?,next=? WHERE app=? AND name=?", e.now().UnixMilli(), claimed, j.app, j.name); err != nil {
				return err
			}
		}
		a, err = load(tx, j.app, document)
		return err
	})
	if err != nil || a == nil {
		return false, err
	}
	if a.stale {
		if err := e.refresh(ctx, a, true); err != nil && !errors.Is(err, errChanged) {
			return false, err
		}
		return true, nil
	}
	f := a.function(j.name)
	if f == nil {
		return false, nil
	}
	if m != nil {
		return true, e.receive(ctx, a, f, j.queue, m)
	}
	return true, e.fire(ctx, a, f, j, claimed)
}

// fire runs a function whose timer is due.
func (e *Engine) fire(ctx context.Context, a *app, f *function, j job, claimed int64) error {
	past := e.now().Sub(time.UnixMilli(j.next)) > late
	if monitor, set := f.trigger()["useMonitor"].(bool); past && set && !monitor {
		return nil // Without the monitor, Azure does not know of a missed time.
	}
	given := map[string]any{"IsPastDue": past, "Schedule": map[string]any{"AdjustForDST": true},
		"ScheduleStatus": map[string]any{"Last": moment(max(j.last, 0)), "LastUpdated": moment(max(j.last, 0)), "Next": moment(j.next)}}
	if _, err := e.call(ctx, a, f, given, "Timer fired at "+moment(e.now().UnixMilli()), true); err != nil {
		// The function did not run. Its time comes again.
		return errors.Join(err, e.within(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE azure_functions SET last=?,next=? WHERE app=? AND name=? AND next=?", j.last, j.next, j.app, j.name, claimed)
			return err
		}))
	}
	return nil
}

// receive runs a function for a message. The message goes away when the
// function succeeds. After too many failures it moves to the poison queue.
func (e *Engine) receive(ctx context.Context, a *app, f *function, name string, m *queue.Message) error {
	cause := "New queue message detected on '" + name + "'."
	body, given, err := []byte(m.Text), (*answer)(nil), error(nil)
	if !a.hostFile.Plain {
		body, err = base64.StdEncoding.DecodeString(m.Text)
	}
	if err != nil {
		given = &answer{id: arm.NewID(), Failed: `the text of the message is not base64. For plain texts, host.json needs extensions.queues.messageEncoding "none"`}
		err = e.keep(ctx, a, f, given, cause, e.now(), 0, "")
	} else {
		given, err = e.call(ctx, a, f, map[string]any{"id": m.ID, "body": base64.StdEncoding.EncodeToString(body), "receipt": m.Receipt, "dequeues": m.Dequeues,
			"inserted": m.Inserted, "expires": m.Expires, "visible": m.Visible}, cause, true)
	}
	return errors.Join(err, e.within(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		switch {
		case err != nil:
			return e.queues.Return(tx, name, m, 0)
		case given.Failed == "":
			return e.queues.Delete(tx, name, m)
		case m.Dequeues < int64(a.hostFile.Tries):
			return e.queues.Return(tx, name, m, time.Duration(a.hostFile.Hidden)*time.Second)
		}
		if err := e.queues.Delete(tx, name, m); err != nil {
			return err
		}
		return e.queues.Send(tx, name+poison, m.Text)
	}))
}

// deliver sends the messages of a run to their queues, all or none. It returns
// what is wrong with them, which makes the run a failure, as in Azure.
func (e *Engine) deliver(ctx context.Context, a *app, f *function, given *answer) string {
	count := 0
	for _, list := range given.Messages {
		count += len(list)
	}
	if count == 0 {
		return ""
	}
	if count > maxSent {
		return fmt.Sprintf("a run can send at most %d queue messages in the simulator", maxSent)
	}
	name := ""
	err := e.within(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		for _, output := range slices.Sorted(maps.Keys(given.Messages)) {
			at := slices.IndexFunc(f.Bindings, func(b map[string]any) bool { return member(b, "type") == "queue" && member(b, "name") == output })
			if at < 0 {
				return wrong("the function has no queue output %.100q", output)
			}
			var err error
			if name, err = e.queueOf(a, f, f.Bindings[at]); err != nil {
				return err
			}
			for _, body := range given.Messages[output] {
				text := base64.StdEncoding.EncodeToString(body)
				if a.hostFile.Plain {
					if text = string(body); !utf8.ValidString(text) {
						return wrong("a message for the queue %s is not a text", name)
					}
				}
				if err := e.queues.Send(tx, name, text); err != nil {
					return err
				}
			}
		}
		return nil
	})
	var bad *invalid
	switch {
	case err == nil:
		return ""
	case errors.As(err, &bad):
		return bad.why
	case queue.Code(err) != "":
		return "the queue " + name + " did not take a message: " + queue.Code(err)
	}
	return "the simulator could not store the messages"
}

// queueOf is the name of the queue of a binding. Queues are in the one storage
// account of the simulator only.
func (e *Engine) queueOf(a *app, f *function, b map[string]any) (string, error) {
	name, err := a.resolve(f, member(b, "queueName"))
	if err != nil {
		return "", err
	}
	if !queue.Valid(name + poison) {
		return "", wrong("The function %s has the queueName %.100q. The name of a queue has 3 to 56 lower-case letters, digits and single hyphens, which leaves room for %s.", f.Name, name, poison)
	}
	connection := member(b, "connection")
	if connection == "" {
		connection = "AzureWebJobsStorage"
	}
	account, set := a.setting(connection + "__accountName")
	if address, there := a.setting(connection + "__queueServiceUri"); there {
		account, set = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(address, "/"), "https://"), ".queue.core.windows.net"), true
	}
	if set && account != e.cfg.Account || !set && connection != "AzureWebJobsStorage" {
		return "", wrong("The function %s has the connection %.100q. It needs the app setting %s__accountName with %s, the one storage account of the simulator.", f.Name, connection, connection, e.cfg.Account)
	}
	return name, nil
}
