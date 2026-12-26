package pubsub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

// client calls the engine at a time that the test sets.
type client struct {
	*testing.T
	db  *storagefault.DB
	e   *Engine
	now time.Time
}

func newClient(t *testing.T) *client {
	db := storagefault.Open(t)
	c := &client{T: t, db: db, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	var err error
	if c.e, err = New(db.DB, Config{Project: "demo", Owner: "owner", Now: func() time.Time { return c.now },
		Subject: func(context.Context) (string, bool) { return "owner", true }}); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *client) call(code int, method, path, body string) (reply map[string]any) {
	c.Helper()
	r := httptest.NewRequest(method, Prefix+"projects/demo/"+path, strings.NewReader(strings.ReplaceAll(body, "@", "projects/demo/")))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if strings.HasSuffix(path, ":pull") && !strings.Contains(body, "returnImmediately") {
		c.e.ServeHTTP(w, r) // it waits for a message that another request publishes
	} else {
		trimmed := c.e.trimmed
		c.db.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.e.trimmed = trimmed // what an attempt removed is there again
			c.e.ServeHTTP(w, r)
		}), w, r)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != code {
		c.Fatalf("%s %s %.300s: %d %s, want %d", method, path, body, w.Code, w.Body, code)
	}
	return reply
}

// publish sends one message for each text, under one ordering key.
func (c *client) publish(topic, key string, texts ...string) {
	c.Helper()
	messages := []string{}
	for _, text := range texts {
		messages = append(messages, fmt.Sprintf(`{"data":%q,"attributes":{"text":%q},"orderingKey":%q}`, base64.StdEncoding.EncodeToString([]byte(text)), text, key))
	}
	c.call(200, "POST", "topics/"+topic+":publish", `{"messages":[`+strings.Join(messages, ",")+`]}`)
}

type delivery struct {
	text, ack string
	attempt   float64
	message   map[string]any
}

// pull takes what is available now and compares the texts.
func (c *client) pull(subscription string, want ...string) []delivery {
	c.Helper()
	got, texts := []delivery{}, []string{}
	list, _ := c.call(200, "POST", "subscriptions/"+subscription+":pull", `{"maxMessages":100,"returnImmediately":true}`)["receivedMessages"].([]any)
	for _, item := range list {
		r := item.(map[string]any)
		m := r["message"].(map[string]any)
		data, _ := base64.StdEncoding.DecodeString(m["data"].(string))
		attempt, _ := r["deliveryAttempt"].(float64)
		got, texts = append(got, delivery{string(data), r["ackId"].(string), attempt, m}), append(texts, string(data))
	}
	if !slices.Equal(texts, want) {
		c.Fatalf("%s delivered %q, want %q", subscription, texts, want)
	}
	return got
}

func (c *client) answer(code int, subscription, verb, more string, ds ...delivery) map[string]any {
	c.Helper()
	ids := []string{}
	for _, d := range ds {
		ids = append(ids, d.ack)
	}
	raw, _ := json.Marshal(ids)
	return c.call(code, "POST", "subscriptions/"+subscription+":"+verb, `{"ackIds":`+string(raw)+more+`}`)
}

func (c *client) stored() (messages int) {
	c.Helper()
	if err := c.e.db.QueryRow("SELECT count(*) FROM gcp_pubsub_messages").Scan(&messages); err != nil {
		c.Fatal(err)
	}
	return messages
}

