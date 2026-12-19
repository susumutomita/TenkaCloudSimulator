package aws

import (
	"path/filepath"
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
		`CREATE TABLE aws_chatbot_deliveries(seq INTEGER PRIMARY KEY AUTOINCREMENT, config_arn TEXT NOT NULL, message_id TEXT NOT NULL, UNIQUE(config_arn, message_id))`,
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
	if err := db.QueryRow(`SELECT config_arn, message_id FROM aws_chatbot_deliveries`).Scan(&config, &message); err != nil || message != id || config != "arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/ops" {
		t.Fatalf("delivery %s %s %v", config, message, err)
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
