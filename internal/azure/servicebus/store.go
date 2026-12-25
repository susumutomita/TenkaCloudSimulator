package servicebus

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/busrule"
)

// The limits of the stored messages. They are the simulator's own and far
// below those of Azure.
const (
	entityMessages = 1000
	entityBytes    = 16 << 20
	totalMessages  = 10_000
	totalBytes     = 64 << 20
	entityHistory  = 10_000
	totalHistory   = 50_000
	ruleWork       = 20_000_000
)

// An entity is a queue, a topic or a subscription. A topic holds only the
// messages that are scheduled; each subscription holds its own copies. Times
// are Unix milliseconds. Deleting the resource deletes everything here.
const schema = `CREATE TABLE IF NOT EXISTS azure_service_bus_entities(
 key TEXT NOT NULL PRIMARY KEY REFERENCES azure_arm_resources(key) ON DELETE CASCADE, next INTEGER NOT NULL, accessed INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS azure_service_bus_messages(
 entity TEXT NOT NULL REFERENCES azure_service_bus_entities(key) ON DELETE CASCADE, sequence INTEGER NOT NULL,
 dead INTEGER NOT NULL CHECK(dead IN (0,1)), scheduled INTEGER NOT NULL, waiting INTEGER NOT NULL CHECK(waiting IN (0,1)),
 enqueued INTEGER NOT NULL, ttl INTEGER NOT NULL, expires INTEGER NOT NULL,
 locked INTEGER NOT NULL DEFAULT 0, lock TEXT NOT NULL DEFAULT '', deliveries INTEGER NOT NULL DEFAULT 0,
 size INTEGER NOT NULL, header TEXT NOT NULL, body BLOB NOT NULL, UNIQUE(entity, sequence));
CREATE INDEX IF NOT EXISTS azure_service_bus_usage ON azure_service_bus_messages(entity, size);
CREATE TABLE IF NOT EXISTS azure_service_bus_history(
 entity TEXT NOT NULL REFERENCES azure_service_bus_entities(key) ON DELETE CASCADE, id TEXT NOT NULL, until INTEGER NOT NULL, PRIMARY KEY(entity, id)) WITHOUT ROWID;`

// entity is a queue, topic or subscription with the settings that its
// messages need.
type entity struct {
	key         string
	name        string
	topic       bool
	status      string
	lock        time.Duration
	ttl         time.Duration
	window      time.Duration
	maximum     int64
	deduplicate bool
	deadExpired bool
	deadFilters bool
	refused     string // why the simulator does not carry its messages
}

// newEntity reads the settings from the resource. A setting that is absent
// has the default of Azure.
func newEntity(r arm.Stored) entity {
	p, _ := r.Document["properties"].(map[string]any)
	flag := func(name string) bool { return p[name] == true }
	period := func(name string, otherwise time.Duration) time.Duration {
		text, _ := p[name].(string)
		if d, ok := arm.Duration(text); ok && d > 0 {
			return d
		}
		return otherwise
	}
	e := entity{key: r.Key, topic: strings.HasSuffix(r.Type, "/topics"), lock: min(period("lockDuration", time.Minute), 5*time.Minute), ttl: period("defaultMessageTimeToLive", math.MaxInt64),
		window: min(period("duplicateDetectionHistoryTimeWindow", 10*time.Minute), 7*24*time.Hour), maximum: 10, deduplicate: flag("requiresDuplicateDetection"),
		deadExpired: flag("deadLetteringOnMessageExpiration"), deadFilters: flag("deadLetteringOnFilterEvaluationExceptions")}
	e.name, _ = r.Document["name"].(string)
	e.status, _ = p["status"].(string)
	if n, ok := p["maxDeliveryCount"].(int64); ok && n > 0 {
		e.maximum = n
	}
	for _, field := range []string{"forwardTo", "forwardDeadLetteredMessagesTo"} {
		if target, _ := p[field].(string); target != "" {
			e.refused = "forwarding"
		}
	}
	if flag("requiresSession") {
		e.refused = "sessions"
	}
	return e
}

// receives and sends report whether the status of the entity allows them.
func (e entity) receives() bool {
	return e.status == "" || e.status == "Active" || e.status == "SendDisabled"
}