// Every subscription gets every message until it acknowledges it. What has no
// reader left is not kept.
func TestDeliveryUntilAcknowledged(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", `{}`)
	c.publish("news", "", "before")
	for _, id := range []string{"one", "two"} {
		c.call(200, "PUT", "subscriptions/"+id, `{"topic":"@topics/news"}`)
	}
	c.publish("news", "", "a", "b")
	first := c.pull("one", "a", "b")
	c.pull("one")
	c.answer(200, "one", "acknowledge", "", first[0])
	c.answer(200, "one", "modifyAckDeadline", `,"ackDeadlineSeconds":30`, first[1])
	c.now = c.now.Add(10 * time.Second)
	c.pull("one") // a is gone and b has more time.
	c.now = c.now.Add(20 * time.Second)
	again := c.pull("one", "b")
	c.answer(200, "one", "acknowledge", "", first[1]) // The old ID says nothing about the new delivery.
	c.answer(200, "one", "modifyAckDeadline", `,"ackDeadlineSeconds":0`, again[0])
	c.answer(200, "one", "acknowledge", "", c.pull("one", "b")...)
	if c.stored() != 2 {
		t.Fatal("the messages of the other subscription", c.stored())
	}
	c.answer(200, "two", "acknowledge", "", c.pull("two", "a", "b")...)
	if c.stored() != 0 {
		t.Fatal("acknowledged messages are kept")
	}
	c.answer(400, "two", "acknowledge", "", first[0]) // Of another subscription.
	c.publish("news", "", "old")
	c.now = c.now.Add(7*24*time.Hour + time.Second)
	c.pull("one")
	c.publish("news", "", "new")
	c.call(200, "DELETE", "topics/news", "")
	if got := c.call(200, "GET", "subscriptions/one", ""); got["topic"] != "_deleted-topic_" {
		t.Fatal(got)
	}
	c.pull("one", "new")
	c.now = c.now.Add(32 * 24 * time.Hour) // Nobody used the subscriptions for 31 days.
	c.call(404, "GET", "subscriptions/one", "")
	if left := c.call(200, "GET", "subscriptions", ""); len(left) != 0 || c.stored() != 0 {
		t.Fatal("an expired subscription keeps messages")
	}
}

// With exactly-once delivery an ID that is too late fails by name, and the
// others of the request still count.
func TestExactlyOnceNamesLateAcknowledgments(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", `{}`)
	c.call(200, "PUT", "subscriptions/once", `{"topic":"@topics/news","enableExactlyOnceDelivery":true}`)
	c.publish("news", "", "a", "b")
	got := c.pull("once", "a", "b")
	c.answer(200, "once", "modifyAckDeadline", `,"ackDeadlineSeconds":300`, got[1])
	c.now = c.now.Add(time.Minute)
	refused := c.answer(400, "once", "acknowledge", "", got...)["error"].(map[string]any)
	failed := refused["details"].([]any)[0].(map[string]any)["metadata"].(map[string]any)
	if len(failed) != 1 || failed[got[0].ack] != "PERMANENT_FAILURE_INVALID_ACK_ID" {
		t.Fatal(refused)
	}
	c.now = c.now.Add(time.Hour)
	c.pull("once", "a")
}

// Under a key, nothing passes a message that is not acknowledged. After a
// failure, all that follows it comes again.
func TestOrderingKeys(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", `{}`)
	c.call(200, "PUT", "subscriptions/ordered", `{"topic":"@topics/news","enableMessageOrdering":true}`)
	c.publish("news", "k", "1", "2")
	c.publish("news", "", "free")
	got := c.pull("ordered", "1", "2", "free")
	c.publish("news", "k", "3")
	c.publish("news", "other", "x")
	c.pull("ordered", "x")
	c.answer(200, "ordered", "acknowledge", "", got[1], got[2]) // 2 waits for 1.
	c.pull("ordered")
	c.answer(200, "ordered", "modifyAckDeadline", `,"ackDeadlineSeconds":0`, got[0])
	got = c.pull("ordered", "1", "2", "3")
	c.answer(200, "ordered", "acknowledge", "", got[2], got[1])
	c.answer(200, "ordered", "acknowledge", "", got[0])
	c.now = c.now.Add(time.Hour)
	c.answer(200, "ordered", "acknowledge", "", c.pull("ordered", "x")...)
	// Several deadlines that end at once bring back what follows the first of them.
	c.publish("news", "k", "4", "5", "6")
	c.publish("news", "l", "7", "8")
	c.answer(200, "ordered", "acknowledge", "", c.pull("ordered", "4", "5", "6", "7", "8")[1])
	c.now = c.now.Add(time.Minute)
	c.answer(200, "ordered", "acknowledge", "", c.pull("ordered", "4", "5", "6", "7", "8")...)
	// An acknowledgment does not wait for a message that is gone.
	c.call(200, "PATCH", "subscriptions/ordered", `{"subscription":{"messageRetentionDuration":"600s","ackDeadlineSeconds":600},"updateMask":"messageRetentionDuration,ackDeadlineSeconds"}`)
	c.publish("news", "k", "old")
	c.now = c.now.Add(300 * time.Second)
	c.publish("news", "k", "newer")
	c.answer(200, "ordered", "acknowledge", "", c.pull("ordered", "old", "newer")[1])
	c.publish("news", "k", "last")
	c.pull("ordered")
	c.now = c.now.Add(400 * time.Second)
	c.pull("ordered", "last")
}

