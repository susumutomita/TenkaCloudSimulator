package pubsub

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	day = 24 * time.Hour

	defaultRetention = 7 * day
	minRetention     = 10 * time.Minute
	maxRetention     = 31 * day
	defaultExpiry    = 31 * day
	snapshotLife     = 7 * day
	minSnapshotLife  = time.Hour

	deletedTopic = "_deleted-topic_"
)

// topicSpec is a Topic. The members without a use are output only: a client may
// send back what it read.
type topicSpec struct {
	Name                     string          `json:"name,omitempty"`
	Labels                   rest.Labels     `json:"labels,omitempty"`
	MessageRetentionDuration *rest.Duration  `json:"messageRetentionDuration,omitempty"`
	State                    json.RawMessage `json:"state,omitempty"`
	SatisfiesPzs             json.RawMessage `json:"satisfiesPzs,omitempty"`
}

const whyTopic = "a topic of the simulator has a name, labels and messageRetentionDuration. It has no storage region, encryption key, schema, transform or source of ingestion to configure."

// subscriptionSpec is a Subscription.
type subscriptionSpec struct {
	Name                      string            `json:"name,omitempty"`
	Topic                     string            `json:"topic,omitempty"`
	PushConfig                *struct{}         `json:"pushConfig,omitempty"` // empty: a pull subscription
	AckDeadlineSeconds        int               `json:"ackDeadlineSeconds,omitempty"`
	RetainAckedMessages       bool              `json:"retainAckedMessages,omitempty"`
	MessageRetentionDuration  *rest.Duration    `json:"messageRetentionDuration,omitempty"`
	Labels                    rest.Labels       `json:"labels,omitempty"`
	EnableMessageOrdering     bool              `json:"enableMessageOrdering,omitempty"`
	ExpirationPolicy          *expirationPolicy `json:"expirationPolicy,omitempty"`
	Filter                    string            `json:"filter,omitempty"`
	DeadLetterPolicy          *deadLetterPolicy `json:"deadLetterPolicy,omitempty"`
	RetryPolicy               *retryPolicy      `json:"retryPolicy,omitempty"`
	EnableExactlyOnceDelivery bool              `json:"enableExactlyOnceDelivery,omitempty"`
	Detached                  json.RawMessage   `json:"detached,omitempty"`
	State                     json.RawMessage   `json:"state,omitempty"`
	TopicRetention            json.RawMessage   `json:"topicMessageRetentionDuration,omitempty"`
}

type expirationPolicy struct {
	TTL *rest.Duration `json:"ttl,omitempty"`
}

type deadLetterPolicy struct {
	DeadLetterTopic     string `json:"deadLetterTopic"`
	MaxDeliveryAttempts int    `json:"maxDeliveryAttempts,omitempty"`
}

type retryPolicy struct {
	MinimumBackoff *rest.Duration `json:"minimumBackoff,omitempty"`
	MaximumBackoff *rest.Duration `json:"maximumBackoff,omitempty"`
}

const whySubscription = "a subscription of the simulator is pulled. It sends nothing to an endpoint, BigQuery, Cloud Storage or Bigtable, and has no transform or tag."

// changeable are the fields of a subscription that updateMask can name.
var changeable = []string{"ackDeadlineSeconds", "retainAckedMessages", "messageRetentionDuration", "labels", "expirationPolicy", "deadLetterPolicy", "retryPolicy", "enableExactlyOnceDelivery"}

type topic struct {
	seq  int64
	id   string
	spec topicSpec
}

func (t *topic) retention() time.Duration {
	if t.spec.MessageRetentionDuration == nil {
		return 0
	}
	return time.Duration(*t.spec.MessageRetentionDuration)
}

type subscription struct {
	seq, topic, expires int64
	id                  string
	detached            bool
	spec                subscriptionSpec
	of                  *topic // nil when the topic was deleted
}

// retention is how long the subscription can deliver a message: what the topic
// retains is available to every subscription of it.
func (s *subscription) retention() time.Duration {
	own := time.Duration(*s.spec.MessageRetentionDuration)
	if s.of != nil {
		return max(own, s.of.retention())
	}
	return own
}

