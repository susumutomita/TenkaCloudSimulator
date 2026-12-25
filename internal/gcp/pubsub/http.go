// Package pubsub serves a bounded native subset of the Pub/Sub v1 API. A topic
// really hands every message to its subscriptions, and pulls, deadlines,
// redelivery, ordering, filters, dead letters and seeks change stored state.
// There is no background work: a request first brings the state to its own time.
package pubsub

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Prefix is the provider-relative path of the API.
const Prefix = "/pubsub/v1/"

// Documented limits: https://docs.cloud.google.com/pubsub/quotas
const (
	maxPublish     = 10_000_000 // bytes of the messages of a request, and of a pull response
	maxBatch       = 1000       // messages of a publish request and of a pull response
	maxAttributes  = 100
	maxKey         = 256 // bytes of the key of an attribute
	maxValue       = 1024
	maxOrderingKey = 1024
	maxAckBody     = 512 << 10
)

// Local bounds. Those of a topic keep one full topic from taking all the room.
const (
	maxBody          = 64 << 10
	maxPublishBody   = 14 << 20 // maxPublish in base64 with its JSON
	maxTopics        = 100
	maxSubscriptions = 100
	maxAttached      = 20 // subscriptions of a topic, which each hold every message
	maxSnapshots     = 50
	topicMessages    = 2000
	topicBytes       = 16 << 20
	storedMessages   = 10000
	storedBytes      = 64 << 20
	maxPage          = 100
	pullWait         = 10 * time.Second
	maxWaiting       = 32 // pulls that wait for a message at once
	settleBatch      = 1000
)

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
	Stop           context.Context // ends the pulls that wait; nil never does
}

// Engine serves the API.
type Engine struct {
	db      *sql.DB
	api     rest.API
	stop    context.Context
	waiting chan struct{}

	mu      sync.Mutex
	wake    chan struct{} // is closed when a message may have become available
	trimmed time.Time     // the last removal of what the retention no longer holds
}

const schema = `
CREATE TABLE IF NOT EXISTS gcp_pubsub_issued(id INTEGER PRIMARY KEY CHECK(id=1), message INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS gcp_pubsub_topics(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, spec TEXT NOT NULL, UNIQUE(project, id));
CREATE TABLE IF NOT EXISTS gcp_pubsub_subscriptions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, topic INTEGER NOT NULL, detached INTEGER NOT NULL DEFAULT 0,
 expires INTEGER NOT NULL, spec TEXT NOT NULL, UNIQUE(project, id));
CREATE INDEX IF NOT EXISTS gcp_pubsub_subscriptions_topic ON gcp_pubsub_subscriptions(topic);
CREATE TABLE IF NOT EXISTS gcp_pubsub_snapshots(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, id TEXT NOT NULL, topic INTEGER NOT NULL, after INTEGER NOT NULL,
 expires INTEGER NOT NULL, labels TEXT NOT NULL, UNIQUE(project, id));
CREATE TABLE IF NOT EXISTS gcp_pubsub_messages(
 seq INTEGER PRIMARY KEY, project TEXT NOT NULL, topic INTEGER NOT NULL, published INTEGER NOT NULL, bytes INTEGER NOT NULL,
 ordering TEXT NOT NULL, attributes TEXT NOT NULL, data BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS gcp_pubsub_messages_topic ON gcp_pubsub_messages(topic, published, bytes);
CREATE INDEX IF NOT EXISTS gcp_pubsub_messages_project ON gcp_pubsub_messages(project, topic, bytes);
CREATE INDEX IF NOT EXISTS gcp_pubsub_messages_ordering ON gcp_pubsub_messages(topic, ordering);
CREATE TABLE IF NOT EXISTS gcp_pubsub_deliveries(
 subscription INTEGER NOT NULL REFERENCES gcp_pubsub_subscriptions(seq) ON DELETE CASCADE,
 message INTEGER NOT NULL REFERENCES gcp_pubsub_messages(seq) ON DELETE CASCADE,
 state TEXT NOT NULL CHECK(state IN ('ready','leased','held','acked')),
 due INTEGER NOT NULL, failures INTEGER NOT NULL DEFAULT 0, lease TEXT NOT NULL DEFAULT '', PRIMARY KEY(subscription, message)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS gcp_pubsub_deliveries_message ON gcp_pubsub_deliveries(message);
CREATE INDEX IF NOT EXISTS gcp_pubsub_deliveries_due ON gcp_pubsub_deliveries(due) WHERE state='leased';
CREATE TABLE IF NOT EXISTS gcp_pubsub_snapshot_messages(
 snapshot INTEGER NOT NULL REFERENCES gcp_pubsub_snapshots(seq) ON DELETE CASCADE,
 message INTEGER NOT NULL REFERENCES gcp_pubsub_messages(seq) ON DELETE CASCADE, PRIMARY KEY(snapshot, message)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS gcp_pubsub_snapshot_messages_message ON gcp_pubsub_snapshot_messages(message);`

