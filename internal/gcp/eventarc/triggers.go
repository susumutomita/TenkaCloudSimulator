package eventarc

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/regional"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// destination is workflows/LOCATION/ID or functions/LOCATION/ID. A delivery has
// its own, because an event goes to where its trigger pointed when it happened.
const schema = `CREATE TABLE IF NOT EXISTS gcp_eventarc_triggers(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, location TEXT NOT NULL, id TEXT NOT NULL, uid TEXT NOT NULL,
 type TEXT NOT NULL, bucket TEXT NOT NULL, destination TEXT NOT NULL, once INTEGER NOT NULL, labels TEXT NOT NULL,
 created TEXT NOT NULL, updated TEXT NOT NULL, code TEXT NOT NULL DEFAULT '', problem TEXT NOT NULL DEFAULT '', dropped INTEGER NOT NULL DEFAULT 0,
 UNIQUE(project, location, id));
CREATE INDEX IF NOT EXISTS gcp_eventarc_triggers_of ON gcp_eventarc_triggers(bucket, type);
CREATE TABLE IF NOT EXISTS gcp_eventarc_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, source INTEGER NOT NULL REFERENCES gcp_eventarc_triggers(seq) ON DELETE CASCADE,
 type TEXT NOT NULL, destination TEXT NOT NULL, bucket TEXT NOT NULL, object TEXT NOT NULL, at TEXT NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS gcp_eventarc_deliveries_of ON gcp_eventarc_deliveries(source)`

const (
	maxTriggers   = 50
	maxDeliveries = 1000 // that wait, of all triggers
	typePrefix    = "google.cloud.storage.object.v1."
)

// Watch makes the changes of the objects of Cloud Storage events, in the
// transaction that changes the object and whatever changes it. An event goes to
// the oldest triggers first, as far as there is room. Each trigger counts the
// events that it had no room for, and they do not disturb the change.
func (e *Engine) Watch() error {
	push := func(row, verb string) string {
		matching := " FROM gcp_eventarc_triggers WHERE bucket=" + row + ".bucket AND type='" + typePrefix + verb + "'"
		room := fmt.Sprintf(" ORDER BY seq LIMIT max(0, %d-(SELECT COUNT(*) FROM gcp_eventarc_deliveries))", maxDeliveries)
		return fmt.Sprintf(`UPDATE gcp_eventarc_triggers SET dropped=dropped+1 WHERE seq IN (SELECT seq%[2]s) AND seq NOT IN (SELECT seq%[2]s%[3]s);
INSERT INTO gcp_eventarc_deliveries(source,type,destination,bucket,object,at) SELECT seq,type,destination,bucket,json_object('name',%[1]s.name,'contentType',%[1]s.content_type,'metadata',%[1]s.metadata,
 'generation',%[1]s.generation,'metageneration',%[1]s.metageneration,'size',length(%[1]s.data),'crc32c',%[1]s.crc32c,'md5',%[1]s.md5,'created',%[1]s.created,'updated',%[1]s.updated),
 strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ','now')%[2]s%[3]s;
`, row, matching, room)
	}
	statements := ""
	for _, t := range []struct{ name, when, body string }{
		{"written", "INSERT ON gcp_storage_objects", push("NEW", "finalized")},
		{"replaced", "UPDATE ON gcp_storage_objects WHEN NEW.generation<>OLD.generation", push("OLD", "deleted") + push("NEW", "finalized")},
		{"changed", "UPDATE ON gcp_storage_objects WHEN NEW.generation=OLD.generation", push("NEW", "metadataUpdated")},
		{"deleted", "DELETE ON gcp_storage_objects", push("OLD", "deleted")},
	} {
		statements += "DROP TRIGGER IF EXISTS gcp_eventarc_" + t.name + "; CREATE TRIGGER gcp_eventarc_" + t.name + " AFTER " + t.when + " BEGIN\n" + t.body + "END;\n"
	}
	_, err := e.region.DB.Exec(statements)
	return err
}

// Filter is a google.cloud.eventarc.v1.EventFilter.
type Filter struct {
	Attribute string `json:"attribute"`
	Value     string `json:"value"`
	Operator  string `json:"operator,omitempty"`
}