// horizon is the time of publication before which the subscription has nothing.
func (s *subscription) horizon(now time.Time) int64 {
	return now.Add(-s.retention()).UnixMilli()
}

func (e *Engine) project() string { return e.api.Config.Project }

func (e *Engine) name(collection, id string) string {
	return "projects/" + e.project() + "/" + collection + "/" + id
}

func (e *Engine) missing(collection, id string) error {
	return rest.NotFound("Resource not found (resource=%.255s). There is no such %s in the project.", id, collection[:len(collection)-1])
}

func (e *Engine) findTopic(tx *sql.Tx, where string, value any) (*topic, error) {
	t, spec := &topic{}, ""
	if err := tx.QueryRow("SELECT seq, id, spec FROM gcp_pubsub_topics WHERE project=? AND "+where, e.project(), value).Scan(&t.seq, &t.id, &spec); err != nil {
		return nil, err
	}
	return t, json.Unmarshal([]byte(spec), &t.spec)
}

func (e *Engine) loadTopic(tx *sql.Tx, id string) (*topic, error) {
	t, err := e.findTopic(tx, "id=?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, e.missing("topics", id)
	}
	return t, err
}

// referTopic loads the topic that a member of a request names.
func (e *Engine) referTopic(tx *sql.Tx, member, name string) (*topic, error) {
	id, ours := e.api.Config.Name("topics", name)
	if !ours || !validID("", id) {
		return nil, rest.Invalid("%s must be projects/%s/topics/TOPIC. The simulator has only this project.", member, e.project())
	}
	return e.loadTopic(tx, id)
}

const subscriptionColumns = "SELECT seq, id, topic, detached, expires, spec FROM gcp_pubsub_subscriptions WHERE project=? AND "

