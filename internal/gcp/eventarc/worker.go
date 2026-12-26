package eventarc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	poll = 500 * time.Millisecond
	// Both delays and the time that an event is kept are the ones of Eventarc.
	firstDelay = 10 * time.Second
	lastDelay  = 600 * time.Second
	retention  = 24 * time.Hour
	// A function that did not get its turn was not called.
	busyDelay = 5 * time.Second
)

// Event is a CloudEvent about an object, with the attributes of Eventarc.
type Event struct {
	Data        json.RawMessage `json:"data"`
	ContentType string          `json:"datacontenttype"`
	ID          string          `json:"id"`
	Source      string          `json:"source"`
	SpecVersion string          `json:"specversion"`
	Subject     string          `json:"subject"`
	Time        string          `json:"time"`
	Type        string          `json:"type"`
	Bucket      string          `json:"bucket"`
}

// Headers are the attributes in the binary mode of the HTTP binding.
func (e Event) Headers() [][2]string {
	// The binding encodes what a header cannot hold, and the percent sign.
	encode := func(text string) string {
		return strings.ReplaceAll(url.PathEscape(text), "%2F", "/")
	}
	return [][2]string{{"Content-Type", e.ContentType}, {"Ce-Id", e.ID}, {"Ce-Source", e.Source}, {"Ce-Specversion", e.SpecVersion}, {"Ce-Subject", encode(e.Subject)},
		{"Ce-Time", e.Time}, {"Ce-Type", e.Type}, {"Ce-Bucket", e.Bucket}}
}

// Outcome is how a destination took an event.
type Outcome struct {
	Code, Problem string // empty when it took it
	Busy          bool   // it was not asked, because the simulator had no time for it
}

// delivery is an event for a destination.
type delivery struct {
	seq, source      int64
	kind, at, target string
	attempts         int
	once             bool
	made             time.Time
	event            Event
}

// Run delivers events until ctx ends. The ones that wait then are delivered
// after the next start. A slow function does not hold up the workflows.
func (e *Engine) Run(ctx context.Context) {
	var loops sync.WaitGroup
	defer loops.Wait()
	for _, kind := range []string{"workflows", "functions"} {
		loops.Go(func() {
			for ctx.Err() == nil {
				if e.watching.Load() {
					delivered, err := e.deliver(ctx, kind)
					if err != nil && ctx.Err() == nil {
						slog.Error("an event could not be delivered", "destination", kind, "error", err)
					}
					if delivered && err == nil {
						continue
					}
				}
				select {
				case <-ctx.Done():
				case <-time.After(poll):
				}
			}
		})
	}
}

// deliver delivers the first event that is due, if there is one.
func (e *Engine) deliver(ctx context.Context, kind string) (bool, error) {
	var d *delivery
	var dropped bool
	var refused *rest.Error
	err := e.region.Transact(ctx, func(tx *sql.Tx) (err error) {
		if d, dropped, err = e.take(tx, kind); err != nil || d == nil || kind == "functions" {
			return err
		}
		event, err := json.Marshal(d.event)
		if err != nil {
			return err
		}
		if err := e.config.Start(tx, d.at, d.target, string(event)); err != nil {
			return err
		}
		return e.settle(tx, d, Outcome{})
	})
	switch {
	case d == nil:
		return dropped, err
	case kind == "workflows" && err == nil:
		e.config.Started()
		return true, nil
	case kind == "workflows" && errors.As(err, &refused):
		return true, e.region.Transact(ctx, func(tx *sql.Tx) error {
			return e.settle(tx, d, Outcome{Code: refused.Status, Problem: refused.Message})
		})
	case err != nil:
		return true, err
	}
	how := Outcome{Code: "ABORTED", Problem: "the simulator stopped during the call."}
	if !d.once || d.attempts == 1 {
		how = e.config.Call(ctx, d.at, d.target, d.event)
	}
	if ctx.Err() != nil && how != (Outcome{}) {
		how = Outcome{Busy: true} // The process stops. It calls the function again at the next start.
	}
	return true, e.region.Transact(context.WithoutCancel(ctx), func(tx *sql.Tx) error { return e.settle(tx, d, how) })
}

