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
// to the chat room. The simulator never contacts Amazon Chime: when the native
// SNS service records a publication, ChatbotDeliver records, in the same
// transaction, one delivery for every stored Amazon Chime webhook
// configuration whose SnsTopicArns names that topic. The team operator reads
// the deliveries through ChatbotSinkList; nothing leaves the process.

const chatbotSinkSchema = `CREATE TABLE IF NOT EXISTS aws_chatbot_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 config_arn TEXT NOT NULL,
 message_id TEXT NOT NULL,
 UNIQUE(config_arn, message_id));
CREATE TRIGGER IF NOT EXISTS aws_chatbot_deliveries_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='chatbot' AND OLD.kind='chimeWebhookConfiguration'
 BEGIN DELETE FROM aws_chatbot_deliveries WHERE config_arn=OLD.arn; END`

// chatbotSinkPage is the number of deliveries ChatbotSinkList returns, newest
// first (a simulator choice for a local inspection endpoint).
const chatbotSinkPage = 100

// ChatbotDeliver records the publication of messageID on topicARN for every
// stored Amazon Chime webhook configuration that names the topic. It runs in
// the caller's publish transaction, so a failed publication records no
// delivery and a recorded delivery always has its message. A database without
// the chatbot tables (Chatbot not served) records nothing.
func ChatbotDeliver(ctx context.Context, tx *sql.Tx, topicARN, messageID string) error {
	var present int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('aws_chatbot_deliveries','aws_catalog_resources')`).Scan(&present); err != nil {
		return err
	}
	if present != 2 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO aws_chatbot_deliveries(config_arn, message_id)
 SELECT r.arn, ? FROM aws_catalog_resources r
 WHERE r.service='chatbot' AND r.kind='chimeWebhookConfiguration'
 AND EXISTS(SELECT 1 FROM json_each(r.document, '$.SnsTopicArns') t WHERE t.value=?)
 ORDER BY r.seq`, messageID, topicARN)
	return err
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

// ChatbotSinkList returns the newest deliveries of one Amazon Chime webhook
// configuration, at most chatbotSinkPage of them, and whether older ones
// exist. A configuration that does not exist is sql.ErrNoRows.
func (e *Engine) ChatbotSinkList(ctx context.Context, name string) ([]ChatbotDelivery, bool, error) {
	if name == "" || len(name) > 128 || strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		return nil, false, sql.ErrNoRows
	}
	arn := fmt.Sprintf("arn:aws:chatbot::%s:chat-configuration/chime-webhook/%s", e.cfg.Account, name)
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM aws_catalog_resources WHERE service='chatbot' AND kind='chimeWebhookConfiguration' AND arn=?`, arn).Scan(&found); err != nil {
		return nil, false, err
	}
	if found != 1 {
		return nil, false, sql.ErrNoRows
	}
	rows, err := tx.QueryContext(ctx, `SELECT d.seq, d.message_id, m.topic_arn, m.subject, m.message, m.published
 FROM aws_chatbot_deliveries d JOIN aws_sns_messages m ON m.id=d.message_id
 WHERE d.config_arn=? ORDER BY d.seq DESC LIMIT ?`, arn, chatbotSinkPage+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []ChatbotDelivery{}
	more := false
	for rows.Next() {
		if len(out) == chatbotSinkPage {
			more = true
			break
		}
		var d ChatbotDelivery
		if err := rows.Scan(&d.Sequence, &d.MessageID, &d.TopicARN, &d.Subject, &d.Message, &d.Published); err != nil {
			return nil, false, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	var orphans int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM aws_chatbot_deliveries d WHERE d.config_arn=? AND NOT EXISTS(SELECT 1 FROM aws_sns_messages m WHERE m.id=d.message_id)`, arn).Scan(&orphans); err != nil {
		return nil, false, err
	}
	if orphans > 0 {
		return nil, false, errors.New("a chatbot delivery has lost its SNS message; preserved for explicit repair")
	}
	return out, more, nil
}
