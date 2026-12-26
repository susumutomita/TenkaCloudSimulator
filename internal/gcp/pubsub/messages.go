package pubsub

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// message is a PubsubMessage that a publisher gives.
type message struct {
	Data        rest.Bytes `json:"data"`
	Attributes  rest.Texts `json:"attributes"`
	OrderingKey string     `json:"orderingKey"`
}

func (m *message) bytes() int {
	n := len(m.Data) + len(m.OrderingKey)
	for key, value := range m.Attributes {
		n += len(key) + len(value)
	}
	return n
}

// stored is how many bytes the message takes in the state file. JSON writes some
// characters of an attribute as six.
func (m *message) stored() int {
	attributes, _ := json.Marshal(m.Attributes) // It is a map of texts.
	return len(m.Data) + len(m.OrderingKey) + len(attributes)
}

const whyMessage = "a published message has data, attributes and an orderingKey. The service sets the ID and the time."

func checkMessages(messages []message) error {
	if len(messages) == 0 || len(messages) > maxBatch {
		return rest.Invalid("A publish request must have from 1 to %d messages.", maxBatch)
	}
	total := 0
	for i := range messages {
		m := &messages[i]
		switch total += m.bytes(); {
		case total > maxPublish:
			return rest.Invalid("The messages of a publish request are larger than %d bytes.", maxPublish)
		case len(m.Data) == 0 && len(m.Attributes) == 0:
			return rest.Invalid("Message %d must have data or at least one attribute.", i)
		case len(m.Attributes) > maxAttributes:
			return rest.Invalid("Message %d has more than %d attributes.", i, maxAttributes)
		case len(m.OrderingKey) > maxOrderingKey:
			return rest.Invalid("The ordering key of message %d is longer than %d bytes.", i, maxOrderingKey)
		case m.OrderingKey != messages[0].OrderingKey:
			return rest.Invalid("All messages of a publish request must have the same ordering key.")
		}
		for key, value := range m.Attributes {
			if key == "" || len(key) > maxKey || len(value) > maxValue || strings.HasPrefix(key, "goog") {
				return rest.Invalid("Message %d: the key of an attribute has from 1 to %d bytes and does not begin with goog, and its value has at most %d bytes.", i, maxKey, maxValue)
			}
		}
	}
	return nil
}

func (e *Engine) publish(q *rest.Request) (any, error) {
	var given struct {
		Messages []message `json:"messages"`
	}
	if err := q.Decode("PublishRequest", whyMessage, &given); err != nil {
		return nil, err
	}
	ids, err := e.accept(q.Context, q.Now, given.Messages, func(tx *sql.Tx) (*topic, error) { return e.loadTopic(tx, q.IDs[0]) })
	return map[string]any{"messageIds": ids}, err
}