// A message that fails as often as the policy allows moves to the dead-letter
// topic, after waits that grow. It stays while that topic does not exist.
func TestRetriesAndDeadLetters(t *testing.T) {
	c := newClient(t)
	for _, id := range []string{"work", "dead"} {
		c.call(200, "PUT", "topics/"+id, `{}`)
	}
	const policy = `"deadLetterPolicy":{"deadLetterTopic":"@topics/%s"},"retryPolicy":{"minimumBackoff":"10s","maximumBackoff":"25s"}`
	c.call(400, "PUT", "subscriptions/worker", `{"topic":"@topics/work",`+fmt.Sprintf(policy, "work")+`}`)
	c.call(404, "PUT", "subscriptions/worker", `{"topic":"@topics/work",`+fmt.Sprintf(policy, "none")+`}`)
	c.call(200, "PUT", "subscriptions/worker", `{"topic":"@topics/work",`+fmt.Sprintf(policy, "dead")+`}`)
	c.call(200, "PUT", "subscriptions/graves", `{"topic":"@topics/dead"}`)
	c.publish("work", "", "poison")
	for i, wait := range []int{10, 20, 25, 25} {
		got := c.pull("worker", "poison")
		if got[0].attempt != float64(i+1) {
			t.Fatal("attempt", got[0].attempt)
		}
		c.answer(200, "worker", "modifyAckDeadline", `,"ackDeadlineSeconds":0`, got...)
		c.now = c.now.Add(time.Duration(wait)*time.Second - time.Millisecond)
		c.pull("worker")
		c.now = c.now.Add(time.Millisecond)
	}
	c.pull("worker", "poison")
	c.now = c.now.Add(10 * time.Second) // The deadline of the fifth attempt.
	c.pull("worker")
	attributes := c.pull("graves", "poison")[0].message["attributes"].(map[string]any)
	if attributes["CloudPubSubDeadLetterSourceDeliveryCount"] != "5" || attributes["CloudPubSubDeadLetterSourceSubscription"] != "worker" || attributes["text"] != "poison" {
		t.Fatal(attributes)
	}
	c.call(200, "DELETE", "topics/dead", "")
	c.publish("work", "", "stuck")
	for range 7 {
		c.answer(200, "worker", "modifyAckDeadline", `,"ackDeadlineSeconds":0`, c.pull("worker", "stuck")...)
		c.now = c.now.Add(25 * time.Second)
	}
}

// The limit of a topic counts what the state file holds: JSON writes "<" as six
// bytes.
func TestTopicCountsStoredBytes(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", `{}`)
	c.call(200, "PUT", "subscriptions/reader", `{"topic":"@topics/news"}`)
	attributes := make([]string, 90)
	for i := range attributes {
		attributes[i] = fmt.Sprintf(`"a%d":"%s"`, i, strings.Repeat("<", 1000))
	}
	message := `{"attributes":{` + strings.Join(attributes, ",") + `}}`
	batch := `{"messages":[` + strings.Join(slices.Repeat([]string{message}, 20), ",") + `]}`
	c.call(200, "POST", "topics/news:publish", batch)
	c.call(429, "POST", "topics/news:publish", batch)
}

// A dead-letter topic takes what fits, and the rest stays.
func TestFullDeadLetterTopic(t *testing.T) {
	c := newClient(t)
	for _, id := range []string{"work", "dead"} {
		c.call(200, "PUT", "topics/"+id, `{}`)
	}
	c.call(200, "PUT", "subscriptions/worker", `{"topic":"@topics/work","deadLetterPolicy":{"deadLetterTopic":"@topics/dead"}}`)
	c.call(200, "PUT", "subscriptions/graves", `{"topic":"@topics/dead"}`)
	c.publish("dead", "", slices.Repeat([]string{"x"}, maxBatch)...)
	c.publish("dead", "", slices.Repeat([]string{"x"}, topicMessages-maxBatch-2)...)
	c.publish("work", "", "a", "b", "c", "d")
	for range 4 {
		c.answer(200, "worker", "modifyAckDeadline", `,"ackDeadlineSeconds":0`, c.pull("worker", "a", "b", "c", "d")...)
	}
	c.pull("worker", "a", "b", "c", "d")
	c.now = c.now.Add(10 * time.Second)
	c.pull("worker", "c", "d")
	if stored := c.stored(); stored != topicMessages+2 {
		t.Fatal(stored)
	}
	c.call(200, "DELETE", "topics/dead", "")
	c.call(200, "PATCH", "subscriptions/worker", `{"subscription":{"ackDeadlineSeconds":20},"updateMask":"ackDeadlineSeconds"}`)
	c.call(404, "PATCH", "subscriptions/worker", `{"subscription":{"deadLetterPolicy":{"deadLetterTopic":"@topics/none"}},"updateMask":"deadLetterPolicy"}`)
}