// subscriptions loads the ones that where selects, ordered by ID.
func (e *Engine) subscriptions(tx *sql.Tx, where string, values ...any) ([]*subscription, error) {
	rows, err := tx.Query(subscriptionColumns+where+" ORDER BY id", append([]any{e.project()}, values...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []*subscription{}
	for rows.Next() {
		s, spec := &subscription{}, ""
		if err := rows.Scan(&s.seq, &s.id, &s.topic, &s.detached, &s.expires, &spec); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(spec), &s.spec); err != nil {
			return nil, err
		}
		if s.spec.MessageRetentionDuration == nil {
			return nil, errors.New("a stored subscription is damaged")
		}
		all = append(all, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	topics := map[int64]*topic{}
	for _, s := range all {
		if _, seen := topics[s.topic]; !seen {
			t, err := e.findTopic(tx, "seq=?", s.topic)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			topics[s.topic] = t
		}
		s.of = topics[s.topic]
	}
	return all, nil
}

func (e *Engine) loadSubscription(tx *sql.Tx, id string) (*subscription, error) {
	found, err := e.subscriptions(tx, "id=?", id)
	if err == nil && len(found) == 0 {
		err = e.missing("subscriptions", id)
	}
	if err != nil {
		return nil, err
	}
	return found[0], nil
}

// use loads a subscription that a subscriber works with, which starts the clock
// of its expiration again.
func (e *Engine) use(tx *sql.Tx, id string, now time.Time) (*subscription, error) {
	s, err := e.loadSubscription(tx, id)
	if err != nil {
		return nil, err
	}
	// The clock runs for a day at least, so a minute more or less is not written.
	if expires := s.expiry(now); expires-s.expires >= time.Minute.Milliseconds() {
		s.expires = expires
		_, err = tx.Exec("UPDATE gcp_pubsub_subscriptions SET expires=? WHERE seq=?", expires, s.seq)
	}
	return s, err
}

// expiry is when an unused subscription is deleted, 0 for never.
func (s *subscription) expiry(now time.Time) int64 {
	if s.spec.ExpirationPolicy == nil || s.spec.ExpirationPolicy.TTL == nil {
		return 0
	}
	return now.Add(time.Duration(*s.spec.ExpirationPolicy.TTL)).UnixMilli()
}

func (e *Engine) topicReply(t *topic) map[string]any {
	reply := map[string]any{"name": e.name("topics", t.id), "state": "ACTIVE"}
	if len(t.spec.Labels) > 0 {
		reply["labels"] = t.spec.Labels
	}
	if t.spec.MessageRetentionDuration != nil {
		reply["messageRetentionDuration"] = t.spec.MessageRetentionDuration
	}
	return reply
}

func (e *Engine) topicName(t *topic) string {
	if t == nil {
		return deletedTopic
	}
	return e.name("topics", t.id)
}

func (e *Engine) subscriptionReply(s *subscription) (map[string]any, error) {
	raw, err := json.Marshal(s.spec)
	if err != nil {
		return nil, err
	}
	reply := map[string]any{}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, err
	}
	reply["name"], reply["topic"], reply["state"], reply["pushConfig"] = e.name("subscriptions", s.id), e.topicName(s.of), "ACTIVE", struct{}{}
	if s.detached {
		reply["detached"] = true
	}
	if s.of != nil && s.of.spec.MessageRetentionDuration != nil {
		reply["topicMessageRetentionDuration"] = s.of.spec.MessageRetentionDuration
	}
	return reply, nil
}

func retention(member string, given *rest.Duration) error {
	if given != nil && (time.Duration(*given) < minRetention || time.Duration(*given) > maxRetention) {
		return rest.Invalid("%s must be from 10 minutes to 31 days.", member)
	}
	return nil
}

func (e *Engine) checkTopic(spec *topicSpec, id string) error {
	if spec.Name != "" && spec.Name != e.name("topics", id) {
		return rest.Invalid("Topic.name differs from the name in the path.")
	}
	spec.Name, spec.State, spec.SatisfiesPzs = "", nil, nil
	return retention("Topic.messageRetentionDuration", spec.MessageRetentionDuration)
}

// checkSubscription checks a specification and writes in it what a member that
// was not given stands for. The topics are checked by the caller.
func (e *Engine) checkSubscription(spec *subscriptionSpec, id string) error {
	if spec.Name != "" && spec.Name != e.name("subscriptions", id) {
		return rest.Invalid("Subscription.name differs from the name in the path.")
	}
	spec.Name, spec.Topic, spec.PushConfig, spec.Detached, spec.State, spec.TopicRetention = "", "", nil, nil, nil, nil
	if spec.AckDeadlineSeconds == 0 {
		if spec.AckDeadlineSeconds = 10; spec.EnableExactlyOnceDelivery {
			spec.AckDeadlineSeconds = 60
		}
	}
	if spec.AckDeadlineSeconds < 10 || spec.AckDeadlineSeconds > 600 {
		return rest.Invalid("Subscription.ackDeadlineSeconds must be from 10 to 600.")
	}
	if spec.MessageRetentionDuration == nil {
		spec.MessageRetentionDuration = duration(defaultRetention)
	}
	if err := retention("Subscription.messageRetentionDuration", spec.MessageRetentionDuration); err != nil {
		return err
	}
	if spec.ExpirationPolicy == nil {
		spec.ExpirationPolicy = &expirationPolicy{TTL: duration(defaultExpiry)}
	}
	if ttl := spec.ExpirationPolicy.TTL; ttl != nil && (time.Duration(*ttl) < day || *ttl < *spec.MessageRetentionDuration) {
		return rest.Invalid("Subscription.expirationPolicy.ttl must be at least one day and at least messageRetentionDuration.")
	}
	if p := spec.DeadLetterPolicy; p != nil {
		if p.MaxDeliveryAttempts = cmp.Or(p.MaxDeliveryAttempts, 5); p.MaxDeliveryAttempts < 5 || p.MaxDeliveryAttempts > 100 {
			return rest.Invalid("Subscription.deadLetterPolicy.maxDeliveryAttempts must be from 5 to 100.")
		}
	}
	if p := spec.RetryPolicy; p != nil {
		p.MinimumBackoff = cmp.Or(p.MinimumBackoff, duration(10*time.Second))
		p.MaximumBackoff = cmp.Or(p.MaximumBackoff, duration(600*time.Second))
		if *p.MaximumBackoff > rest.Duration(600*time.Second) || *p.MinimumBackoff > *p.MaximumBackoff {
			return rest.Invalid("Subscription.retryPolicy: the backoffs must be from 0 to 600 seconds, and the minimum not longer than the maximum.")
		}
	}
	if spec.EnableExactlyOnceDelivery && spec.EnableMessageOrdering {
		return rest.Invalid("The simulator does not serve enableExactlyOnceDelivery together with enableMessageOrdering.")
	}
	_, err := parseFilter(spec.Filter)
	return err
}

func duration(d time.Duration) *rest.Duration { given := rest.Duration(d); return &given }

// checkDeadLetters finds the dead-letter topic, which must exist.
func (e *Engine) checkDeadLetters(tx *sql.Tx, spec *subscriptionSpec, from int64) error {
	if spec.DeadLetterPolicy == nil {
		return nil
	}
	t, err := e.referTopic(tx, "Subscription.deadLetterPolicy.deadLetterTopic", spec.DeadLetterPolicy.DeadLetterTopic)
	if err == nil && t.seq == from {
		return rest.Invalid("The dead-letter topic must differ from the topic of the subscription.")
	}
	return err
}

// room refuses one resource more than most.
func (e *Engine) room(tx *sql.Tx, table string, most int) error {
	var stored int
	if err := tx.QueryRow("SELECT count(*) FROM gcp_pubsub_"+table+" WHERE project=?", e.project()).Scan(&stored); err != nil {
		return err
	}
	if stored >= most {
		return rest.Exhausted("The project already has %d %s, the most that the simulator holds.", stored, table)
	}
	return nil
}

// absent refuses an ID that is taken.
func (e *Engine) absent(tx *sql.Tx, table, id string) error {
	var taken bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM gcp_pubsub_"+table+" WHERE project=? AND id=?)", e.project(), id).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return rest.Exists("Resource already exists in the project (resource=%s).", id)
	}
	return nil
}