func (e entity) sends() bool {
	return e.status == "" || e.status == "Active" || e.status == "ReceiveDisabled"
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

// open adds the row that the messages of an entity belong to.
func open(tx *sql.Tx, key string, now time.Time) error {
	_, err := tx.Exec("INSERT INTO azure_service_bus_entities VALUES(?,1,?) ON CONFLICT(key) DO UPDATE SET accessed=excluded.accessed", key, now.UnixMilli())
	return err
}

func nextSequence(tx *sql.Tx, key string) (int64, error) {
	var next int64
	err := tx.QueryRow("UPDATE azure_service_bus_entities SET next=next+1 WHERE key=? RETURNING next-1", key).Scan(&next)
	return next, err
}

// settle brings a queue or subscription up to date: scheduled messages of a
// queue become active, locks that ended are released, and messages with too
// many deliveries or past their time to live leave the queue.
func settle(tx *sql.Tx, e entity, now time.Time) error {
	at := now.UnixMilli()
	if !e.topic {
		rows, err := tx.Query("SELECT sequence FROM azure_service_bus_messages WHERE entity=? AND waiting=1 AND scheduled<=? ORDER BY scheduled, sequence", e.key, at)
		if err != nil {
			return err
		}
		due, err := integers(rows)
		if err != nil {
			return err
		}
		for _, sequence := range due {
			next, err := nextSequence(tx, e.key)
			if err != nil {
				return err
			}
			if err := one(tx.Exec("UPDATE azure_service_bus_messages SET waiting=0, sequence=? WHERE entity=? AND sequence=?", next, e.key, sequence)); err != nil {
				return err
			}
		}
	}
	if err := bury(tx, e.key, "MaxDeliveryCountExceeded", "Message couldn't be consumed after maximum delivery attempts.", "lock<>'' AND locked<=? AND deliveries>=?", at, e.maximum); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE azure_service_bus_messages SET lock='', locked=0 WHERE entity=? AND lock<>'' AND locked<=?", e.key, at); err != nil {
		return err
	}
	const expired = "waiting=0 AND lock='' AND expires<=?"
	if e.deadExpired {
		return bury(tx, e.key, "TTLExpiredException", "The message expired and was dead-lettered.", expired, at)
	}
	_, err := tx.Exec("DELETE FROM azure_service_bus_messages WHERE entity=? AND dead=0 AND "+expired, append([]any{e.key}, at)...)
	return err
}

// bury moves messages of an entity into its dead-letter queue. The condition
// is a literal of this package.
func bury(tx *sql.Tx, key, reason, description, condition string, args ...any) error {
	rows, err := tx.Query("SELECT sequence FROM azure_service_bus_messages WHERE entity=? AND dead=0 AND "+condition, append([]any{key}, args...)...)
	if err != nil {
		return err
	}
	sequences, err := integers(rows)
	if err != nil {
		return err
	}
	for _, sequence := range sequences {
		var data string
		if err := tx.QueryRow("SELECT header FROM azure_service_bus_messages WHERE entity=? AND sequence=?", key, sequence).Scan(&data); err != nil {
			return err
		}
		m, err := readHeader(data)
		if err != nil {
			return err
		}
		m = dead(m, reason, description)
		header := message{Message: m}.header()
		if err := one(tx.Exec("UPDATE azure_service_bus_messages SET dead=1, lock='', locked=0, header=?, size=length(body)+? WHERE entity=? AND sequence=?", header, len(header), key, sequence)); err != nil {
			return err
		}
	}
	return nil
}

// dead adds the properties that say why a message is in a dead-letter queue.
func dead(m busrule.Message, reason, description string) busrule.Message {
	m.User["deadletterreason"] = busrule.Property{Name: "DeadLetterReason", Value: reason}
	m.User["deadlettererrordescription"] = busrule.Property{Name: "DeadLetterErrorDescription", Value: description}
	return m
}

func integers(rows *sql.Rows) ([]int64, error) {
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func one(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(err, errors.New("a Service Bus write changed an unexpected number of rows"))
	}
	return nil
}

// plan is what a send needs to know about its destination: the queue itself,
// or the subscriptions of a topic with their rules. It is read before the
// rules run, outside a transaction, and checked again when the copies are
// stored.
type plan struct {
	target entity
	stamp  [3]int64
	places []place
}

type place struct {
	entity entity
	rules  []*busrule.Rule // none for a queue
}

func readPlan(tx *sql.Tx, target entity) (*plan, []arm.Stored, error) {
	stamp, err := arm.Stamp(tx, target.key)
	if err != nil {
		return nil, nil, err
	}
	below, err := arm.Tree(tx, target.key)
	return &plan{target: target, stamp: stamp}, below, err
}

