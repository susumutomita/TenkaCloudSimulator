package aws

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// An SNS publication records the delivery to a chat configuration that names
// its topic in the same transaction, and a delivery that cannot be recorded
// fails the publication without storing the message.
func TestSNSPublishRecordsChatbotDeliveriesAtomically(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "sns.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Database()
	sns, err := NewSNSStore(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE aws_catalog_resources(service TEXT, kind TEXT, arn TEXT, document TEXT, seq INTEGER)`,
		`CREATE TABLE aws_chatbot_deliveries(seq INTEGER PRIMARY KEY AUTOINCREMENT, config_arn TEXT NOT NULL, message_id TEXT NOT NULL, topic_arn TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, published REAL NOT NULL, UNIQUE(config_arn, message_id))`,
		`CREATE TABLE aws_chatbot_sink_state(config_arn TEXT PRIMARY KEY, dropped INTEGER NOT NULL)`,
		`INSERT INTO aws_catalog_resources VALUES('chatbot','chimeWebhookConfiguration','arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/ops','{"SnsTopicArns":["arn:aws:sns:us-east-1:000000000000:alerts"]}',1)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	topic, _, err := sns.CreateTopic("us-east-1", "alerts", "", false)
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := sns.Publish(topic, "cpu high", "")
	if err != nil {
		t.Fatal(err)
	}
	var config, message string
	var body string
	if err := db.QueryRow(`SELECT config_arn, message_id, message FROM aws_chatbot_deliveries`).Scan(&config, &message, &body); err != nil || message != id || body != "cpu high" || config != "arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/ops" {
		t.Fatalf("delivery %s %s %s %v", config, message, body, err)
	}
	if _, err := db.Exec(`UPDATE aws_catalog_resources SET document='not json'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := sns.Publish(topic, "lost", ""); err == nil {
		t.Fatal("a delivery that could not be recorded did not fail the publication")
	}
	var stored, deliveries int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM aws_sns_messages), (SELECT count(*) FROM aws_chatbot_deliveries)`).Scan(&stored, &deliveries); err != nil || stored != 1 || deliveries != 1 {
		t.Fatalf("a failed publication left state: messages %d deliveries %d %v", stored, deliveries, err)
	}
}

// When the copies a publication would add exceed the chat notification byte
// bound, the publication fails with LimitExceededException and records
// neither the message nor any delivery.
func TestSNSPublishRefusesWhenTheChatbotSinkIsFull(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "sns-full.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	db := store.Database()
	sns, err := NewSNSStore(db)
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{
		`CREATE TABLE aws_catalog_resources(service TEXT, kind TEXT, arn TEXT, document TEXT, seq INTEGER)`,
		`CREATE TABLE aws_chatbot_deliveries(seq INTEGER PRIMARY KEY AUTOINCREMENT, config_arn TEXT NOT NULL, message_id TEXT NOT NULL, topic_arn TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, published REAL NOT NULL, UNIQUE(config_arn, message_id))`,
		`CREATE TABLE aws_chatbot_sink_state(config_arn TEXT PRIMARY KEY, dropped INTEGER NOT NULL)`,
	}
	for i := range 3 {
		statements = append(statements, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('chatbot','chimeWebhookConfiguration','arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/c%d','{"SnsTopicArns":["arn:aws:sns:us-east-1:000000000000:bulk"]}',%d)`, i, i+1))
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	topic, _, err := sns.CreateTopic("us-east-1", "bulk", "", false)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("x", 250000)
	counts := func() (int, int) {
		var messages, deliveries int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM aws_sns_messages), (SELECT count(*) FROM aws_chatbot_deliveries)`).Scan(&messages, &deliveries); err != nil {
			t.Fatal(err)
		}
		return messages, deliveries
	}
	for i := 0; ; i++ {
		messages, deliveries := counts()
		_, _, err := sns.Publish(topic, body, "")
		if err == nil {
			if i > 100 {
				t.Fatal("the byte bound was never reached")
			}
			continue
		}
		var failure ssmFailure
		if !errors.As(err, &failure) || failure.code != "LimitExceededException" {
			t.Fatalf("publication %d: %v", i, err)
		}
		if m, d := counts(); m != messages || d != deliveries || i < 80 {
			t.Fatalf("a refused publication changed state: %d/%d -> %d/%d after %d", messages, deliveries, m, d, i)
		}
		return
	}
}