// trigger is a google.cloud.eventarc.v1.Trigger.
type trigger struct {
	Name         string               `json:"name,omitempty"`
	UID          string               `json:"uid,omitempty"`
	CreateTime   string               `json:"createTime,omitempty"`
	UpdateTime   string               `json:"updateTime,omitempty"`
	EventFilters []Filter             `json:"eventFilters,omitempty"`
	Destination  destination          `json:"destination,omitzero"`
	Labels       rest.Labels          `json:"labels,omitempty"`
	Conditions   map[string]condition `json:"conditions,omitempty"`
	ContentType  string               `json:"eventDataContentType,omitempty"`
	RetryPolicy  *retryPolicy         `json:"retryPolicy,omitempty"`
	Etag         string               `json:"etag,omitempty"`
	id           string
	seq          int64
}

type destination struct {
	Workflow      string `json:"workflow,omitempty"`
	CloudFunction string `json:"cloudFunction,omitempty"`
}

type condition struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

type retryPolicy struct {
	MaxAttempts int `json:"maxAttempts,omitempty"`
}

var (
	triggerID = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	workflow  = regexp.MustCompile(`^locations/([a-z0-9-]{1,63})/workflows/([A-Za-z0-9_-]{1,64})$`)
)

func validID(collection, id string) bool {
	switch collection {
	case "triggers":
		return len(id) <= 70 && triggerID.MatchString(id) // The ID of a function and seven characters.
	case "providers":
		return len(id) <= 100
	case "operations":
		return regional.ValidOperation(id)
	}
	return false
}

// watched is what the filters of a trigger select.
type watched struct{ eventType, bucket string }

// readFilters reads the event type and the bucket from filters, and refuses what no
// event of the simulator can match.
func readFilters(filters []Filter) (w watched, err error) {
	for _, f := range filters {
		if f.Operator != "" {
			return w, rest.Invalid("The events of Cloud Storage are filtered by exact values, so a filter has no operator.")
		}
		to := map[string]*string{"type": &w.eventType, "bucket": &w.bucket}[f.Attribute]
		switch {
		case to == nil:
			return w, rest.Invalid("There is no filter for the attribute %.64q. The events of Cloud Storage have type and bucket.", f.Attribute)
		case *to != "" || f.Value == "":
			return w, rest.Invalid("The filter for %s needs one value.", f.Attribute)
		}
		*to = f.Value
	}
	if w.eventType == "" {
		return w, rest.Invalid("A trigger needs a filter for the attribute type.")
	}
	if err := checkType(w.eventType); err != nil {
		return w, err
	}
	if w.bucket == "" {
		return w, rest.Invalid("The events of Cloud Storage need a filter for the attribute bucket.")
	}
	return w, nil
}

func checkType(name string) error {
	switch {
	case slices.ContainsFunc(eventTypes, func(t eventType) bool { return typePrefix+t.verb == name }):
		return nil
	case name == typePrefix+"archived":
		return rest.Invalid("The buckets of the simulator keep no older versions of an object, so there are no events of the type %s.", name)
	case name == "google.cloud.pubsub.topic.v1.messagePublished", name == "google.cloud.audit.log.v1.written":
		return rest.Invalid("The simulator does not deliver events of the type %s. It has the ones of Cloud Storage.", name)
	}
	return rest.Invalid("There is no event type %.100q in the simulator. providers.list has the ones that it delivers.", name)
}

// checkBucket refuses a bucket from which the trigger could receive nothing.
func (e *Engine) checkBucket(tx *sql.Tx, location, bucket string) error {
	var project, at string
	err := tx.QueryRow("SELECT project, location FROM gcp_storage_buckets WHERE environment=? AND name=?", e.config.Environment, bucket).Scan(&project, &at)
	if errors.Is(err, sql.ErrNoRows) || err == nil && project != e.config.Project {
		return rest.Invalid("The bucket %.100q does not exist in the project.", bucket)
	}
	if err != nil {
		return err
	}
	if at = strings.ToLower(at); at != location {
		return rest.Invalid("The bucket %.100q is in %s and the trigger in %s. A trigger is in the location of its bucket.", bucket, at, location)
	}
	return nil
}

const columns = "seq, location, id, uid, type, bucket, destination, once, labels, created, updated, code, problem, dropped"

