package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Amazon Q Developer in chat applications (AWS Chatbot) receives
// notifications from the SNS topics a chat configuration names and posts them
// to the chat room. The simulator never contacts a chat client: when the native
// SNS service records a publication, ChatbotDeliver records, in the same
// transaction, one delivery for every stored chat configuration (Amazon Chime
// webhook, Slack channel or Microsoft Teams channel) whose SnsTopicArns names
// that topic. The team operator reads
// the deliveries through ChatbotSinkList; nothing leaves the process. Each
// delivery holds its own copy of the notification, so deleting the topic
// (which deletes its SNS messages) does not remove what was received.

// The trigger is written again at every start because earlier releases created
// it for Amazon Chime webhook configurations only.
const chatbotSinkSchema = `CREATE TABLE IF NOT EXISTS aws_chatbot_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 config_arn TEXT NOT NULL,
 message_id TEXT NOT NULL,
 topic_arn TEXT NOT NULL,
 subject TEXT NOT NULL,
 message TEXT NOT NULL,
 published REAL NOT NULL,
 UNIQUE(config_arn, message_id));
CREATE TABLE IF NOT EXISTS aws_chatbot_sink_state(
 config_arn TEXT PRIMARY KEY,
 dropped INTEGER NOT NULL CHECK(dropped > 0));
DROP TRIGGER IF EXISTS aws_chatbot_deliveries_cleanup;
CREATE TRIGGER aws_chatbot_deliveries_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='chatbot'
 BEGIN DELETE FROM aws_chatbot_deliveries WHERE config_arn=OLD.arn; DELETE FROM aws_chatbot_sink_state WHERE config_arn=OLD.arn; END`