// compile sorts the subscriptions and rules below a topic.
func (p *plan) compile(below []arm.Stored) error {
	if !p.target.topic {
		p.places = []place{{entity: p.target}}
		return nil
	}
	at := map[string]int{}
	for _, r := range below {
		if strings.HasSuffix(r.Type, "/subscriptions") {
			at[r.Key] = len(p.places)
			p.places = append(p.places, place{entity: newEntity(r)})
		}
	}
	for _, r := range below {
		if !strings.HasSuffix(r.Type, "/rules") {
			continue
		}
		name, _ := r.Document["name"].(string)
		properties, _ := r.Document["properties"].(map[string]any)
		rule, err := busrule.Compile(name, properties)
		if err != nil {
			return fmt.Errorf("the stored rule %s is not valid: %w", r.Key, err)
		}
		i := at[r.Key[:strings.LastIndex(r.Key, "/rules/")]]
		p.places[i].rules = append(p.places[i].rules, rule)
	}
	return nil
}

// copied is a message for one entity.
type copied struct {
	entity entity
	message
	dead    bool
	waiting bool
}

// route decides which copies of a message are stored. When strict is false,
// too much work in the rules counts as an error of the filter instead of
// ending with busrule.ErrTooMuchWork.
func (p *plan) route(m message, budget *busrule.Budget, strict bool) ([]copied, error) {
	if m.waits() {
		return []copied{{entity: p.target, message: m, waiting: true}}, nil
	}
	var out []copied
	for _, place := range p.places {
		add := func(changed busrule.Message, dead bool) {
			next := message{Message: changed, body: m.body}
			if place.entity.ttl < math.MaxInt64 && (next.TTL == 0 || next.TTL > place.entity.ttl) {
				next.TTL = place.entity.ttl
			}
			out = append(out, copied{entity: place.entity, message: next, dead: dead})
		}
		if place.rules == nil && !p.target.topic {
			add(m.Message, false)
			continue
		}
		plain, failed := false, ""
		for _, rule := range place.rules {
			selected, err := rule.Match(m.Message, budget)
			filter := err != nil
			if err == nil && selected && !rule.Changes() {
				plain = true
				continue
			}
			var changed busrule.Message
			if err == nil && selected {
				changed, err = rule.Apply(m.Message, budget)
				if err == nil {
					err = (message{Message: changed, body: m.body}).check()
				}
			}
			switch {
			case errors.Is(err, busrule.ErrTooMuchWork) && strict:
				return nil, busrule.ErrTooMuchWork
			case err != nil && (!filter || place.entity.deadFilters):
				failed = fmt.Sprintf("Rule %s: %s.", rule.Name, err)
			case err == nil && selected:
				add(changed, false)
			}
		}
		if plain {
			add(m.Message, false)
		}
		if failed != "" {
			copy := m.Copy()
			add(dead(copy, "RuleEvaluationException", failed), true)
		}
	}
	return out, nil
}

// waits reports whether the message is not yet enqueued.
func (m message) waits() bool { return m.Scheduled.After(m.Enqueued) }

// usage counts the stored messages of the entities at or below a key, and of
// all entities under the empty key.
type usage map[string]*struct{ messages, bytes int64 }