// A seek returns to a snapshot or a time, and a filter holds for it as well.
func TestSeekAndSnapshots(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", `{"messageRetentionDuration":"3600s"}`)
	c.call(200, "PUT", "subscriptions/reader", `{"topic":"@topics/news","filter":"NOT hasPrefix(attributes.text, \"no\")"}`)
	c.publish("news", "", "a", "no", "b")
	c.answer(200, "reader", "acknowledge", "", c.pull("reader", "a", "b")[0])
	made := c.call(200, "PUT", "snapshots/before", `{"subscription":"@subscriptions/reader"}`)
	if made["expireTime"] != "2026-01-09T03:04:05Z" || made["topic"] != "projects/demo/topics/news" {
		t.Fatal(made)
	}
	c.now = c.now.Add(time.Minute)
	c.publish("news", "", "c")
	c.answer(200, "reader", "acknowledge", "", c.pull("reader", "b", "c")...)
	c.call(200, "POST", "subscriptions/reader:seek", `{"snapshot":"@snapshots/before"}`)
	c.pull("reader", "b", "c")
	c.call(200, "POST", "subscriptions/reader:seek", `{"time":"2026-01-02T03:05:00Z"}`)
	c.pull("reader", "c")
	c.call(200, "PUT", "subscriptions/late", `{"topic":"@topics/news"}`)
	c.pull("late")
	c.call(200, "POST", "subscriptions/late:seek", `{"time":"2026-01-02T00:00:00Z"}`)
	c.pull("late", "a", "no", "b", "c") // The topic retains what was published before the subscription.
	c.call(200, "POST", "subscriptions/late:seek", `{"time":"2027-01-02T00:00:00Z"}`)
	c.pull("late")
	c.call(400, "POST", "subscriptions/late:seek", `{}`)
	c.call(200, "PUT", "topics/other", `{}`)
	c.call(200, "PUT", "subscriptions/other", `{"topic":"@topics/other"}`)
	c.call(400, "POST", "subscriptions/other:seek", `{"snapshot":"@snapshots/before"}`)
	c.call(200, "POST", "subscriptions/late:detach", "")
	c.call(400, "POST", "subscriptions/late:pull", `{"maxMessages":1}`)
	c.now = c.now.Add(6*24*time.Hour + 23*time.Hour + time.Minute)
	c.call(400, "PUT", "snapshots/short", `{"subscription":"@subscriptions/reader"}`) // c is too old for it.
	c.call(200, "GET", "snapshots/before", "")
	c.now = c.now.Add(time.Hour)
	c.call(404, "GET", "snapshots/before", "")
	c.publish("news", "", "d")
	if c.stored() != 1 {
		t.Fatal("messages stay after the retention and the snapshot", c.stored())
	}
}