func (e *Engine) createTopic(q *rest.Request) (any, error) {
	t := &topic{id: q.IDs[0]}
	if err := q.Decode("Topic", whyTopic, &t.spec); err != nil {
		return nil, err
	}
	if err := e.checkTopic(&t.spec, t.id); err != nil {
		return nil, err
	}
	return e.topicReply(t), e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		if err := e.absent(tx, "topics", t.id); err != nil {
			return err
		}
		if err := e.room(tx, "topics", maxTopics); err != nil {
			return err
		}
		spec, err := json.Marshal(t.spec)
		if err == nil {
			_, err = tx.Exec("INSERT INTO gcp_pubsub_topics(project, id, spec) VALUES(?,?,?)", e.project(), t.id, string(spec))
		}
		return err
	})
}

func (e *Engine) getTopic(q *rest.Request) (reply any, err error) {
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		t, err := e.loadTopic(tx, q.IDs[0])
		if err == nil {
			reply = e.topicReply(t)
		}
		return err
	})
	return reply, err
}

func (e *Engine) listTopics(q *rest.Request) (any, error) {
	all := []map[string]any{}
	err := e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		rows, err := tx.Query("SELECT seq, id, spec FROM gcp_pubsub_topics WHERE project=? ORDER BY id", e.project())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			t, spec := &topic{}, ""
			if err := rows.Scan(&t.seq, &t.id, &spec); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(spec), &t.spec); err != nil {
				return err
			}
			all = append(all, e.topicReply(t))
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "topics", maxPage, all, nameOf)
}

func nameOf(resource map[string]any) string { return resource["name"].(string) }

func (e *Engine) patchTopic(q *rest.Request) (reply any, err error) {
	var given struct {
		Topic      topicSpec `json:"topic"`
		UpdateMask string    `json:"updateMask"`
	}
	if err := q.Decode("UpdateTopicRequest", whyTopic, &given); err != nil {
		return nil, err
	}
	if err := e.checkTopic(&given.Topic, q.IDs[0]); err != nil {
		return nil, err
	}
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		t, err := e.loadTopic(tx, q.IDs[0])
		if err != nil {
			return err
		}
		var spec topicSpec
		if err := rest.Merge(given.UpdateMask, []string{"labels", "messageRetentionDuration"}, t.spec, given.Topic, &spec); err != nil {
			return err
		}
		t.spec = spec
		reply = e.topicReply(t)
		raw, err := json.Marshal(spec)
		if err == nil {
			_, err = tx.Exec("UPDATE gcp_pubsub_topics SET spec=? WHERE seq=?", string(raw), t.seq)
		}
		if err != nil {
			return err
		}
		return e.collect(tx, t.seq, q.Now)
	})
	return reply, err
}