func readUsage(tx *sql.Tx, key string) (usage, error) {
	out := usage{}
	for _, q := range []struct {
		query string
		args  []any
	}{{"SELECT '', count(*), coalesce(sum(size),0) FROM azure_service_bus_messages", nil},
		{"SELECT entity, count(*), sum(size) FROM azure_service_bus_messages WHERE entity=? OR entity>? AND entity<? GROUP BY entity", []any{key, key + "/", key + "0"}}} {
		rows, err := tx.Query(q.query, q.args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var entity string
			var u struct{ messages, bytes int64 }
			if err := rows.Scan(&entity, &u.messages, &u.bytes); err != nil {
				rows.Close()
				return nil, err
			}
			out[entity] = &u
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// take counts the copies of one message, or returns the name of what is full
// and counts nothing.
func (u usage) take(copies []copied) string {
	for i, c := range copies {
		size := int64(c.size())
		for _, limit := range []struct {
			key, name       string
			messages, bytes int64
		}{{c.entity.key, c.entity.name, entityMessages, entityBytes}, {"", "simulator", totalMessages, totalBytes}} {
			if u[limit.key] == nil {
				u[limit.key] = &struct{ messages, bytes int64 }{}
			}
			if t := u[limit.key]; t.messages+1 > limit.messages || t.bytes+size > limit.bytes {
				u.release(copies[:i])
				return limit.name
			}
		}
		u[c.entity.key].messages++
		u[c.entity.key].bytes += size
		u[""].messages++
		u[""].bytes += size
	}
	return ""
}

func (u usage) release(copies []copied) {
	for _, c := range copies {
		for _, key := range []string{c.entity.key, ""} {
			u[key].messages--
			u[key].bytes -= int64(c.size())
		}
	}
}

// sweep settles every entity that has expired messages, so that an idle queue
// does not hold the space of the others.
func sweep(tx *sql.Tx, now time.Time) error {
	rows, err := tx.Query("SELECT DISTINCT entity FROM azure_service_bus_messages WHERE dead=0 AND waiting=0 AND expires<=? AND locked<=?", now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return err
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, key := range keys {
		r, err := arm.Read(tx, key)
		if err == nil {
			err = settle(tx, newEntity(r), now)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var errChanged = errors.New("the entity changed while the rules ran")

// put stores messages with the copies that route found for them. For the
// scheduled messages of a topic, waiting has the sequence number of each: the
// message leaves the topic when its copies are stored, and one that does not
// fit stays there with those behind it.
func (h *Handler) put(ctx context.Context, p *plan, messages []message, copies [][]copied, waiting []int64) (stored int, err error) {
	err = h.within(ctx, func(tx *sql.Tx) error {
		stamp, err := arm.Stamp(tx, p.target.key)
		if err != nil {
			return err
		}
		if stamp != p.stamp {
			return errChanged
		}
		now := h.now()
		if err := open(tx, p.target.key, now); err != nil {
			return err
		}
		used, err := readUsage(tx, p.target.key)
		if err != nil {
			return err
		}
		swept := false
		for i, m := range messages {
			if waiting == nil && p.target.deduplicate {
				repeated, err := remember(tx, p.target, m, now)
				if err != nil {
					return err
				}
				if repeated {
					continue
				}
			}
			full := used.take(copies[i])
			if full != "" && !swept {
				// Expired messages must not keep a new one out.
				swept = true
				for _, place := range p.places {
					if err := settle(tx, place.entity, now); err != nil {
						return err
					}
				}
				if err := sweep(tx, now); err != nil {
					return err
				}
				if used, err = readUsage(tx, p.target.key); err != nil {
					return err
				}
				full = used.take(copies[i])
			}
			if full != "" {
				if waiting != nil {
					return nil
				}
				return because("Full", refuse(403, "The quota of %s has been exceeded: the simulator keeps %d messages and %d MiB for a queue or subscription, and %d messages and %d MiB in total.",
					full, entityMessages, entityBytes>>20, totalMessages, totalBytes>>20))
			}
			if waiting != nil {
				result, err := tx.Exec("DELETE FROM azure_service_bus_messages WHERE entity=? AND sequence=? AND waiting=1", p.target.key, waiting[i])
				if err != nil {
					return err
				}
				if n, err := result.RowsAffected(); err != nil || n == 0 {
					return errors.Join(err, errChanged) // another request has moved it
				}
			}
			for _, c := range copies[i] {
				if err := insert(tx, c, now); err != nil {
					return err
				}
			}
			stored++
		}
		return nil
	})
	return stored, err
}

func insert(tx *sql.Tx, c copied, now time.Time) error {
	if c.entity.key == "" {
		return errors.New("a message has no entity")
	}
	if _, err := tx.Exec("INSERT OR IGNORE INTO azure_service_bus_entities VALUES(?,1,?)", c.entity.key, now.UnixMilli()); err != nil {
		return err
	}
	sequence, err := nextSequence(tx, c.entity.key)
	if err != nil {
		return err
	}
	from, scheduled := c.Enqueued, int64(0)
	if !c.Scheduled.IsZero() {
		scheduled = c.Scheduled.UnixMilli()
	}
	if c.waiting {
		from = c.Scheduled
	}
	expires, ttl := int64(math.MaxInt64), int64(0)
	if c.TTL > 0 {
		ttl = max(c.TTL.Milliseconds(), 1)
		if ttl < math.MaxInt64-from.UnixMilli() {
			expires = from.UnixMilli() + ttl
		}
	}
	return one(tx.Exec("INSERT INTO azure_service_bus_messages(entity,sequence,dead,scheduled,waiting,enqueued,ttl,expires,size,header,body) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		c.entity.key, sequence, c.dead, scheduled, c.waiting, from.UnixMilli(), ttl, expires, c.size(), c.header(), nonNil(c.body)))
}

func nonNil(body []byte) []byte {
	if body == nil {
		return []byte{}
	}
	return body
}

// remember records the message ID and reports whether the history of the
// entity already has it.
func remember(tx *sql.Tx, e entity, m message, now time.Time) (bool, error) {
	at := now.UnixMilli()
	if _, err := tx.Exec("DELETE FROM azure_service_bus_history WHERE entity=? AND until<=?", e.key, at); err != nil {
		return false, err
	}
	result, err := tx.Exec("INSERT OR IGNORE INTO azure_service_bus_history VALUES(?,?,?)", e.key, m.Text[busrule.MessageID], at+e.window.Milliseconds())
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err == nil, err
	}
	var own, all int64
	if err := tx.QueryRow("SELECT (SELECT count(*) FROM azure_service_bus_history WHERE entity=?), (SELECT count(*) FROM azure_service_bus_history)", e.key).Scan(&own, &all); err != nil {
		return false, err
	}
	if all > totalHistory {
		result, err := tx.Exec("DELETE FROM azure_service_bus_history WHERE until<=?", at)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		all -= n
	}
	if own > entityHistory || all > totalHistory {
		return false, because("Full", refuse(403, "The duplicate detection history is full: the simulator remembers %d message IDs for an entity and %d in total.", entityHistory, totalHistory))
	}
	return false, nil
}

// delivery is a message that a receiver gets.
type delivery struct {
	message
	sequence   int64
	deliveries int64
	token      string
	locked     time.Time
}

// take removes or locks the first message. Without one, it returns the time
// when the next one can become available: at the end of a schedule or a lock,
// or in the dead-letter queue when a message expires.
func take(tx *sql.Tx, e entity, fromDead, lock bool, now time.Time) (*delivery, time.Time, error) {
	d := &delivery{}
	var header string
	var enqueued, scheduled, ttl int64
	err := tx.QueryRow("SELECT sequence, enqueued, scheduled, ttl, deliveries, header, body FROM azure_service_bus_messages WHERE entity=? AND dead=? AND waiting=0 AND lock='' ORDER BY sequence LIMIT 1", e.key, fromDead).
		Scan(&d.sequence, &enqueued, &scheduled, &ttl, &d.deliveries, &header, &d.body)
	if errors.Is(err, sql.ErrNoRows) {
		var next sql.NullInt64
		err := tx.QueryRow("SELECT min(CASE WHEN waiting=1 THEN scheduled WHEN lock<>'' THEN locked ELSE expires END) FROM azure_service_bus_messages WHERE entity=? AND (waiting=1 OR lock<>'' OR ? AND dead=0)", e.key, fromDead).Scan(&next)
		if err != nil || !next.Valid {
			return nil, time.Time{}, err
		}
		return nil, time.UnixMilli(next.Int64).UTC(), nil
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if d.Message, err = readHeader(header); err != nil {
		return nil, time.Time{}, err
	}
	d.deliveries++
	d.Enqueued, d.TTL = time.UnixMilli(enqueued).UTC(), milliseconds(ttl)
	if scheduled > 0 {
		d.Scheduled = time.UnixMilli(scheduled).UTC()
	}
	if !lock {
		return d, time.Time{}, one(tx.Exec("DELETE FROM azure_service_bus_messages WHERE entity=? AND sequence=?", e.key, d.sequence))
	}
	d.token, d.locked = identifier(true), now.Add(e.lock)
	return d, time.Time{}, one(tx.Exec("UPDATE azure_service_bus_messages SET lock=?, locked=?, deliveries=? WHERE entity=? AND sequence=?", d.token, d.locked.UnixMilli(), d.deliveries, e.key, d.sequence))
}

const maxDuration = time.Duration(math.MaxInt64)

func milliseconds(n int64) time.Duration {
	return time.Duration(min(n, int64(maxDuration/time.Millisecond))) * time.Millisecond
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// identifier is a new random UUID, or its digits only.
func identifier(dashes bool) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	if !dashes {
		return fmt.Sprintf("%x", b)
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// locate finds the message that a receiver holds under a lock, after settle has
// taken away the locks that ended. The reference is its sequence number or its
// message ID.
func locate(tx *sql.Tx, e entity, fromDead bool, reference, token string) (int64, error) {
	lost := refuse(404, "No message was found for the specified lock token. The lock has expired, or the message has been removed.")
	if len(token) != 36 {
		return 0, lost
	}
	var sequence int64
	var header string
	err := tx.QueryRow("SELECT sequence, header FROM azure_service_bus_messages WHERE entity=? AND dead=? AND lock=?", e.key, fromDead, strings.ToLower(token)).Scan(&sequence, &header)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, lost
	}
	if err != nil {
		return 0, err
	}
	m, err := readHeader(header)
	if err != nil {
		return 0, err
	}
	if reference != itoa(sequence) && reference != m.Text[busrule.MessageID] {
		return 0, lost
	}
	return sequence, nil
}