// Publish publishes one message for another service of the simulator, which has
// checked its caller. It returns the ID of the message.
func (e *Engine) Publish(ctx context.Context, name string, data []byte, attributes map[string]string) (string, error) {
	ids, err := e.accept(ctx, e.api.Config.Now(), []message{{Data: data, Attributes: attributes}}, func(tx *sql.Tx) (*topic, error) { return e.referTopic(tx, "The topic", name) })
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

// CheckMessage says whether Publish takes a message, before there is a topic.
func (e *Engine) CheckMessage(name string, data []byte, attributes map[string]string) error {
	if id, ours := e.api.Config.Name("topics", name); !ours || !validID("", id) {
		return rest.Invalid("The topic must be projects/%s/topics/TOPIC. The simulator has only this project.", e.project())
	}
	return checkMessages([]message{{Data: data, Attributes: attributes}})
}

func (e *Engine) accept(ctx context.Context, now time.Time, messages []message, to func(*sql.Tx) (*topic, error)) (ids []string, err error) {
	if err := checkMessages(messages); err != nil {
		return nil, err
	}
	err = e.transact(ctx, now, func(tx *sql.Tx) error {
		t, err := to(tx)
		if err == nil {
			ids, err = e.store(tx, t, messages, now)
		}
		return err
	})
	if err == nil {
		e.notify()
	}
	return ids, err
}

// errFull is why the room for messages does not allow more. count and size are
// what is left of it.
type errFull struct {
	error
	count, size int
}

func (e errFull) Unwrap() error { return e.error }

// fitting returns the first of the messages, those that fit.
func (e errFull) fitting(messages []message) []message {
	size := 0
	for i := range messages {
		if size += messages[i].stored(); i >= e.count || size > e.size {
			return messages[:i]
		}
	}
	return messages
}

// store gives every message to the subscriptions of the topic whose filter it
// matches. A message that nothing holds is not kept.
func (e *Engine) store(tx *sql.Tx, t *topic, messages []message, now time.Time) ([]string, error) {
	attached, err := e.subscriptions(tx, "topic=? AND detached=0", t.seq)
	if err != nil {
		return nil, err
	}
	filters := make([]predicate, len(attached))
	for i, s := range attached {
		if filters[i], err = parseFilter(s.spec.Filter); err != nil {
			return nil, err
		}
	}
	var keep bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_pubsub_snapshots WHERE topic=?)", t.seq).Scan(&keep); err != nil {
		return nil, err
	}
	keep = keep || t.retention() > 0
	targets, count, size := make([][]int64, len(messages)), 0, 0
	for i := range messages {
		for j, s := range attached {
			if filters[j](messages[i].Attributes) {
				targets[i] = append(targets[i], s.seq)
			}
		}
		if keep || len(targets[i]) > 0 {
			count, size = count+1, size+messages[i].stored()
		}
	}
	if err := e.makeRoom(tx, t, count, size, now); err != nil {
		return nil, err
	}
	var last int64
	if err := tx.QueryRow("INSERT INTO gcp_pubsub_issued(id, message) VALUES(1, ?) ON CONFLICT(id) DO UPDATE SET message=message+excluded.message RETURNING message", len(messages)).Scan(&last); err != nil {
		return nil, err
	}
	ids := make([]string, len(messages))
	for i := range messages {
		m, seq := &messages[i], last-int64(len(messages)-1-i)
		ids[i] = strconv.FormatInt(seq, 10)
		if !keep && len(targets[i]) == 0 {
			continue
		}
		attributes, err := json.Marshal(m.Attributes)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec("INSERT INTO gcp_pubsub_messages(seq, project, topic, published, bytes, ordering, attributes, data) VALUES(?,?,?,?,?,?,?,?)",
			seq, e.project(), t.seq, now.UnixMilli(), m.stored(), m.OrderingKey, string(attributes), append([]byte{}, m.Data...)); err != nil {
			return nil, err
		}
		for _, s := range targets[i] {
			if _, err := tx.Exec("INSERT INTO gcp_pubsub_deliveries(subscription, message, state, due) VALUES(?,?,'ready',0)", s, seq); err != nil {
				return nil, err
			}
		}
	}
	return ids, nil
}

// makeRoom checks the limits of the messages that are held. When one is
// reached, it first removes what no subscription can deliver any more.
func (e *Engine) makeRoom(tx *sql.Tx, t *topic, count, size int, now time.Time) error {
	for _, limit := range []struct {
		name, where string
		value       any
		count, size int
	}{{"topic " + t.id, "topic=?", t.seq, topicMessages, topicBytes}, {"project", "project=?", e.project(), storedMessages, storedBytes}} {
		var stored, bytes int
		full := func() (bool, error) {
			err := tx.QueryRow("SELECT count(*), coalesce(sum(bytes), 0) FROM gcp_pubsub_messages WHERE "+limit.where, limit.value).Scan(&stored, &bytes)
			return stored+count > limit.count || bytes+size > limit.size, err
		}
		over, err := full()
		if over && err == nil {
			if err = e.trim(tx, limit.where, limit.value, now); err == nil {
				over, err = full()
			}
		}
		if err != nil {
			return err
		}
		if over && count > 0 {
			return errFull{rest.Exhausted("The %s would hold more than %d messages or %d bytes, a limit of the simulator. Acknowledge or purge messages, or delete an unused subscription or snapshot.", limit.name, limit.count, limit.size), limit.count - stored, limit.size - bytes}
		}
	}
	return nil
}