func (e *Engine) deleteTopic(q *rest.Request) (any, error) {
	return struct{}{}, e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		t, err := e.loadTopic(tx, q.IDs[0])
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM gcp_pubsub_topics WHERE seq=?", t.seq); err != nil {
			return err
		}
		return e.collect(tx, t.seq, q.Now)
	})
}

// names lists the resource names in table that belong to the topic in the path.
func (e *Engine) names(q *rest.Request, table, where string) (any, error) {
	all := []string{}
	err := e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		t, err := e.loadTopic(tx, q.IDs[0])
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT id FROM gcp_pubsub_"+table+" WHERE project=? AND topic=?"+where+" ORDER BY id", e.project(), t.seq)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			all = append(all, e.name(table, id))
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, table, maxPage, all, func(name string) string { return name })
}

func (e *Engine) listTopicSubscriptions(q *rest.Request) (any, error) {
	return e.names(q, "subscriptions", " AND detached=0")
}

func (e *Engine) listTopicSnapshots(q *rest.Request) (any, error) { return e.names(q, "snapshots", "") }

func (e *Engine) createSubscription(q *rest.Request) (reply any, err error) {
	s := &subscription{id: q.IDs[0]}
	if err := q.Decode("Subscription", whySubscription, &s.spec); err != nil {
		return nil, err
	}
	if string(s.spec.Detached) == "true" {
		return nil, rest.Invalid("A subscription is created attached. subscriptions.detach detaches it.")
	}
	name := s.spec.Topic
	if err := e.checkSubscription(&s.spec, s.id); err != nil {
		return nil, err
	}
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		if err := e.absent(tx, "subscriptions", s.id); err != nil {
			return err
		}
		if s.of, err = e.referTopic(tx, "Subscription.topic", name); err != nil {
			return err
		}
		if err := e.checkDeadLetters(tx, &s.spec, s.of.seq); err != nil {
			return err
		}
		if err := e.room(tx, "subscriptions", maxSubscriptions); err != nil {
			return err
		}
		var attached int
		if err := tx.QueryRow("SELECT count(*) FROM gcp_pubsub_subscriptions WHERE topic=? AND detached=0", s.of.seq).Scan(&attached); err != nil {
			return err
		}
		if attached >= maxAttached {
			return rest.Exhausted("The topic already has %d attached subscriptions, the most in the simulator.", attached)
		}
		spec, err := json.Marshal(s.spec)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO gcp_pubsub_subscriptions(project, id, topic, expires, spec) VALUES(?,?,?,?,?)", e.project(), s.id, s.of.seq, s.expiry(q.Now), string(spec)); err != nil {
			return err
		}
		reply, err = e.subscriptionReply(s)
		return err
	})
	return reply, err
}

func (e *Engine) getSubscription(q *rest.Request) (reply any, err error) {
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.loadSubscription(tx, q.IDs[0])
		if err == nil {
			reply, err = e.subscriptionReply(s)
		}
		return err
	})
	return reply, err
}

func (e *Engine) listSubscriptions(q *rest.Request) (any, error) {
	all := []map[string]any{}
	err := e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		found, err := e.subscriptions(tx, "1")
		for _, s := range found {
			reply, err := e.subscriptionReply(s)
			if err != nil {
				return err
			}
			all = append(all, reply)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "subscriptions", maxPage, all, nameOf)
}

