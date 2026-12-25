package eventgrid

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
)

const (
	atOnce    = 4                // deliveries at a time
	lease     = 30 * time.Second // after a stop, a delivery that was not finished runs again
	keepDead  = 4 * time.Hour    // how long an unavailable container keeps an event here
	retryDead = time.Minute
	idle      = time.Minute
)

// retries is the documented schedule after each failed attempt; the last step
// repeats. Azure adds some randomness, which the simulator does not.
var retries = []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute, time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour}

// atLeast is the documented shortest delay after an outcome.
var atLeast = map[string]time.Duration{"NotFound": 5 * time.Minute, "Unauthorized": 5 * time.Minute, "Disabled": 5 * time.Minute, "Full": 5 * time.Minute, "TimedOut": 2 * time.Minute, "Busy": 30 * time.Second}

// final are the outcomes after which a new attempt is useless.
var final = []string{"BadRequest", "PayloadTooLarge", "Forbidden", "SessionQueueNotSupported"}

func pause(attempts int64, outcome string) time.Duration {
	step := retries[min(max(attempts-1, 0), int64(len(retries)-1))]
	return max(step, atLeast[outcome])
}

// delivery is an event on its way to the destination of its subscription.
type delivery struct {
	subscription
	sequence, attempts           int64
	id, outcome, reason          string
	published, attempted, buried int64
	body                         []byte
}

