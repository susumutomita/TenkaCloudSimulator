package eventgrid

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/eventfilter"
)

// The limits of the stored events. They are the simulator's own and far below
// those of Azure.
const (
	subscriptionEvents = 5000
	subscriptionBytes  = 16 << 20
	totalEvents        = 20_000
	totalBytes         = 64 << 20
	filterWork         = 20_000_000
)

// Every event subscription holds its own copy of an event, in the schema that
// it delivers. An event is available when it can be received or pushed: a lock
// or a retry moves that time. Times are Unix milliseconds. Deleting the event
// subscription, its topic or its namespace deletes the events.
const schema = `CREATE TABLE IF NOT EXISTS azure_event_grid_events(
 sequence INTEGER PRIMARY KEY AUTOINCREMENT, subscription TEXT NOT NULL REFERENCES azure_arm_resources(key) ON DELETE CASCADE,
 push INTEGER NOT NULL CHECK(push IN (0,1)), id TEXT NOT NULL, published INTEGER NOT NULL, expires INTEGER NOT NULL,
 available INTEGER NOT NULL, token TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
 outcome TEXT NOT NULL DEFAULT '', attempted INTEGER NOT NULL DEFAULT 0, buried INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL DEFAULT '',
 size INTEGER NOT NULL, event BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS azure_event_grid_usage ON azure_event_grid_events(subscription, size);
CREATE INDEX IF NOT EXISTS azure_event_grid_locks ON azure_event_grid_events(subscription, token);
CREATE INDEX IF NOT EXISTS azure_event_grid_due ON azure_event_grid_events(push, available);`

// subscription is an event subscription with the settings that its events need.
type subscription struct {
	key, name  string
	push       bool
	cloud      bool
	filter     *eventfilter.Filter
	ttl, lock  time.Duration
	maximum    int64
	properties map[string]any
}

// newSubscription reads a stored event subscription. The resource catalog has
// checked its values and has filled in the defaults.
func newSubscription(r arm.Stored) (subscription, error) {
	s := subscription{key: r.Key, push: !strings.HasPrefix(r.Type, "microsoft.eventgrid/namespaces/")}
	s.name, _ = r.Document["name"].(string)
	s.properties, _ = r.Document["properties"].(map[string]any)
	s.cloud = s.properties["eventDeliverySchema"] != "EventGridSchema"
	filter := object(s.properties, "filter")
	if s.push {
		policy := object(s.properties, "retryPolicy")
		minutes, _ := policy["eventTimeToLiveInMinutes"].(int64)
		s.ttl = time.Duration(minutes) * time.Minute
		s.maximum, _ = policy["maxDeliveryAttempts"].(int64)
	} else {
		filter = object(s.properties, "filtersConfiguration")
		queue := object(object(s.properties, "deliveryConfiguration"), "queue")
		seconds, _ := queue["receiveLockDurationInSeconds"].(int64)
		s.lock = time.Duration(seconds) * time.Second
		s.maximum, _ = queue["maxDeliveryCount"].(int64)
		text, _ := queue["eventTimeToLive"].(string)
		s.ttl, _ = arm.Duration(text)
	}
	if s.ttl <= 0 || s.maximum <= 0 || !s.push && s.lock <= 0 {
		return s, fmt.Errorf("the stored event subscription %s has no valid limits", r.Key)
	}
	var err error
	if s.filter, err = eventfilter.Compile(filter, !s.push); err != nil {
		err = fmt.Errorf("the stored filter of the event subscription %s is not valid: %w", r.Key, err)
	}
	return s, err
}

func object(parent map[string]any, name string) map[string]any {
	child, _ := parent[name].(map[string]any)
	return child
}

func (h *Handler) now() time.Time { return h.cfg.Now().UTC().Truncate(time.Millisecond) }