func (e *Engine) patchSubscription(q *rest.Request) (reply any, err error) {
	var given struct {
		Subscription subscriptionSpec `json:"subscription"`
		UpdateMask   string           `json:"updateMask"`
	}
	if err := q.Decode("UpdateSubscriptionRequest", whySubscription, &given); err != nil {
		return nil, err
	}
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.use(tx, q.IDs[0], q.Now)
		if err != nil {
			return err
		}
		var spec subscriptionSpec
		if err := rest.Merge(given.UpdateMask, changeable, s.spec, given.Subscription, &spec); err != nil {
			return err
		}
		spec.Name = given.Subscription.Name
		if err := e.checkSubscription(&spec, s.id); err != nil {
			return err
		}
		// Another change of the subscription may come after the end of the topic.
		if was, is := s.spec.DeadLetterPolicy, spec.DeadLetterPolicy; was == nil || is == nil || was.DeadLetterTopic != is.DeadLetterTopic {
			if err := e.checkDeadLetters(tx, &spec, s.topic); err != nil {
				return err
			}
		}
		s.spec = spec
		raw, err := json.Marshal(spec)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE gcp_pubsub_subscriptions SET spec=?, expires=? WHERE seq=?", string(raw), s.expiry(q.Now), s.seq); err != nil {
			return err
		}
		if !spec.RetainAckedMessages {
			if _, err := tx.Exec("DELETE FROM gcp_pubsub_deliveries WHERE subscription=? AND state='acked'", s.seq); err != nil {
				return err
			}
			if err := e.collect(tx, s.topic, q.Now); err != nil {
				return err
			}
		}
		reply, err = e.subscriptionReply(s)
		return err
	})
	return reply, err
}

func (e *Engine) deleteSubscription(q *rest.Request) (any, error) {
	return struct{}{}, e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.loadSubscription(tx, q.IDs[0])
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM gcp_pubsub_subscriptions WHERE seq=?", s.seq); err != nil {
			return err
		}
		return e.collect(tx, s.topic, q.Now)
	})
}

func (e *Engine) detach(q *rest.Request) (any, error) {
	return struct{}{}, e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.use(tx, q.IDs[0], q.Now)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE gcp_pubsub_subscriptions SET detached=1 WHERE seq=?", s.seq); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM gcp_pubsub_deliveries WHERE subscription=?", s.seq); err != nil {
			return err
		}
		return e.collect(tx, s.topic, q.Now)
	})
}

// attached refuses a detached subscription, which has no backlog.
func (s *subscription) attached() error {
	if s.detached {
		return rest.FailedPrecondition("The subscription is detached from its topic (resource=%s).", s.id)
	}
	return nil
}

type snapshot struct {
	seq, topic, after, expires int64
	id                         string
	labels                     rest.Labels
	of                         *topic
}

const whySnapshot = "a snapshot of the simulator has a name, labels and a subscription."

func (e *Engine) snapshotReply(s *snapshot) map[string]any {
	reply := map[string]any{"name": e.name("snapshots", s.id), "topic": e.topicName(s.of), "expireTime": rest.Stamp(time.UnixMilli(s.expires))}
	if len(s.labels) > 0 {
		reply["labels"] = s.labels
	}
	return reply
}