// Run delivers the events of the topics until ctx ends.
func (h *Handler) Run(ctx context.Context) {
	for ctx.Err() == nil {
		wake := h.signal()
		next, err := h.push(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("the delivery of Event Grid events failed and will be repeated", "error", err)
			}
			next = h.now().Add(time.Second)
		}
		wait := idle
		if !next.IsZero() {
			wait = min(wait, next.Sub(h.now()))
		}
		if wait <= 0 {
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// push delivers the first events that are due, and returns the time when the
// next is due.
func (h *Handler) push(ctx context.Context) (time.Time, error) {
	var due []*delivery
	var next sql.NullInt64
	err := h.within(ctx, func(tx *sql.Tx) (err error) {
		due, err = claim(tx, h.now())
		if err == nil {
			err = tx.QueryRow("SELECT min(available) FROM azure_event_grid_events WHERE push=1").Scan(&next)
		}
		return err
	})
	if err != nil {
		return time.Time{}, err
	}
	failures := make([]error, len(due))
	var group sync.WaitGroup
	for i, d := range due {
		group.Go(func() {
			defer func() {
				if defect := recover(); defect != nil {
					// It must stop neither the process nor the other events, and
					// must not come back after a restart.
					slog.Error("an Event Grid event was dropped because its delivery panicked", "subscription", d.key, "event", d.id, "panic", defect)
					failures[i] = h.forget(ctx, d)
				}
			}()
			failures[i] = h.attempt(ctx, d)
		})
	}
	group.Wait()
	if err := errors.Join(failures...); err != nil {
		return time.Time{}, err
	}
	switch {
	case len(due) > 0:
		return h.now(), nil // another may be due already
	case next.Valid:
		return time.UnixMilli(next.Int64), nil
	}
	return time.Time{}, nil
}

// claim takes the events that are due out of the reach of the next claim. An
// event whose time to live ended is dead-lettered instead of delivered; that is
// looked at only here, as in Azure.
func claim(tx *sql.Tx, now time.Time) ([]*delivery, error) {
	rows, err := tx.Query("SELECT sequence, subscription, id, published, expires, attempts, outcome, attempted, buried, reason, event FROM azure_event_grid_events WHERE push=1 AND available<=? ORDER BY available, sequence LIMIT ?", now.UnixMilli(), atOnce)
	if err != nil {
		return nil, err
	}
	var due []*delivery
	for rows.Next() {
		d := &delivery{}
		var expires int64
		if err := rows.Scan(&d.sequence, &d.key, &d.id, &d.published, &expires, &d.attempts, &d.outcome, &d.attempted, &d.buried, &d.reason, &d.body); err != nil {
			rows.Close()
			return nil, err
		}
		switch {
		case d.buried != 0:
		case expires <= now.UnixMilli():
			d.buried, d.reason = now.UnixMilli(), "TimeToLiveExceeded"
		default:
			d.attempts, d.attempted = d.attempts+1, now.UnixMilli()
		}
		due = append(due, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var ready []*delivery
	for _, d := range due {
		r, err := arm.Read(tx, d.key)
		if err == nil {
			d.subscription, err = newSubscription(r)
		}
		if err != nil {
			// The events of the other event subscriptions must not wait for it.
			slog.Error("an Event Grid event waits because its event subscription cannot be read", "event", d.id, "error", err)
			_, err = tx.Exec("UPDATE azure_event_grid_events SET available=? WHERE sequence=?", now.Add(idle).UnixMilli(), d.sequence)
		} else {
			ready = append(ready, d)
			_, err = tx.Exec("UPDATE azure_event_grid_events SET available=?, attempts=?, attempted=?, buried=?, reason=? WHERE sequence=?", now.Add(lease).UnixMilli(), d.attempts, d.attempted, d.buried, d.reason, d.sequence)
		}
		if err != nil {
			return nil, err
		}
	}
	return ready, nil
}

// attempt delivers or dead-letters one event and records what happened.
func (h *Handler) attempt(ctx context.Context, d *delivery) error {
	if d.buried == 0 {
		outcome, err := h.deliver(ctx, d)
		if err != nil {
			return err // the lease ends and the event is tried again
		}
		if outcome == "" {
			return h.forget(ctx, d)
		}
		d.outcome = outcome
		now := h.now()
		switch {
		case d.attempts >= d.maximum:
			d.reason = "MaxDeliveryAttemptsExceeded"
		case slices.Contains(final, outcome):
			d.reason = "NotRetried"
		default:
			return h.defers(ctx, d, now.Add(pause(d.attempts, outcome)))
		}
		d.buried = now.UnixMilli()
	}
	status := http.StatusNotFound
	if container := d.container(); container != "" {
		status = h.bury(ctx, d, container)
	}
	if status >= 300 && ctx.Err() != nil {
		return ctx.Err()
	}
	now := h.now()
	if (status >= 500 || status == http.StatusTooManyRequests || status == http.StatusConflict) && now.UnixMilli()-d.buried < keepDead.Milliseconds() {
		return h.defers(ctx, d, now.Add(retryDead))
	}
	if status >= 300 {
		slog.Warn("an Event Grid event was dropped", "subscription", d.key, "event", d.id, "reason", d.reason, "outcome", d.outcome, "deadLetterStatus", status)
	}
	return h.forget(ctx, d)
}

// The event is gone when the event subscription was deleted meanwhile, so
// neither of these minds a missing row. Both also run when the process stops,
// because the delivery has happened.
func (h *Handler) forget(ctx context.Context, d *delivery) error {
	return h.within(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		_, err := tx.Exec("DELETE FROM azure_event_grid_events WHERE sequence=?", d.sequence)
		return err
	})
}

func (h *Handler) defers(ctx context.Context, d *delivery, until time.Time) error {
	return h.within(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE azure_event_grid_events SET available=?, outcome=?, buried=?, reason=? WHERE sequence=?", until.UnixMilli(), d.outcome, d.buried, d.reason, d.sequence)
		return err
	})
}

// deliver sends the event to its destination. The outcome is empty on success.
func (h *Handler) deliver(ctx context.Context, d *delivery) (string, error) {
	destination := object(d.properties, "destination")
	settings := object(destination, "properties")
	id, _ := settings["resourceId"].(string)
	if destination["endpointType"] != "StorageQueue" {
		header, err := d.header(settings)
		if err != nil {
			slog.Warn("an Event Grid event cannot be a Service Bus message", "subscription", d.key, "event", d.id, "error", err)
			return "BadRequest", nil
		}
		return h.cfg.Bus(ctx, strings.ToLower(id), header, d.body)
	}
	queue, _ := settings["queueName"].(string)
	message := "<QueueMessage><MessageText>" + base64.StdEncoding.EncodeToString(d.body) + "</MessageText></QueueMessage>"
	path := "/" + url.PathEscape(account(id)) + "/" + url.PathEscape(queue) + "/messages"
	if ttl, set := settings["queueMessageTimeToLiveInSeconds"].(int64); set {
		path += "?messagettl=" + strconv.FormatInt(ttl, 10)
	}
	status, err := h.storage(ctx, "azure-queue", http.MethodPost, path, []byte(message), nil)
	return outcomeOf(status), err
}

func account(id string) string { return id[strings.LastIndex(id, "/")+1:] }

// outcomeOf names the documented outcome of a status.
func outcomeOf(status int) string {
	switch {
	case status < 300:
		return ""
	case status == 401:
		return "Unauthorized"
	case status == 403:
		return "Forbidden"
	case status == 404:
		return "NotFound"
	case status == 408:
		return "TimedOut"
	case status == 409:
		return "Full" // the queue holds as much as the simulator allows
	case status == 413:
		return "PayloadTooLarge"
	case status < 500:
		return "BadRequest"
	}
	return "Busy"
}

func (h *Handler) storage(ctx context.Context, service, method, path string, body []byte, header http.Header) (int, error) {
	r, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	for name, values := range header {
		r.Header[name] = values
	}
	r.Header.Set("X-Ms-Version", "2023-11-03")
	return h.cfg.Storage(service, r), nil
}

// header has the properties of the Service Bus message.
func (d *delivery) header(settings map[string]any) (http.Header, error) {
	var event map[string]json.RawMessage
	if err := json.Unmarshal(d.body, &event); err != nil {
		return nil, err
	}
	text := func(name string) string {
		value, _ := decode(event[name]).(string)
		return value
	}
	user := map[string]string{"aeg-subscription-name": d.name, "aeg-delivery-count": strconv.FormatInt(d.attempts, 10), "aeg-event-type": "Notification",
		"aeg-metadata-version": text("metadataVersion"), "aeg-data-version": text("dataVersion"), "aeg-output-event-id": text("id")}
	if d.cloud {
		user["aeg-metadata-version"] = text("specversion")
		delete(user, "aeg-data-version") // documented as absent
	}
	broker := map[string]string{"MessageId": d.id}
	mappings, _ := settings["deliveryAttributeMappings"].([]any)
	for _, value := range mappings {
		mapping, _ := value.(map[string]any)
		name, _ := mapping["name"].(string)
		properties := object(mapping, "properties")
		content, _ := properties["value"].(string)
		if mapping["type"] == "Dynamic" {
			field, _ := properties["sourceField"].(string)
			var found bool
			var err error
			if content, found, err = d.field(event, field); err != nil {
				return nil, err
			} else if !found {
				continue // the event has nothing to send
			}
		}
		if len(content) > maxAttribute {
			return nil, fmt.Errorf("the delivery attribute %s has more than %d bytes", name, maxAttribute)
		}
		if at := slices.IndexFunc(brokerNames, func(known string) bool { return strings.EqualFold(known, name) }); at >= 0 {
			broker[brokerNames[at]] = content
		} else {
			user[name] = content
		}
	}
	data, err := encode(broker)
	header := http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Brokerproperties": {string(data)}}
	for name, value := range user {
		if data, failure := encode(value); failure != nil {
			err = failure
		} else {
			header.Set(name, string(data))
		}
	}
	return header, err
}

// brokerNames are the message properties that a delivery attribute can set.
var brokerNames = []string{"MessageId", "PartitionKey", "SessionId", "CorrelationId", "Label", "ReplyTo", "ReplyToSessionId", "To", "ViaPartitionKey"}

// field returns the text of a member such as subject or data.color.
func (d *delivery) field(event map[string]json.RawMessage, path string) (string, bool, error) {
	parts := strings.Split(path, ".")
	name := parts[0]
	if d.cloud && event[name] == nil {
		// The event was published in the Event Grid schema.
		if other := map[string]string{"topic": "source", "eventType": "type", "eventTime": "time", "dataVersion": "dataversion"}[name]; other != "" {
			name = other
		}
	}
	if event[name] == nil {
		return "", false, nil
	}
	value := decode(event[name])
	for _, part := range parts[1:] {
		members, _ := value.(map[string]any)
		value = members[part]
	}
	switch v := value.(type) {
	case nil:
		return "", false, nil
	case string:
		return v, true, nil
	case bool, json.Number:
		return fmt.Sprint(v), true, nil
	}
	data, err := encode(value)
	return string(data), true, err
}

func (d *delivery) container() string {
	settings := object(object(d.properties, "deadLetterDestination"), "properties")
	name, _ := settings["blobContainerName"].(string)
	id, _ := settings["resourceId"].(string)
	if name == "" || id == "" {
		return ""
	}
	return "/" + url.PathEscape(account(id)) + "/" + url.PathEscape(name)
}

// bury writes the event with what happened to it into the container, and
// returns the status of Blob Storage.
func (h *Handler) bury(ctx context.Context, d *delivery, container string) int {
	at := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.0000000Z") }
	event := map[string]json.RawMessage{}
	err := json.Unmarshal(d.body, &event)
	for name, value := range map[string]any{"deadLetterReason": d.reason, "deliveryAttempts": d.attempts, "lastDeliveryOutcome": d.outcome, "publishTime": at(d.published), "lastDeliveryAttemptTime": at(d.attempted)} {
		if d.attempted == 0 && strings.HasPrefix(name, "lastDelivery") {
			continue
		}
		if d.cloud {
			name = strings.ToLower(name)
		}
		if data, failure := encode(value); failure != nil {
			err = failure
		} else {
			event[name] = data
		}
	}
	data, failure := encode([]any{event})
	if err = errors.Join(err, failure); err != nil {
		slog.Error("an Event Grid event cannot be a dead letter", "subscription", d.key, "event", d.id, "error", err)
		return http.StatusBadRequest
	}
	buried := time.UnixMilli(d.buried).UTC()
	path := fmt.Sprintf("%s/%s/%d/%d/%d/%d/%s.json", container, strings.ToUpper(d.name), buried.Year(), int(buried.Month()), buried.Day(), buried.Hour(), d.id)
	status, err := h.storage(ctx, "azure", http.MethodPut, path, data, http.Header{"X-Ms-Blob-Type": {"BlockBlob"}, "Content-Type": {"application/json"}})
	if err != nil {
		return http.StatusBadRequest
	}
	return status
}