var resourceID = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._~+%-]{2,254}$`)

func validID(_, id string) bool { return resourceID.MatchString(id) && !strings.HasPrefix(id, "goog") }

func New(db *sql.DB, config Config) (*Engine, error) {
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Stop == nil {
		config.Stop = context.Background()
	}
	e := &Engine{db: db, stop: config.Stop, waiting: make(chan struct{}, maxWaiting), wake: make(chan struct{})}
	paging := []string{"pageSize", "pageToken"}
	e.api = rest.API{Name: "Pub/Sub", Prefix: Prefix, ValidID: validID,
		Config: rest.Config{Project: config.Project, Owner: config.Owner, Subject: config.Subject, Now: config.Now},
		Methods: map[string]rest.Method{
			"PUT topics/*":                           {ID: "projects.topics.create", Permission: "pubsub.topics.create", Body: maxBody, Serve: e.createTopic},
			"GET topics":                             {ID: "projects.topics.list", Permission: "pubsub.topics.list", Query: paging, Serve: e.listTopics},
			"GET topics/*":                           {ID: "projects.topics.get", Permission: "pubsub.topics.get", Serve: e.getTopic},
			"PATCH topics/*":                         {ID: "projects.topics.patch", Permission: "pubsub.topics.update", Body: maxBody, Serve: e.patchTopic},
			"DELETE topics/*":                        {ID: "projects.topics.delete", Permission: "pubsub.topics.delete", Serve: e.deleteTopic},
			"POST topics/*:publish":                  {ID: "projects.topics.publish", Permission: "pubsub.topics.publish", Body: maxPublishBody, Serve: e.publish},
			"GET topics/*/subscriptions":             {ID: "projects.topics.subscriptions.list", Permission: "pubsub.topics.get", Query: paging, Serve: e.listTopicSubscriptions},
			"GET topics/*/snapshots":                 {ID: "projects.topics.snapshots.list", Permission: "pubsub.topics.get", Query: paging, Serve: e.listTopicSnapshots},
			"PUT subscriptions/*":                    {ID: "projects.subscriptions.create", Permission: "pubsub.subscriptions.create", Body: maxBody, Serve: e.createSubscription},
			"GET subscriptions":                      {ID: "projects.subscriptions.list", Permission: "pubsub.subscriptions.list", Query: paging, Serve: e.listSubscriptions},
			"GET subscriptions/*":                    {ID: "projects.subscriptions.get", Permission: "pubsub.subscriptions.get", Serve: e.getSubscription},
			"PATCH subscriptions/*":                  {ID: "projects.subscriptions.patch", Permission: "pubsub.subscriptions.update", Body: maxBody, Serve: e.patchSubscription},
			"DELETE subscriptions/*":                 {ID: "projects.subscriptions.delete", Permission: "pubsub.subscriptions.delete", Serve: e.deleteSubscription},
			"POST subscriptions/*:pull":              {ID: "projects.subscriptions.pull", Permission: "pubsub.subscriptions.consume", Body: maxBody, Serve: e.pull},
			"POST subscriptions/*:acknowledge":       {ID: "projects.subscriptions.acknowledge", Permission: "pubsub.subscriptions.consume", Body: maxAckBody, Serve: e.acknowledge},
			"POST subscriptions/*:modifyAckDeadline": {ID: "projects.subscriptions.modifyAckDeadline", Permission: "pubsub.subscriptions.consume", Body: maxAckBody, Serve: e.modifyAckDeadline},
			"POST subscriptions/*:seek":              {ID: "projects.subscriptions.seek", Permission: "pubsub.subscriptions.consume", Body: maxBody, Serve: e.seek},
			"POST subscriptions/*:detach":            {ID: "projects.subscriptions.detach", Permission: "pubsub.topics.detachSubscription", Serve: e.detach},
			"PUT snapshots/*":                        {ID: "projects.snapshots.create", Permission: "pubsub.snapshots.create", Body: maxBody, Serve: e.createSnapshot},
			"GET snapshots":                          {ID: "projects.snapshots.list", Permission: "pubsub.snapshots.list", Query: paging, Serve: e.listSnapshots},
			"GET snapshots/*":                        {ID: "projects.snapshots.get", Permission: "pubsub.snapshots.get", Serve: e.getSnapshot},
			"PATCH snapshots/*":                      {ID: "projects.snapshots.patch", Permission: "pubsub.snapshots.update", Body: maxBody, Serve: e.patchSnapshot},
			"DELETE snapshots/*":                     {ID: "projects.snapshots.delete", Permission: "pubsub.snapshots.delete", Serve: e.deleteSnapshot},
		},
		Unserved: map[string]string{
			"POST subscriptions/*:modifyPushConfig": "The simulator has only pull subscriptions. It sends nothing to an endpoint.",
			"PUT schemas/*":                         noSchemas, "POST schemas": noSchemas, "GET schemas": noSchemas, "GET schemas/*": noSchemas,
			"POST schemas:validate": noSchemas, "POST schemas:validateMessage": noSchemas,
		}}
	if db == nil {
		return nil, errors.New("Pub/Sub requires a database")
	}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	_, err := db.Exec(schema)
	return e, err
}

const noSchemas = "The simulator checks no message against a schema, so it stores none."

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) { e.api.ServeHTTP(w, r) }

// Methods lists the served methods of pubsub.v1.
func (e *Engine) Methods() []string { return e.api.IDs() }

// transact runs work on the state as it is at the time now.
func (e *Engine) transact(ctx context.Context, now time.Time, work func(*sql.Tx) error) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	trim := e.trimDue(now)
	forwarded, err := e.settle(tx, now, trim)
	if err != nil {
		return err
	}
	if err := work(tx); err != nil {
		return err // The next request settles the same again.
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if trim {
		e.trimDone(now)
	}
	if forwarded {
		e.notify()
	}
	return nil
}

// notify wakes the pulls that wait.
func (e *Engine) notify() {
	e.mu.Lock()
	defer e.mu.Unlock()
	close(e.wake)
	e.wake = make(chan struct{})
}

// awake is closed by the next notify. A pull takes it before it looks for
// messages, so that it misses none.
func (e *Engine) awake() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wake
}