func (e *Engine) snapshots(tx *sql.Tx, where string, values ...any) ([]*snapshot, error) {
	rows, err := tx.Query("SELECT seq, id, topic, after, expires, labels FROM gcp_pubsub_snapshots WHERE project=? AND "+where+" ORDER BY id", append([]any{e.project()}, values...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []*snapshot{}
	for rows.Next() {
		s, labels := &snapshot{}, ""
		if err := rows.Scan(&s.seq, &s.id, &s.topic, &s.after, &s.expires, &labels); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &s.labels); err != nil {
			return nil, err
		}
		all = append(all, s)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, s := range all {
		if s.of, err = e.findTopic(tx, "seq=?", s.topic); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	return all, nil
}

func (e *Engine) loadSnapshot(tx *sql.Tx, id string) (*snapshot, error) {
	found, err := e.snapshots(tx, "id=?", id)
	if err == nil && len(found) == 0 {
		err = e.missing("snapshots", id)
	}
	if err != nil {
		return nil, err
	}
	return found[0], nil
}

func (e *Engine) createSnapshot(q *rest.Request) (reply any, err error) {
	var given struct {
		Subscription string      `json:"subscription"`
		Labels       rest.Labels `json:"labels"`
	}
	if err := q.Decode("CreateSnapshotRequest", whySnapshot, &given); err != nil {
		return nil, err
	}
	source, ours := e.api.Config.Name("subscriptions", given.Subscription)
	if !ours || !validID("", source) {
		return nil, rest.Invalid("CreateSnapshotRequest.subscription must be projects/%s/subscriptions/SUBSCRIPTION.", e.project())
	}
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		if err := e.absent(tx, "snapshots", q.IDs[0]); err != nil {
			return err
		}
		from, err := e.use(tx, source, q.Now)
		if err != nil {
			return err
		}
		if err := from.attached(); err != nil {
			return err
		}
		if err := e.room(tx, "snapshots", maxSnapshots); err != nil {
			return err
		}
		const backlog = " FROM gcp_pubsub_deliveries d JOIN gcp_pubsub_messages m ON m.seq=d.message WHERE d.subscription=? AND d.state<>'acked' AND m.published>=?"
		var oldest sql.NullInt64
		if err := tx.QueryRow("SELECT min(m.published)"+backlog, from.seq, from.horizon(q.Now)).Scan(&oldest); err != nil {
			return err
		}
		expires := q.Now.Add(snapshotLife)
		if oldest.Valid {
			expires = time.UnixMilli(oldest.Int64).Add(snapshotLife)
		}
		if expires.Before(q.Now.Add(minSnapshotLife)) {
			return rest.FailedPrecondition("The oldest unacknowledged message of the subscription is too old: the snapshot would expire in less than an hour.")
		}
		labels, err := json.Marshal(given.Labels)
		if err != nil {
			return err
		}
		s := &snapshot{id: q.IDs[0], topic: from.topic, expires: expires.UnixMilli(), labels: given.Labels, of: from.of}
		if err := tx.QueryRow("INSERT INTO gcp_pubsub_snapshots(project, id, topic, after, expires, labels) VALUES(?,?,?,coalesce((SELECT message FROM gcp_pubsub_issued), 0),?,?) RETURNING seq",
			e.project(), s.id, s.topic, s.expires, string(labels)).Scan(&s.seq); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO gcp_pubsub_snapshot_messages(snapshot, message) SELECT ?, m.seq"+backlog, s.seq, from.seq, from.horizon(q.Now)); err != nil {
			return err
		}
		reply = e.snapshotReply(s)
		return nil
	})
	return reply, err
}

func (e *Engine) getSnapshot(q *rest.Request) (reply any, err error) {
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.loadSnapshot(tx, q.IDs[0])
		if err == nil {
			reply = e.snapshotReply(s)
		}
		return err
	})
	return reply, err
}

func (e *Engine) listSnapshots(q *rest.Request) (any, error) {
	all := []map[string]any{}
	err := e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		found, err := e.snapshots(tx, "1")
		for _, s := range found {
			all = append(all, e.snapshotReply(s))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "snapshots", maxPage, all, nameOf)
}

func (e *Engine) patchSnapshot(q *rest.Request) (reply any, err error) {
	type labelled struct {
		Name       string          `json:"name,omitempty"`
		Labels     rest.Labels     `json:"labels,omitempty"`
		Topic      json.RawMessage `json:"topic,omitempty"`
		ExpireTime json.RawMessage `json:"expireTime,omitempty"`
	}
	var given struct {
		Snapshot   labelled `json:"snapshot"`
		UpdateMask string   `json:"updateMask"`
	}
	if err := q.Decode("UpdateSnapshotRequest", whySnapshot, &given); err != nil {
		return nil, err
	}
	err = e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.loadSnapshot(tx, q.IDs[0])
		if err != nil {
			return err
		}
		var changed labelled
		if err := rest.Merge(given.UpdateMask, []string{"labels"}, labelled{Labels: s.labels}, given.Snapshot, &changed); err != nil {
			return err
		}
		s.labels = changed.Labels
		reply = e.snapshotReply(s)
		raw, err := json.Marshal(s.labels)
		if err == nil {
			_, err = tx.Exec("UPDATE gcp_pubsub_snapshots SET labels=? WHERE seq=?", string(raw), s.seq)
		}
		return err
	})
	return reply, err
}

func (e *Engine) deleteSnapshot(q *rest.Request) (any, error) {
	return struct{}{}, e.transact(q.Context, q.Now, func(tx *sql.Tx) error {
		s, err := e.loadSnapshot(tx, q.IDs[0])
		if err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM gcp_pubsub_snapshots WHERE seq=?", s.seq); err != nil {
			return err
		}
		return e.collect(tx, s.topic, q.Now)
	})
}