// chatbotSinkMigrate upgrades the delivery table written by the first release
// of the sink, whose rows only referenced the SNS message. Each old delivery
// whose message still exists is copied with its message; one whose message was
// deleted with its topic had become unreadable and is counted as discarded.
// It runs at start-up and changes nothing in a database already in the new
// shape.
func chatbotSinkMigrate(db *sql.DB) error {
	var columns int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('aws_chatbot_deliveries') WHERE name='topic_arn'`).Scan(&columns); err != nil || columns == 1 {
		return err
	}
	var exists int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='aws_chatbot_deliveries'`).Scan(&exists); err != nil || exists == 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var messages int
	if err := tx.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='aws_sns_messages'`).Scan(&messages); err != nil {
		return err
	}
	copied := `SELECT d.seq, d.config_arn, d.message_id, m.topic_arn, m.subject, m.message, m.published FROM aws_chatbot_deliveries_v1 d JOIN aws_sns_messages m ON m.id=d.message_id`
	lost := `SELECT config_arn, count(*) FROM aws_chatbot_deliveries_v1 d WHERE NOT EXISTS(SELECT 1 FROM aws_sns_messages m WHERE m.id=d.message_id) GROUP BY config_arn`
	if messages == 0 {
		copied = `SELECT seq, config_arn, message_id, '', '', '', 0 FROM aws_chatbot_deliveries_v1 WHERE 0`
		lost = `SELECT config_arn, count(*) FROM aws_chatbot_deliveries_v1 GROUP BY config_arn`
	}
	for _, statement := range []string{
		`DROP TRIGGER IF EXISTS aws_chatbot_deliveries_cleanup`,
		`ALTER TABLE aws_chatbot_deliveries RENAME TO aws_chatbot_deliveries_v1`,
		chatbotSinkSchema,
		`INSERT INTO aws_chatbot_deliveries(seq, config_arn, message_id, topic_arn, subject, message, published) ` + copied,
		`INSERT INTO aws_chatbot_sink_state(config_arn, dropped) ` + lost + ` ON CONFLICT(config_arn) DO UPDATE SET dropped=dropped+excluded.dropped`,
		`DROP TABLE aws_chatbot_deliveries_v1`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// chatbotSinkKeep is the number of deliveries kept for one configuration;
// older ones are discarded when a new one arrives (a simulator choice).
const chatbotSinkKeep = 100

// chatbotSinkBytes bounds the message and subject bytes all kept deliveries
// hold together, the same bound the simulator's SNS store sets on its own
// messages. A variable so that tests can lower it.
var chatbotSinkBytes int64 = 64 << 20

// ErrChatbotSinkFull reports a publication whose deliveries would exceed
// chatbotSinkBytes; nothing of the publication is recorded.
var ErrChatbotSinkFull = errors.New("the local chat notification sink is full")

// ChatbotDeliver records the publication of messageID on topicARN for every
// stored chat configuration that names the topic, copying the
// message, subject, topic and publication time from the SNS message row so the
// delivery outlives the topic. It runs in the caller's publish transaction,
// after the message row is written, so a failed publication records no
// delivery. A database without the chatbot tables (Chatbot not served)
// records nothing.
func ChatbotDeliver(ctx context.Context, tx *sql.Tx, topicARN, messageID string) error {
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('aws_chatbot_deliveries','aws_catalog_resources','aws_sns_messages')`).Scan(&present); err != nil {
		return err
	}
	if present != 3 {
		return nil
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO aws_chatbot_deliveries(config_arn, message_id, topic_arn, subject, message, published)
 SELECT r.arn, m.id, m.topic_arn, m.subject, m.message, m.published
 FROM aws_catalog_resources r JOIN aws_sns_messages m ON m.id=? AND m.topic_arn=?
 WHERE r.service='chatbot' AND r.arn LIKE '%:chat-configuration/%'
 AND EXISTS(SELECT 1 FROM json_each(r.document, '$.SnsTopicArns') t WHERE t.value=?)
 ORDER BY r.seq`, messageID, topicARN, topicARN)
	if err != nil {
		return err
	}
	if added, err := result.RowsAffected(); err != nil || added == 0 {
		return err
	}
	// Keep the newest deliveries of each configuration that received this one
	// and count what was discarded.
	if _, err := tx.ExecContext(ctx, `INSERT INTO aws_chatbot_sink_state(config_arn, dropped)
 SELECT d.config_arn, count(*) FROM aws_chatbot_deliveries d
 WHERE d.config_arn IN (SELECT config_arn FROM aws_chatbot_deliveries WHERE message_id=?)
 AND d.seq NOT IN (SELECT k.seq FROM aws_chatbot_deliveries k WHERE k.config_arn=d.config_arn ORDER BY k.seq DESC LIMIT ?)
 GROUP BY d.config_arn
 ON CONFLICT(config_arn) DO UPDATE SET dropped=dropped+excluded.dropped`, messageID, chatbotSinkKeep); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM aws_chatbot_deliveries
 WHERE config_arn IN (SELECT config_arn FROM aws_chatbot_deliveries WHERE message_id=?)
 AND seq NOT IN (SELECT k.seq FROM aws_chatbot_deliveries k WHERE k.config_arn=aws_chatbot_deliveries.config_arn ORDER BY k.seq DESC LIMIT ?)`, messageID, chatbotSinkKeep); err != nil {
		return err
	}
	var bytes int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(length(CAST(message AS BLOB))+length(CAST(subject AS BLOB))),0) FROM aws_chatbot_deliveries`).Scan(&bytes); err != nil {
		return err
	}
	if bytes > chatbotSinkBytes {
		return ErrChatbotSinkFull
	}
	return nil
}

// ChatbotDelivery is one notification a chat configuration received.
type ChatbotDelivery struct {
	Sequence  int64   `json:"sequence"`
	MessageID string  `json:"messageId"`
	TopicARN  string  `json:"topicArn"`
	Subject   string  `json:"subject"`
	Message   string  `json:"message"`
	Published float64 `json:"published"`
}

// ChatbotSinkList returns the kept deliveries of one chat configuration, named
// by the configuration type and name of its ARN (chime-webhook, slack-channel
// or ms-teams-channel), newest first, and whether older ones were discarded. A
// configuration that does not exist is sql.ErrNoRows.
func (e *Engine) ChatbotSinkList(ctx context.Context, kind, name string) ([]ChatbotDelivery, bool, error) {
	if name == "" || len(name) > 128 || strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return nil, false, sql.ErrNoRows
	}
	arn := fmt.Sprintf("arn:aws:chatbot::%s:chat-configuration/%s/%s", e.cfg.Account, kind, name)
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var found, dropped int64
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM aws_catalog_resources WHERE service='chatbot' AND arn=?),
 coalesce((SELECT dropped FROM aws_chatbot_sink_state WHERE config_arn=?),0)`, arn, arn).Scan(&found, &dropped); err != nil {
		return nil, false, err
	}
	if found != 1 {
		return nil, false, sql.ErrNoRows
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq, message_id, topic_arn, subject, message, published
 FROM aws_chatbot_deliveries WHERE config_arn=? ORDER BY seq DESC LIMIT ?`, arn, chatbotSinkKeep+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []ChatbotDelivery{}
	for rows.Next() {
		var d ChatbotDelivery
		if err := rows.Scan(&d.Sequence, &d.MessageID, &d.TopicARN, &d.Subject, &d.Message, &d.Published); err != nil {
			return nil, false, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) > chatbotSinkKeep {
		return nil, false, errors.New("more chatbot deliveries are kept than the bound allows; preserved for explicit repair")
	}
	return out, dropped > 0, nil
}