func (e *Engine) load(tx *sql.Tx, where string, args ...any) ([]trigger, error) {
	rows, err := tx.Query("SELECT "+columns+" FROM gcp_eventarc_triggers WHERE project=? AND "+where, append([]any{e.config.Project}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []trigger{}
	for rows.Next() {
		t := trigger{ContentType: "application/json"}
		var location, eventType, bucket, to, labels, code, problem string
		var once bool
		var dropped int64
		if err := rows.Scan(&t.seq, &location, &t.id, &t.UID, &eventType, &bucket, &to, &once, &labels, &t.CreateTime, &t.UpdateTime, &code, &problem, &dropped); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(labels), &t.Labels); err != nil {
			return nil, err
		}
		t.Name = e.region.Resource(location, "triggers", t.id)
		t.EventFilters = []Filter{{Attribute: "type", Value: eventType}, {Attribute: "bucket", Value: bucket}}
		kind, at, id := split(to)
		if name := e.region.Resource(at, kind, id); kind == "workflows" {
			t.Destination.Workflow = name
		} else {
			t.Destination.CloudFunction = name
		}
		if once {
			t.RetryPolicy = &retryPolicy{MaxAttempts: 1}
		}
		t.Conditions = map[string]condition{}
		if code != "" {
			t.Conditions["delivery"] = condition{code, problem}
		}
		if dropped > 0 {
			t.Conditions["queue"] = condition{"RESOURCE_EXHAUSTED", fmt.Sprintf("%d events were lost because %d deliveries waited, as many as the simulator keeps.", dropped, maxDeliveries)}
		}
		t.Etag = fmt.Sprintf("%d-%s", t.seq, t.UpdateTime)
		all = append(all, t)
	}
	return all, rows.Err()
}

func split(to string) (kind, location, id string) {
	parts := strings.SplitN(to, "/", 3)
	return parts[0], parts[1], parts[2]
}

func (e *Engine) find(tx *sql.Tx, location, id string) (trigger, error) {
	found, err := e.load(tx, "location=? AND id=?", location, id)
	if err == nil && len(found) == 0 {
		err = rest.NotFound("The trigger %s does not exist.", e.region.Resource(location, "triggers", id))
	}
	if err != nil {
		return trigger{}, err
	}
	return found[0], nil
}

// insert stores a new trigger. to is its destination.
func (e *Engine) insert(tx *sql.Tx, location, id, to string, w watched, once bool, labels rest.Labels) error {
	if err := e.checkBucket(tx, location, w.bucket); err != nil {
		return err
	}
	var exists bool
	var count int
	if err := tx.QueryRow("SELECT COUNT(*), TOTAL(location=? AND id=?)>0 FROM gcp_eventarc_triggers WHERE project=?", location, id, e.config.Project).Scan(&count, &exists); err != nil {
		return err
	}
	if exists {
		return rest.Exists("The trigger %s already exists.", e.region.Resource(location, "triggers", id))
	}
	if count >= maxTriggers {
		return rest.Exhausted("The simulator holds at most %d triggers.", maxTriggers)
	}
	marks, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	now := rest.Stamp(e.config.Now())
	_, err = tx.Exec("INSERT INTO gcp_eventarc_triggers(project,location,id,uid,type,bucket,destination,once,labels,created,updated) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
		e.config.Project, location, id, newUUID(), w.eventType, w.bucket, to, once, string(marks), now, now)
	return err
}

// Binding is the trigger of a function.
type Binding struct {
	Location, Bucket, Type string // of the events
	At, Function           string // its location and ID
	Once                   bool   // a failed delivery is not repeated
}

// Bind creates the trigger of a function in tx and returns its name.
func (e *Engine) Bind(tx *sql.Tx, b Binding) (string, error) {
	if !slices.Contains(e.config.Locations, b.Location) {
		return "", rest.Invalid("There is no trigger region %.64q. The simulator has %s.", b.Location, strings.Join(e.config.Locations, ", "))
	}
	digits, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return "", err
	}
	id := fmt.Sprintf("%s-%d", b.Function, 100000+digits.Int64())
	w, err := readFilters([]Filter{{Attribute: "type", Value: b.Type}, {Attribute: "bucket", Value: b.Bucket}})
	if err != nil {
		return "", err
	}
	e.watching.Store(true)
	return e.region.Resource(b.Location, "triggers", id), e.insert(tx, b.Location, id, "functions/"+b.At+"/"+b.Function, w, b.Once, nil)
}

// Unbind deletes the trigger of a function in tx with the deliveries that wait.
func (e *Engine) Unbind(tx *sql.Tx, at, function string) error {
	_, err := tx.Exec("DELETE FROM gcp_eventarc_triggers WHERE project=? AND destination=?", e.config.Project, "functions/"+at+"/"+function)
	return err
}

func newUUID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // It never fails.
	raw[6], raw[8] = raw[6]&0x0F|0x40, raw[8]&0x3F|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
}