// trim removes the messages that are older than the retention, of the topics
// that where selects.
func (e *Engine) trim(tx *sql.Tx, where string, value any, now time.Time) error {
	topics, err := integers(tx, "SELECT DISTINCT topic FROM gcp_pubsub_messages WHERE "+where, value)
	if err != nil {
		return err
	}
	for _, seq := range topics {
		holders, err := e.subscriptions(tx, "topic=?", seq)
		if err != nil {
			return err
		}
		for _, s := range holders {
			gone, err := tx.Exec("DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message IN (SELECT seq FROM gcp_pubsub_messages WHERE topic=? AND published<?)", s.seq, seq, s.horizon(now))
			if err != nil {
				return err
			}
			// An acknowledgment may have waited for that of a message that is gone.
			if n, err := gone.RowsAffected(); err != nil || n == 0 {
				continue
			}
			if err := e.advance(tx, s); err != nil {
				return err
			}
		}
		if err := e.collect(tx, seq, now); err != nil {
			return err
		}
	}
	return nil
}

func integers(tx *sql.Tx, query string, values ...any) ([]int64, error) {
	rows, err := tx.Query(query, values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []int64{}
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		all = append(all, n)
	}
	return all, rows.Err()
}

// collect removes the messages of a topic that nothing holds: no subscription,
// no snapshot and no retention of the topic itself.
func (e *Engine) collect(tx *sql.Tx, seq int64, now time.Time) error {
	horizon := int64(math.MaxInt64)
	t, err := e.findTopic(tx, "seq=?", seq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if t != nil && t.retention() > 0 {
		horizon = now.Add(-t.retention()).UnixMilli()
	}
	_, err = tx.Exec(`DELETE FROM gcp_pubsub_messages WHERE topic=?1 AND published<?2
 AND NOT EXISTS(SELECT 1 FROM gcp_pubsub_deliveries d WHERE d.message=gcp_pubsub_messages.seq)
 AND NOT EXISTS(SELECT 1 FROM gcp_pubsub_snapshot_messages s WHERE s.message=gcp_pubsub_messages.seq)
 AND seq<=coalesce((SELECT min(after) FROM gcp_pubsub_snapshots WHERE topic=?1), ?3)`, seq, horizon, int64(math.MaxInt64))
	return err
}

// settle brings the state to the time now: it deletes what expired and counts
// every deadline that passed as a failed delivery. It reports whether a message
// went to a dead-letter topic.
func (e *Engine) settle(tx *sql.Tx, now time.Time, trim bool) (bool, error) {
	ended := []int64{}
	for _, table := range []string{"subscriptions", "snapshots"} {
		topics, err := integers(tx, "DELETE FROM gcp_pubsub_"+table+" WHERE project=? AND expires>0 AND expires<=? RETURNING topic", e.project(), now.UnixMilli())
		if err != nil {
			return false, err
		}
		ended = append(ended, topics...)
	}
	for _, seq := range ended {
		if err := e.collect(tx, seq, now); err != nil {
			return false, err
		}
	}
	if trim {
		if err := e.trim(tx, "project=?", e.project(), now); err != nil {
			return false, err
		}
	}
	rows, err := tx.Query(`SELECT d.subscription, d.message, d.due FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_subscriptions s ON s.seq=d.subscription
 WHERE d.state='leased' AND d.due<=? AND s.project=? ORDER BY d.due LIMIT ?`, now.UnixMilli(), e.project(), settleBatch)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	expired := map[int64][]failure{}
	for rows.Next() {
		var s int64
		var f failure
		if err := rows.Scan(&s, &f.message, &f.at); err != nil {
			return false, err
		}
		expired[s] = append(expired[s], f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	forwarded, full := false, map[int64]bool{}
	for seq, failures := range expired {
		found, err := e.subscriptions(tx, "seq=?", seq)
		if err != nil || len(found) != 1 {
			return false, errors.Join(err, errors.New("a stored delivery has no subscription"))
		}
		moved, err := e.fail(tx, found[0], failures, full, now)
		if err != nil {
			return false, err
		}
		forwarded = forwarded || moved
	}
	return forwarded, nil
}

// trimDue says once a minute that old messages have to go. Until then nothing
// delivers them: every reader compares their time.
func (e *Engine) trimDue(now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	d := now.Sub(e.trimmed)
	return d < 0 || d >= time.Minute
}

func (e *Engine) trimDone(now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.trimmed = now
}

// failure is an outstanding message that was not acknowledged: at is the time
// of the negative acknowledgment or of the deadline.
type failure struct{ message, at int64 }

// fail makes the outstanding messages of a subscription available again, or
// moves them to the dead-letter topic after their last delivery attempt. full
// holds the topics that had no room in this transaction.
func (e *Engine) fail(tx *sql.Tx, s *subscription, failures []failure, full map[int64]bool, now time.Time) (forwarded bool, err error) {
	slices.SortFunc(failures, func(a, b failure) int { return cmp.Compare(b.message, a.message) })
	dead, oldest := []int64{}, map[string]int64{} // by ordering key
	for _, f := range failures {
		var count int
		var ordering string
		err := tx.QueryRow(`UPDATE gcp_pubsub_deliveries SET state='ready', failures=failures+1, lease='' WHERE subscription=? AND message=? AND state='leased'
 RETURNING failures, (SELECT ordering FROM gcp_pubsub_messages WHERE seq=message)`, s.seq, f.message).Scan(&count, &ordering)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if _, err := tx.Exec("UPDATE gcp_pubsub_deliveries SET due=? WHERE subscription=? AND message=?", f.at+s.backoff(count).Milliseconds(), s.seq, f.message); err != nil {
			return false, err
		}
		if s.spec.EnableMessageOrdering && ordering != "" {
			oldest[ordering] = f.message // The failures come from the newest message to the oldest.
		}
		if p := s.spec.DeadLetterPolicy; p != nil && count >= p.MaxDeliveryAttempts {
			dead = append(dead, f.message)
		}
	}
	for ordering, first := range oldest {
		// What follows the message under its key is delivered again after it, even
		// what was acknowledged meanwhile.
		if _, err := tx.Exec(`UPDATE gcp_pubsub_deliveries SET state='ready', due=0, lease='' WHERE subscription=? AND message>? AND state IN ('leased','held')
 AND message IN (SELECT seq FROM gcp_pubsub_messages WHERE topic=? AND ordering=?)`, s.seq, first, s.topic, ordering); err != nil {
			return false, err
		}
	}
	if len(dead) == 0 {
		return false, nil
	}
	slices.Sort(dead) // in the order of publication
	if forwarded, err = e.forward(tx, s, dead, full, now); err != nil || !forwarded {
		return false, err
	}
	if err := e.advance(tx, s); err != nil {
		return false, err
	}
	return true, e.collect(tx, s.topic, now)
}

// backoff is the wait after so many failed deliveries. The minimum doubles with
// each until the maximum. Without a policy the message is available at once.
func (s *subscription) backoff(failures int) time.Duration {
	p := s.spec.RetryPolicy
	if p == nil {
		return 0
	}
	wait, most := time.Duration(*p.MinimumBackoff), time.Duration(*p.MaximumBackoff)
	for range failures - 1 {
		if wait *= 2; wait >= most {
			return most
		}
	}
	return min(wait, most)
}

// forward publishes messages to the dead-letter topic and removes them from the
// subscription. When the topic is gone or full, they stay. It stores all of
// them at once: the room is counted once, not for each.
func (e *Engine) forward(tx *sql.Tx, s *subscription, dead []int64, full map[int64]bool, now time.Time) (bool, error) {
	id, _ := e.api.Config.Name("topics", s.spec.DeadLetterPolicy.DeadLetterTopic)
	to, err := e.findTopic(tx, "id=?", id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && full[to.seq] {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	messages := make([]message, len(dead))
	for i, seq := range dead {
		m, attributes := &messages[i], ""
		var published, failures int64
		if err := tx.QueryRow("SELECT m.ordering, m.attributes, m.data, m.published, d.failures FROM gcp_pubsub_messages m JOIN gcp_pubsub_deliveries d ON d.message=m.seq WHERE d.subscription=? AND m.seq=?", s.seq, seq).
			Scan(&m.OrderingKey, &attributes, (*[]byte)(&m.Data), &published, &failures); err != nil {
			return false, err
		}
		if err := json.Unmarshal([]byte(attributes), &m.Attributes); err != nil {
			return false, err
		}
		if m.Attributes == nil {
			m.Attributes = rest.Texts{}
		}
		m.Attributes["CloudPubSubDeadLetterSourceDeliveryCount"] = strconv.FormatInt(failures, 10)
		m.Attributes["CloudPubSubDeadLetterSourceSubscription"] = s.id
		m.Attributes["CloudPubSubDeadLetterSourceSubscriptionProject"] = e.project()
		m.Attributes["CloudPubSubDeadLetterSourceTopicPublishTime"] = rest.Stamp(time.UnixMilli(published))
	}
	for len(messages) > 0 {
		_, err := e.store(tx, to, messages, now)
		var over errFull
		if errors.As(err, &over) {
			messages, full[to.seq] = over.fitting(messages), true
			continue
		}
		if err != nil {
			return false, err
		}
		break
	}
	for _, seq := range dead[:len(messages)] {
		if err := e.finish(tx, s, seq); err != nil {
			return false, err
		}
	}
	return len(messages) > 0, nil
}

// finish records that a message is acknowledged.
func (e *Engine) finish(tx *sql.Tx, s *subscription, seq int64) error {
	query := "DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND message=?"
	if s.spec.RetainAckedMessages {
		query = "UPDATE gcp_pubsub_deliveries SET state='acked', lease='' WHERE subscription=? AND message=?"
	}
	_, err := tx.Exec(query, s.seq, seq)
	return err
}

// advance processes the acknowledgments of an ordered subscription that waited
// for those of earlier messages with the same key.
func (e *Engine) advance(tx *sql.Tx, s *subscription) error {
	if !s.spec.EnableMessageOrdering {
		return nil
	}
	rows, err := tx.Query(`SELECT d.message, d.state, m.ordering FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_messages m ON m.seq=d.message
 WHERE d.subscription=? AND d.state<>'acked' ORDER BY d.message`, s.seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	waits, ready := map[string]bool{}, []int64{}
	for rows.Next() {
		var seq int64
		var state, key string
		if err := rows.Scan(&seq, &state, &key); err != nil {
			return err
		}
		if state == "held" && !waits[key] {
			ready = append(ready, seq)
		} else if key != "" {
			waits[key] = true
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, seq := range ready {
		if err := e.finish(tx, s, seq); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) pull(q *rest.Request) (any, error) {
	var given struct {
		MaxMessages       int  `json:"maxMessages"`
		ReturnImmediately bool `json:"returnImmediately"`
	}
	if err := q.Decode("PullRequest", "a pull has maxMessages and returnImmediately.", &given); err != nil {
		return nil, err
	}
	if given.MaxMessages < 1 {
		return nil, rest.Invalid("PullRequest.maxMessages must be a positive number.")
	}
	wait := !given.ReturnImmediately
	if wait {
		select {
		case e.waiting <- struct{}{}:
			defer func() { <-e.waiting }()
		default:
			wait = false // Enough pulls wait already. This one answers with what there is.
		}
	}
	end := time.NewTimer(pullWait)
	defer end.Stop()
	for now := q.Now; ; now = e.api.Config.Now() {
		awake := e.awake()
		received, next, err := e.lease(q.Context, q.IDs[0], min(given.MaxMessages, maxBatch), now)
		if err != nil {
			return nil, err
		}
		if len(received) > 0 {
			return map[string]any{"receivedMessages": received}, nil
		}
		if !wait {
			return struct{}{}, nil
		}
		// A deadline or a backoff that ends can make a message available as well.
		due := time.NewTimer(max(next.Sub(now), 10*time.Millisecond))
		select {
		case <-awake:
		case <-due.C:
		case <-end.C:
			wait = false
		case <-e.stop.Done():
			wait = false
		case <-q.Context.Done():
			due.Stop()
			return nil, q.Context.Err()
		}
		due.Stop()
	}
}

// received is a ReceivedMessage.
type received struct {
	AckID           string         `json:"ackId"`
	Message         map[string]any `json:"message"`
	DeliveryAttempt int            `json:"deliveryAttempt,omitempty"`
}

// lease hands out messages of a subscription until their deadline. Without one
// it returns when to look again.
func (e *Engine) lease(ctx context.Context, id string, most int, now time.Time) (out []received, next time.Time, err error) {
	next = now.Add(pullWait)
	err = e.transact(ctx, now, func(tx *sql.Tx) error {
		s, err := e.use(tx, id, now)
		if err != nil {
			return err
		}
		if err := s.attached(); err != nil {
			return err
		}
		chosen, soon, err := s.available(tx, most, now)
		if err != nil {
			return err
		}
		// The deadlines of other subscriptions count too: this one may read their dead letters.
		var due sql.NullInt64
		if err := tx.QueryRow("SELECT min(due) FROM gcp_pubsub_deliveries WHERE state='leased' AND subscription IN (SELECT seq FROM gcp_pubsub_subscriptions WHERE project=?)", e.project()).Scan(&due); err != nil {
			return err
		}
		if due.Valid {
			soon = min(soon, due.Int64)
		}
		if at := time.UnixMilli(soon); at.Before(next) {
			next = at
		}
		deadline := now.Add(time.Duration(s.spec.AckDeadlineSeconds) * time.Second).UnixMilli()
		for _, seq := range chosen {
			r, err := e.deliver(tx, s, seq, deadline)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return nil
	})
	if err != nil {
		out = nil
	}
	return out, next, err
}

// available chooses the messages that can be delivered now, in the order of
// publication. Under a key of an ordered subscription a message waits until all
// before it are acknowledged or go out with it.
func (s *subscription) available(tx *sql.Tx, most int, now time.Time) (chosen []int64, soon int64, err error) {
	rows, err := tx.Query(`SELECT d.message, d.state, d.due, m.published, m.bytes, m.ordering FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_messages m ON m.seq=d.message
 WHERE d.subscription=? AND d.state<>'acked' ORDER BY d.message`, s.seq)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	soon = math.MaxInt64
	size, blocked := 0, map[string]bool{}
	for rows.Next() && len(chosen) < most {
		var seq, due, published int64
		var state, key string
		var bytes int
		if err := rows.Scan(&seq, &state, &due, &published, &bytes, &key); err != nil {
			return nil, 0, err
		}
		ordered := s.spec.EnableMessageOrdering && key != ""
		switch {
		case published < s.horizon(now): // The retention is over.
		case state != "ready" || due > now.UnixMilli() || ordered && blocked[key]:
			if state == "ready" && due > now.UnixMilli() {
				soon = min(soon, due)
			}
			if ordered {
				blocked[key] = true
			}
		default:
			if size += bytes; size > maxPublish && len(chosen) > 0 {
				return chosen, soon, nil
			}
			chosen = append(chosen, seq)
		}
	}
	return chosen, soon, rows.Err()
}

func (e *Engine) deliver(tx *sql.Tx, s *subscription, seq, deadline int64) (received, error) {
	var random [12]byte
	_, _ = rand.Read(random[:])
	lease := base64.RawURLEncoding.EncodeToString(random[:])
	var failures int
	if err := tx.QueryRow("UPDATE gcp_pubsub_deliveries SET state='leased', due=?, lease=? WHERE subscription=? AND message=? RETURNING failures", deadline, lease, s.seq, seq).Scan(&failures); err != nil {
		return received{}, err
	}
	var published int64
	var key, stored string
	var data []byte
	if err := tx.QueryRow("SELECT published, ordering, attributes, data FROM gcp_pubsub_messages WHERE seq=?", seq).Scan(&published, &key, &stored, &data); err != nil {
		return received{}, err
	}
	var attributes map[string]string
	if err := json.Unmarshal([]byte(stored), &attributes); err != nil {
		return received{}, err
	}
	m := map[string]any{"messageId": strconv.FormatInt(seq, 10), "publishTime": rest.Stamp(time.UnixMilli(published))}
	if len(data) > 0 {
		m["data"] = data
	}
	if len(attributes) > 0 {
		m["attributes"] = attributes
	}
	if key != "" {
		m["orderingKey"] = key
	}
	out := received{AckID: ackID(s.seq, seq, lease), Message: m}
	if s.spec.DeadLetterPolicy != nil {
		out.DeliveryAttempt = failures + 1
	}
	return out, nil
}

// ackHead is the length of the two numbers before the lease in an ack ID.
const ackHead = 16

func ackID(subscription, message int64, lease string) string {
	head := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, uint64(subscription)), uint64(message))
	return base64.RawURLEncoding.EncodeToString(append(head, lease...))
}

// acknowledgment is an ack ID of a request.
type acknowledgment struct {
	id, lease string
	message   int64
}

// maxAckID is the length of an ack ID of the simulator: 16 bytes and a lease of 16.
const maxAckID = 43

func (s *subscription) acknowledgments(ids []string) ([]acknowledgment, error) {
	if len(ids) == 0 {
		return nil, rest.Invalid("ackIds must not be empty.")
	}
	given := make([]acknowledgment, len(ids))
	for i, id := range ids {
		raw, err := []byte(nil), errors.New("too long")
		if len(id) <= maxAckID {
			raw, err = base64.RawURLEncoding.DecodeString(id)
		}
		if err != nil || len(raw) <= ackHead || binary.BigEndian.Uint64(raw) != uint64(s.seq) {
			return nil, rest.Invalid("You have passed an invalid ack ID to the service (ack_id=%.64s).", id)
		}
		given[i] = acknowledgment{id: id, message: int64(binary.BigEndian.Uint64(raw[8:])), lease: string(raw[ackHead:])}
	}
	return given, nil
}

// lost is the reply for ack IDs that a subscription with exactly-once delivery
// does not take any more. What the others did stands.
func lost(ids []string) error {
	failed := map[string]string{}
	for _, id := range ids {
		failed[id] = "PERMANENT_FAILURE_INVALID_ACK_ID"
	}
	return &rest.Error{Code: 400, Status: "INVALID_ARGUMENT", Message: "Some acknowledgment IDs in the request were invalid. This could be because the acknowledgment IDs have expired or the acknowledgment IDs were malformed.",
		Details: []any{map[string]any{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "EXACTLY_ONCE_ACKID_FAILURE", "domain": "pubsub.googleapis.com", "metadata": failed}}}
}

// answer runs act on every delivery that an ack ID still stands for, which it
// does until the deadline. Only a subscription with exactly-once delivery says
// which IDs were too late.
func (e *Engine) answer(q *rest.Request, ids []string, act func(*sql.Tx, *subscription, []acknowledgment) error) (any, error) {
	stale := []string{}
	err := e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.use(tx, q.IDs[0], q.Now)
		if err != nil {
			return err
		}
		given, err := s.acknowledgments(ids)
		if err != nil {
			return err
		}
		current := []acknowledgment{}
		for _, a := range given {
			var leased bool
			err := tx.QueryRow("SELECT state='leased' AND due>? FROM gcp_pubsub_deliveries WHERE subscription=? AND message=? AND lease=?", q.Now.UnixMilli(), s.seq, a.message, a.lease).Scan(&leased)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil && leased {
				current = append(current, a)
			} else if s.spec.EnableExactlyOnceDelivery {
				stale = append(stale, a.id)
			}
		}
		if err := act(tx, s, current); err != nil {
			return err
		}
		return e.collect(tx, s.topic, q.Now)
	})
	if err != nil {
		return nil, err
	}
	e.notify()
	if len(stale) > 0 {
		return nil, lost(stale)
	}
	return struct{}{}, nil
}

func (e *Engine) acknowledge(q *rest.Request) (any, error) {
	var given struct {
		AckIDs []string `json:"ackIds"`
	}
	if err := q.Decode("AcknowledgeRequest", "an acknowledgment has ackIds.", &given); err != nil {
		return nil, err
	}
	return e.answer(q, given.AckIDs, func(tx *sql.Tx, s *subscription, current []acknowledgment) error {
		for _, a := range current {
			if s.spec.EnableMessageOrdering {
				// The acknowledgment of a later message waits for the earlier ones of its key.
				if _, err := tx.Exec("UPDATE gcp_pubsub_deliveries SET state='held', lease='' WHERE subscription=? AND message=?", s.seq, a.message); err != nil {
					return err
				}
			} else if err := e.finish(tx, s, a.message); err != nil {
				return err
			}
		}
		return e.advance(tx, s)
	})
}

func (e *Engine) modifyAckDeadline(q *rest.Request) (any, error) {
	var given struct {
		AckIDs             []string `json:"ackIds"`
		AckDeadlineSeconds int      `json:"ackDeadlineSeconds"`
	}
	if err := q.Decode("ModifyAckDeadlineRequest", "a change of the deadline has ackIds and ackDeadlineSeconds.", &given); err != nil {
		return nil, err
	}
	if given.AckDeadlineSeconds < 0 || given.AckDeadlineSeconds > 600 {
		return nil, rest.Invalid("ModifyAckDeadlineRequest.ackDeadlineSeconds must be from 0 to 600.")
	}
	return e.answer(q, given.AckIDs, func(tx *sql.Tx, s *subscription, current []acknowledgment) error {
		failures := []failure{}
		for _, a := range current {
			if given.AckDeadlineSeconds == 0 {
				failures = append(failures, failure{a.message, q.Now.UnixMilli()})
			} else if _, err := tx.Exec("UPDATE gcp_pubsub_deliveries SET due=? WHERE subscription=? AND message=?", q.Now.Add(time.Duration(given.AckDeadlineSeconds)*time.Second).UnixMilli(), s.seq, a.message); err != nil {
				return err
			}
		}
		_, err := e.fail(tx, s, failures, map[int64]bool{}, q.Now)
		return err
	})
}

func (e *Engine) seek(q *rest.Request) (any, error) {
	var given struct {
		Time     *rest.Time `json:"time"`
		Snapshot string     `json:"snapshot"`
	}
	if err := q.Decode("SeekRequest", "a seek has a time or a snapshot.", &given); err != nil {
		return nil, err
	}
	if (given.Time == nil) == (given.Snapshot == "") {
		return nil, rest.Invalid("SeekRequest must have either time or snapshot.")
	}
	source := ""
	if given.Snapshot != "" {
		id, ours := e.api.Config.Name("snapshots", given.Snapshot)
		if source = id; !ours || !validID("", id) {
			return nil, rest.Invalid("SeekRequest.snapshot must be projects/%s/snapshots/SNAPSHOT.", e.project())
		}
	}
	err := e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.use(tx, q.IDs[0], q.Now)
		if err != nil {
			return err
		}
		if err := s.attached(); err != nil {
			return err
		}
		// wanted says whether a message becomes unacknowledged. held is whether the
		// subscription has it.
		var wanted func(seq, published int64, held bool) bool
		if given.Time != nil {
			from, kept := given.Time.UnixMilli(), int64(math.MaxInt64)
			if s.of != nil && s.of.retention() > 0 {
				kept = q.Now.Add(-s.of.retention()).UnixMilli()
			}
			wanted = func(_, published int64, held bool) bool {
				return published >= from && (held || published >= kept)
			}
		} else {
			snap, err := e.loadSnapshot(tx, source)
			if err != nil {
				return err
			}
			if snap.topic != s.topic {
				return rest.Invalid("The topic of the snapshot differs from that of the subscription.")
			}
			rows, err := integers(tx, "SELECT message FROM gcp_pubsub_snapshot_messages WHERE snapshot=?", snap.seq)
			if err != nil {
				return err
			}
			backlog := map[int64]bool{}
			for _, seq := range rows {
				backlog[seq] = true
			}
			wanted = func(seq, _ int64, _ bool) bool { return seq > snap.after || backlog[seq] }
		}
		return e.rewind(tx, s, q.Now, wanted)
	})
	if err != nil {
		return nil, err
	}
	e.notify()
	return struct{}{}, nil
}

// rewind sets which messages of its topic a subscription still has to deliver.
// All of them start with no failed delivery and no deadline.
func (e *Engine) rewind(tx *sql.Tx, s *subscription, now time.Time, wanted func(seq, published int64, held bool) bool) error {
	match, err := parseFilter(s.spec.Filter)
	if err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT m.seq, m.published, m.attributes, d.message IS NOT NULL FROM gcp_pubsub_messages m
 LEFT JOIN gcp_pubsub_deliveries d ON d.message=m.seq AND d.subscription=? WHERE m.topic=?`, s.seq, s.topic)
	if err != nil {
		return err
	}
	defer rows.Close()
	again, done := []int64{}, []int64{}
	for rows.Next() {
		var seq, published int64
		var stored string
		var held bool
		if err := rows.Scan(&seq, &published, &stored, &held); err != nil {
			return err
		}
		var attributes map[string]string
		if err := json.Unmarshal([]byte(stored), &attributes); err != nil {
			return err
		}
		if published >= s.horizon(now) && wanted(seq, published, held) && match(attributes) {
			again = append(again, seq)
		} else if held {
			done = append(done, seq)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, seq := range done {
		if err := e.finish(tx, s, seq); err != nil {
			return err
		}
	}
	for _, seq := range again {
		if _, err := tx.Exec(`INSERT INTO gcp_pubsub_deliveries(subscription, message, state, due) VALUES(?,?,'ready',0)
 ON CONFLICT(subscription, message) DO UPDATE SET state='ready', due=0, failures=0, lease=''`, s.seq, seq); err != nil {
			return err
		}
	}
	return e.collect(tx, s.topic, now)
}