// What was acknowledged comes back as long as the subscription or the topic retains it.
func TestRetention(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", `{}`)
	c.call(200, "PUT", "subscriptions/keeps", `{"topic":"@topics/news","messageRetentionDuration":"600s","retainAckedMessages":true}`)
	c.call(200, "PUT", "subscriptions/plain", `{"topic":"@topics/news","messageRetentionDuration":"600s"}`)
	back := func(subscription string, want ...string) {
		t.Helper()
		c.call(200, "POST", "subscriptions/"+subscription+":seek", `{"time":"2026-01-02T00:00:00Z"}`)
		if got := c.pull(subscription, want...); len(got) > 0 {
			c.answer(200, subscription, "acknowledge", "", got...)
		}
	}
	c.publish("news", "", "a")
	back("keeps", "a")
	back("plain", "a")
	c.now = c.now.Add(9 * time.Minute)
	back("keeps", "a")
	back("plain")
	c.now = c.now.Add(2 * time.Minute)
	back("keeps")
	c.call(200, "PATCH", "topics/news", `{"topic":{"messageRetentionDuration":"3600s"},"updateMask":"messageRetentionDuration"}`)
	c.publish("news", "", "b")
	back("plain", "b")
	c.now = c.now.Add(11 * time.Minute)
	back("keeps", "b")
	back("plain", "b")
	c.call(200, "PATCH", "topics/news", `{"topic":{},"updateMask":"messageRetentionDuration"}`)
	back("keeps")
	back("plain")
	c.call(400, "PUT", "subscriptions/both", `{"topic":"@topics/news","enableExactlyOnceDelivery":true,"enableMessageOrdering":true}`)
	for i := range maxTopics - 1 {
		c.call(200, "PUT", "topics/more"+strconv.Itoa(i), `{}`)
	}
	c.call(429, "PUT", "topics/over", `{}`)
}

func TestFilters(t *testing.T) {
	for filter, want := range map[string]string{
		`attributes:a`: "yes", `attributes.a = "1"`: "yes", `attributes.a="2"`: "no", `attributes.a != "2"`: "yes",
		`attributes.none != "2"`: "yes", `NOT attributes:a`: "no", `-attributes:none`: "yes", `NOT attributes:none AND attributes:a`: "yes",
		`attributes:none OR attributes.a="1"`: "yes", `(attributes:none OR attributes:a) AND attributes."b c" = "\u00e9"`: "yes",
		`hasPrefix(attributes.long, "ab")`: "yes", `hasPrefix(attributes.none, "")`: "no",
		`attributes:a AND attributes:a OR attributes:a`: "", `attributes:a and attributes:a`: "", `attributes.a = 1`: "", `attributes`: "", `(attributes:a`: "",
		`hasPrefix(attributes.a)`: "", `attributes.a = "\xff"`: "", `attributes:a)`: "", strings.Repeat("(", 256): "", strings.Repeat("-", 257): "",
	} {
		match, err := parseFilter(filter)
		if (err != nil) != (want == "") || err == nil && match(map[string]string{"a": "1", "b c": "é", "long": "abc"}) != (want == "yes") {
			t.Errorf("%.40s: %v, want %q", filter, err, want)
		}
	}
}

// One full topic leaves room for the others, and an old backlog makes room.
func TestRoomForMessages(t *testing.T) {
	c := newClient(t)
	for _, id := range []string{"full", "free"} {
		c.call(200, "PUT", "topics/"+id, `{}`)
		c.call(200, "PUT", "subscriptions/"+id, `{"topic":"@topics/`+id+`"}`)
	}
	for range topicMessages / maxBatch {
		c.publish("full", "", slices.Repeat([]string{"x"}, maxBatch)...)
	}
	c.call(429, "POST", "topics/full:publish", `{"messages":[{"data":"eA=="}]}`)
	c.publish("free", "", "y")
	c.now = c.now.Add(defaultRetention + time.Second)
	c.publish("full", "", "z")
	c.pull("full", "z")
	c.call(400, "POST", "topics/free:publish", `{"messages":[{}]}`)
	c.call(400, "POST", "topics/free:publish", `{"messages":[{"data":"eA==","messageId":"1"}]}`)
	c.call(400, "POST", "topics/free:publish", `{"messages":[{"attributes":{"google":"1"}}]}`)
}

// A pull waits for a message, and does not hold up the publisher.
func TestPullWaits(t *testing.T) {
	c := newClient(t)
	c.call(200, "PUT", "topics/news", `{}`)
	c.call(200, "PUT", "subscriptions/reader", `{"topic":"@topics/news"}`)
	published := make(chan error, 1)
	go func() {
		for len(c.e.waiting) == 0 {
			time.Sleep(time.Millisecond)
		}
		_, err := c.e.Publish(context.Background(), "projects/demo/topics/news", []byte("late"), nil)
		published <- err
	}()
	got := c.call(200, "POST", "subscriptions/reader:pull", `{"maxMessages":1}`)
	if err := <-published; err != nil || len(got["receivedMessages"].([]any)) != 1 {
		t.Fatal(got, err)
	}
}