// within runs do in a transaction and commits it when do succeeds.
func (h *Handler) within(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// stored is one copy of an event for an event subscription.
type stored struct {
	to   subscription
	body []byte
}

// publish hands the events to the event subscriptions that select them. The
// filters run outside a transaction, so the topic is checked again when the
// copies are stored.
func (h *Handler) publish(ctx context.Context, find func(*sql.Tx) (string, map[string]any, error), read func(id string, topic map[string]any) ([]event, error)) error {
	var events []event
	for attempt := 0; ; attempt++ {
		var key string
		var topic map[string]any
		var stamp [3]int64
		var below []arm.Stored
		if err := h.within(ctx, func(tx *sql.Tx) (err error) {
			if key, topic, err = find(tx); err != nil {
				return err
			}
			if stamp, err = arm.Stamp(tx, key); err == nil {
				below, err = arm.Tree(tx, key)
			}
			return err
		}); err != nil {
			return err
		}
		if events == nil {
			id, _ := topic["id"].(string)
			var err error
			if events, err = read(id, topic); err != nil {
				return err
			}
		}
		copies, err := route(events, below)
		if err != nil {
			return err
		}
		changed := false
		err = h.within(ctx, func(tx *sql.Tx) error {
			now, err := arm.Stamp(tx, key)
			if changed = now != stamp; changed || err != nil {
				return err
			}
			return h.store(tx, copies)
		})
		if err != nil || !changed {
			if err == nil && len(copies) > 0 {
				h.changed()
			}
			return err
		}
		if attempt == 3 {
			return refuse(503, "ServiceUnavailable", "The event subscriptions of the topic change too often. Try again.")
		}
	}
}

// route finds the copies of the events.
func route(events []event, below []arm.Stored) ([]stored, error) {
	budget := eventfilter.Budget(filterWork)
	outputs := make([][2][]byte, len(events))
	var copies []stored
	for _, r := range below {
		s, err := newSubscription(r)
		if err != nil {
			return nil, err
		}
		schema := 0
		if s.cloud {
			schema = 1
		}
		for i, e := range events {
			selected, err := s.filter.Match(e.filter, &budget)
			if err != nil {
				return nil, refuse(429, "TooManyRequests", "The filters of the event subscriptions need too much work for these events. Send fewer events in a request.")
			}
			if !selected {
				continue
			}
			if outputs[i][schema] == nil {
				if outputs[i][schema], err = e.output(s.cloud); err != nil {
					return nil, err
				}
			}
			copies = append(copies, stored{s, outputs[i][schema]})
		}
	}
	return copies, nil
}

// store checks the limits and stores the copies, all of them or none.
func (h *Handler) store(tx *sql.Tx, copies []stored) error {
	now := h.now().UnixMilli()
	// Events that ended must not keep new ones out.
	if _, err := tx.Exec("DELETE FROM azure_event_grid_events WHERE push=0 AND expires<=?", now); err != nil {
		return err
	}
	type use struct{ events, bytes int64 }
	used := map[string]*use{}
	count := func(key, query string, args ...any) (*use, error) {
		u := &use{}
		err := tx.QueryRow("SELECT count(*), coalesce(sum(size),0) FROM azure_event_grid_events"+query, args...).Scan(&u.events, &u.bytes)
		used[key] = u
		return u, err
	}
	all, err := count("", "")
	if err != nil {
		return err
	}
	for _, c := range copies {
		own := used[c.to.key]
		if own == nil {
			if own, err = count(c.to.key, " WHERE subscription=?", c.to.key); err != nil {
				return err
			}
		}
		size := int64(len(c.body))
		full := ""
		if all.events++; all.events > totalEvents || all.bytes+size > totalBytes {
			full = "The simulator"
		}
		if own.events++; own.events > subscriptionEvents || own.bytes+size > subscriptionBytes {
			full = "The event subscription " + c.to.name
		}
		if full != "" {
			return refuse(429, "TooManyRequests", "%s is full, so no event of the request was accepted. The simulator keeps %d events and %d MiB for an event subscription, and %d events and %d MiB in total.",
				full, subscriptionEvents, subscriptionBytes>>20, totalEvents, totalBytes>>20)
		}
		all.bytes += size
		own.bytes += size
	}
	insert, err := tx.Prepare("INSERT INTO azure_event_grid_events(subscription,push,id,published,expires,available,size,event) VALUES(?,?,?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, c := range copies {
		if _, err := insert.Exec(c.to.key, c.to.push, identifier(), now, now+c.to.ttl.Milliseconds(), now, len(c.body), c.body); err != nil {
			return err
		}
	}
	return nil
}

// identifier is a random UUID.
func identifier() string {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type brokerProperties struct {
	LockToken     string `json:"lockToken"`
	DeliveryCount int64  `json:"deliveryCount"`
}

// received is an event that a subscriber gets.
type received struct {
	Broker brokerProperties `json:"brokerProperties"`
	Event  json.RawMessage  `json:"event"`
}

// settle deletes the events of a queue subscription that expired, or that were
// delivered as often as allowed. Azure would dead-letter them, which needs a
// managed identity here.
func settle(tx *sql.Tx, s subscription, now time.Time) error {
	at := now.UnixMilli()
	_, err := tx.Exec("DELETE FROM azure_event_grid_events WHERE subscription=? AND (expires<=? OR attempts>=? AND available<=?)", s.key, at, s.maximum, at)
	return err
}

// take locks the first available events. Without one, it returns the time when
// the next can become available.
func take(tx *sql.Tx, s subscription, limit int, now time.Time) ([]received, time.Time, error) {
	if err := settle(tx, s, now); err != nil {
		return nil, time.Time{}, err
	}
	rows, err := tx.Query("SELECT sequence, attempts, event FROM azure_event_grid_events WHERE subscription=? AND available<=? ORDER BY sequence LIMIT ?", s.key, now.UnixMilli(), limit)
	if err != nil {
		return nil, time.Time{}, err
	}
	var out []received
	var sequences []int64
	size := 0
	for rows.Next() {
		var sequence int64
		var r received
		var body []byte
		if err := rows.Scan(&sequence, &r.Broker.DeliveryCount, &body); err != nil {
			rows.Close()
			return nil, time.Time{}, err
		}
		if size += len(body); len(out) > 0 && size > maxEvent {
			break // the rest comes with the next request
		}
		r.Event, r.Broker.LockToken = body, identifier()
		r.Broker.DeliveryCount++
		out, sequences = append(out, r), append(sequences, sequence)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, time.Time{}, err
	}
	for i, r := range out {
		if _, err := tx.Exec("UPDATE azure_event_grid_events SET token=?, attempts=?, available=? WHERE sequence=?", r.Broker.LockToken, r.Broker.DeliveryCount, now.Add(s.lock).UnixMilli(), sequences[i]); err != nil {
			return nil, time.Time{}, err
		}
	}
	var next sql.NullInt64
	if len(out) == 0 {
		err = tx.QueryRow("SELECT min(available) FROM azure_event_grid_events WHERE subscription=?", s.key).Scan(&next)
	}
	if err != nil || !next.Valid {
		return out, time.Time{}, err
	}
	return out, time.UnixMilli(next.Int64), nil
}

// settlement says when the events of the lock tokens become available again,
// and whether they stay locked until then. Without a time they are deleted.
type settlement struct {
	until func(s subscription, now time.Time) time.Time
	keep  bool
}

type failedToken struct {
	LockToken string `json:"lockToken"`
	Error     struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type settled struct {
	Failed    []failedToken `json:"failedLockTokens"`
	Succeeded []string      `json:"succeededLockTokens"`
}

// finish applies the settlement to each event whose lock is still held.
func finish(tx *sql.Tx, s subscription, tokens []string, how settlement, now time.Time) (settled, error) {
	out := settled{Failed: []failedToken{}, Succeeded: []string{}}
	for _, token := range tokens {
		const held = " WHERE subscription=? AND token=? AND token<>'' AND available>?"
		var result sql.Result
		var err error
		if how.until == nil {
			result, err = tx.Exec("DELETE FROM azure_event_grid_events"+held, s.key, token, now.UnixMilli())
		} else {
			result, err = tx.Exec("UPDATE azure_event_grid_events SET available=?, token=CASE WHEN ? THEN token ELSE '' END"+held, how.until(s, now).UnixMilli(), how.keep, s.key, token, now.UnixMilli())
		}
		if err != nil {
			return out, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return out, err
		}
		if n == 1 {
			out.Succeeded = append(out.Succeeded, token)
			continue
		}
		f := failedToken{LockToken: token}
		f.Error.Code, f.Error.Message = "BadToken", "The lock token is not valid: the lock ended, or the event was settled."
		out.Failed = append(out.Failed, f)
	}
	return out, nil
}