// take reads the first event that is due. An event for a function counts its
// attempt before the call, so that a crash does not make it an endless one. An
// event that nobody can get any more is dropped instead.
func (e *Engine) take(tx *sql.Tx, kind string) (d *delivery, dropped bool, err error) {
	d = &delivery{kind: kind}
	var to, bucket, object, at string
	err = tx.QueryRow(`SELECT d.seq, d.source, d.destination, d.attempts, d.type, d.bucket, d.object, d.at, t.once FROM gcp_eventarc_deliveries d JOIN gcp_eventarc_triggers t ON t.seq=d.source
		WHERE t.project=? AND d.destination GLOB ? AND d.due<=? ORDER BY d.seq LIMIT 1`, e.config.Project, kind+"/*", e.config.Now().UnixMilli()).
		Scan(&d.seq, &d.source, &to, &d.attempts, &d.event.Type, &bucket, &object, &at, &d.once)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	_, d.at, d.target = split(to)
	d.attempts++
	if err := d.describe(bucket, object, at); err != nil {
		// It must not hold up the ones behind it, and no later attempt can read it.
		slog.Error("a stored event is damaged", "event", d.seq, "error", err)
		d.once, d.event.ID = true, strconv.FormatInt(d.seq, 10)
		return nil, true, e.settle(tx, d, Outcome{Code: "INTERNAL", Problem: "the simulator cannot read the stored event."})
	}
	if e.config.Now().After(d.made.Add(retention)) { // Also one that waited while the simulator was off.
		d.once = true
		return nil, true, e.settle(tx, d, Outcome{Code: "DEADLINE_EXCEEDED", Problem: "it is older than 24 hours."})
	}
	_, err = tx.Exec("UPDATE gcp_eventarc_deliveries SET attempts=? WHERE seq=?", d.attempts, d.seq)
	return d, false, err
}

// describe makes the event from the row of the object.
func (d *delivery) describe(bucket, object, at string) (err error) {
	if d.made, err = time.Parse(time.RFC3339Nano, at); err != nil {
		return err
	}
	var o struct {
		Name, ContentType, Metadata, Crc32c, Md5, Created, Updated string
		Generation, Metageneration, Size                           int64
	}
	if err := json.Unmarshal([]byte(object), &o); err != nil {
		return err
	}
	metadata := map[string]string{}
	if err := json.Unmarshal([]byte(o.Metadata), &metadata); err != nil {
		return err
	}
	generation := strconv.FormatInt(o.Generation, 10)
	data := map[string]any{"kind": "storage#object", "id": bucket + "/" + o.Name + "/" + generation, "bucket": bucket, "name": o.Name, "generation": generation,
		"metageneration": strconv.FormatInt(o.Metageneration, 10), "contentType": o.ContentType, "storageClass": "STANDARD", "size": strconv.FormatInt(o.Size, 10),
		"crc32c": o.Crc32c, "md5Hash": o.Md5, "timeCreated": o.Created, "updated": o.Updated}
	if len(metadata) > 0 {
		data["metadata"] = metadata
	}
	if strings.HasSuffix(d.event.Type, ".deleted") {
		data["timeDeleted"] = at
	}
	raw, err := json.Marshal(data)
	d.event = Event{Data: raw, ContentType: "application/json", ID: strconv.FormatInt(d.seq, 10), Source: "//storage.googleapis.com/projects/_/buckets/" + bucket,
		SpecVersion: "1.0", Subject: "objects/" + o.Name, Time: at, Type: d.event.Type, Bucket: bucket}
	return err
}

// settle ends a delivery or plans the next attempt.
func (e *Engine) settle(tx *sql.Tx, d *delivery, how Outcome) error {
	now := e.config.Now()
	if how.Busy {
		_, err := tx.Exec("UPDATE gcp_eventarc_deliveries SET attempts=attempts-1, due=? WHERE seq=?", now.Add(busyDelay).UnixMilli(), d.seq)
		return err
	}
	delay := lastDelay
	if d.attempts <= 6 { // The seventh doubling is over the last delay.
		delay = firstDelay << (d.attempts - 1)
	}
	next := now.Add(delay)
	problem := ""
	switch {
	case how.Code == "":
	case d.once:
		problem = "Event " + d.event.ID + " was not delivered: " + how.Problem
	case next.After(d.made.Add(retention)):
		problem = "Event " + d.event.ID + " was not delivered in 24 hours: " + how.Problem
	default:
		problem = "Event " + d.event.ID + " is delivered again at " + rest.Stamp(next) + ": " + how.Problem
		if _, err := tx.Exec("UPDATE gcp_eventarc_deliveries SET attempts=?, due=? WHERE seq=?", d.attempts, next.UnixMilli(), d.seq); err != nil {
			return err
		}
		return e.note(tx, d, how.Code, problem)
	}
	if _, err := tx.Exec("DELETE FROM gcp_eventarc_deliveries WHERE seq=?", d.seq); err != nil {
		return err
	}
	return e.note(tx, d, how.Code, problem)
}

// note stores how the last delivery of a trigger ended.
func (e *Engine) note(tx *sql.Tx, d *delivery, code, problem string) error {
	_, err := tx.Exec("UPDATE gcp_eventarc_triggers SET code=?, problem=? WHERE seq=?", code, problem, d.source)
	return err
}
