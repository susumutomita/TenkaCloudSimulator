package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The local WhatsApp message sink of a linked phone number. SendWhatsAppMessage
// writes the message there in place of handing it to WhatsApp, and the team
// operator supplies the customer messages that Meta would relay. An inbound
// message is stored only in the transaction that publishes its event on the
// SNS topic of the WhatsApp Business Account, so a record with an SNS message
// ID is an inbound message that was really published, and any other record is
// an outbound message.
const smSinkSchema = `
CREATE TABLE IF NOT EXISTS aws_social_messages(
	seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, phone TEXT NOT NULL,
	id TEXT NOT NULL UNIQUE, customer TEXT NOT NULL, payload TEXT NOT NULL, sns_id TEXT NOT NULL, created_ms INTEGER NOT NULL,
	FOREIGN KEY(region, phone) REFERENCES aws_social_phones(region, id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_social_message_order ON aws_social_messages(region, phone, seq);
`

// Simulator choices, not AWS quotas.
const (
	smSinkRecords  = 100      // newest messages kept per phone number
	smMessageBytes = 64 << 10 // JSON text of one message
)

var (
	// The General Reference lists "Version 20 and later" as the WhatsApp API
	// version of every Region.
	smMetaVersion = regexp.MustCompile(`^v([2-9][0-9]|[1-9][0-9]{2})\.[0-9]$`)
	smCustomer    = regexp.MustCompile(`^\+?[1-9][0-9]{6,14}$`)
)

// smOutboundMessage is the WhatsApp message object the sink takes: a text
// message to one customer. Every other type needs Meta: templates, uploaded or
// linked media, and the state of an earlier conversation.
type smOutboundMessage struct {
	MessagingProduct string `json:"messaging_product"`
	RecipientType    string `json:"recipient_type,omitempty"`
	To               string `json:"to"`
	Type             string `json:"type,omitempty"`
	Text             struct {
		Body       string `json:"body"`
		PreviewURL *bool  `json:"preview_url,omitempty"`
	} `json:"text"`
	Context *struct {
		MessageID string `json:"message_id"`
	} `json:"context,omitempty"`
	CallbackData string `json:"biz_opaque_callback_data,omitempty"`
}

// SocialInbound is the customer text message a team operator supplies to a
// linked phone number, named phone-number-id-<id>.
type SocialInbound struct {
	Region        string `json:"region"`
	PhoneNumberID string `json:"phoneNumberId"`
	From          string `json:"from"`
	ProfileName   string `json:"profileName"`
	Text          string `json:"text"`
}

// SocialReceipt names a delivered customer message in the sink and in SNS.
type SocialReceipt struct {
	MessageID    string `json:"messageId"`
	SNSMessageID string `json:"snsMessageId"`
}

// smExact decodes the message object and reports whether m holds all of it: an
// unknown, misspelled or null member never gets lost.
func smExact(raw []byte, m *smOutboundMessage) bool {
	var sent, held any
	return len(raw) <= smMessageBytes && utf8.Valid(raw) &&
		json.Unmarshal(raw, m) == nil && json.Unmarshal(raw, &sent) == nil &&
		json.Unmarshal([]byte(smEncode(m)), &held) == nil && reflect.DeepEqual(sent, held)
}

func smTextBody(text string) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= 4096
}

func (q *request) smSend() (map[string]any, error) {
	arn, phone, err := q.smRequireTarget("phone-number-id", "originationPhoneNumberId")
	if err != nil {
		return nil, err
	}
	if !smMetaVersion.MatchString(dataText(q.input["metaApiVersion"])) {
		return nil, smInvalid("metaApiVersion must be a WhatsApp API version of 20 or later, such as v20.0.")
	}
	var m smOutboundMessage
	raw, _ := q.input["message"].([]byte)
	if !smExact(raw, &m) || m.MessagingProduct != "whatsapp" || m.RecipientType != "" && m.RecipientType != "individual" ||
		m.Type != "" && m.Type != "text" || !smCustomer.MatchString(m.To) || !smTextBody(m.Text.Body) || m.Context != nil && m.Context.MessageID == "" {
		return nil, smInvalid("The local sink takes WhatsApp text messages only: messaging_product \"whatsapp\", to (a phone number), type \"text\" and text.body of 1 to 4096 characters, with optional recipient_type \"individual\", text.preview_url, context.message_id and biz_opaque_callback_data. Templates, media, read receipts and every other member are not implemented.")
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	return map[string]any{"messageId": id}, q.commit(func(tx *sql.Tx) error {
		if _, err := q.smLoadPhone(tx, phone); err != nil {
			return err
		}
		return q.smRecord(tx, phone, id, m.To, smEncode(m), "", q.now())
	})
}

// smRecord appends one message to the sink and keeps the newest smSinkRecords.
func (q *request) smRecord(tx *sql.Tx, phone, id, customer, payload, snsID string, at time.Time) error {
	if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_social_messages(region,phone,id,customer,payload,sns_id,created_ms) VALUES(?,?,?,?,?,?,?)",
		q.region, phone, id, strings.TrimPrefix(customer, "+"), payload, snsID, at.UnixMilli())); err != nil {
		return err
	}
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_social_messages WHERE region=? AND phone=? AND seq NOT IN (SELECT seq FROM aws_social_messages WHERE region=? AND phone=? ORDER BY seq DESC LIMIT ?)",
		q.region, phone, q.region, phone, smSinkRecords)
	return err
}

// SocialMessage is one message of a phone number's local sink as the operator
// inspects it. It is a simulator record, not an AWS event; the payload of an
// inbound message is the event that was published.
type SocialMessage struct {
	MessageID    string          `json:"messageId"`
	Direction    string          `json:"direction"` // OUTBOUND or INBOUND
	Customer     string          `json:"customer"`
	SNSMessageID string          `json:"snsMessageId,omitempty"`
	Payload      json.RawMessage `json:"payload"`
	RecordedAt   string          `json:"recordedAt"`
}

// smSink runs one operator transaction on the sink of a linked phone number,
// named phone-number-id-<id>. An unlinked one answers sql.ErrNoRows.
func (e *Engine) smSink(ctx context.Context, region, phone string, work func(q *request, tx *sql.Tx, p smPhone) error) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := &request{e: e, region: region, ctx: ctx}
	_, id := q.smTarget("phone-number-id", phone)
	p, err := q.smLoadPhone(tx, id)
	var missing *fault
	if errors.As(err, &missing) {
		return sql.ErrNoRows
	}
	if err != nil {
		return err
	}
	if err := work(q, tx, p); err != nil {
		return err
	}
	return tx.Commit()
}

// SocialSinkList returns a phone number's messages, newest first.
func (e *Engine) SocialSinkList(ctx context.Context, region, phone string) ([]SocialMessage, error) {
	out := []SocialMessage{}
	err := e.smSink(ctx, region, phone, func(_ *request, tx *sql.Tx, p smPhone) error {
		rows, err := tx.QueryContext(ctx, "SELECT id,customer,payload,sns_id,created_ms FROM aws_social_messages WHERE region=? AND phone=? ORDER BY seq DESC", region, p.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			m := SocialMessage{Direction: "OUTBOUND"}
			var payload string
			var at int64
			if err := rows.Scan(&m.MessageID, &m.Customer, &payload, &m.SNSMessageID, &at); err != nil {
				return err
			}
			if m.SNSMessageID != "" {
				m.Direction = "INBOUND"
			}
			m.Payload, m.RecordedAt = json.RawMessage(payload), time.UnixMilli(at).UTC().Format(time.RFC3339Nano)
			out = append(out, m)
		}
		return rows.Err()
	})
	return out, err
}

// SocialSinkClear removes a phone number's messages.
func (e *Engine) SocialSinkClear(ctx context.Context, region, phone string) error {
	return e.smSink(ctx, region, phone, func(_ *request, tx *sql.Tx, p smPhone) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM aws_social_messages WHERE region=? AND phone=?", region, p.ID)
		return err
	})
}

// SocialReceive takes one customer text message from the operator, in place of
// the webhook Meta would call, and publishes its event on the SNS topic of the
// phone number's WhatsApp Business Account. A message that cannot be published
// is refused and nothing is stored.
func (e *Engine) SocialReceive(ctx context.Context, in SocialInbound) (SocialReceipt, error) {
	var done SocialReceipt
	if !smCustomer.MatchString(in.From) || !smTextBody(in.Text) {
		return done, controlRefusal(http.StatusBadRequest, "from must be a phone number of 7 to 15 digits and text must have 1 to 4096 characters.")
	}
	id, err := newID("uuid", "")
	if err != nil {
		return done, err
	}
	err = e.smSink(ctx, in.Region, in.PhoneNumberID, func(q *request, tx *sql.Tx, p smPhone) error {
		w, err := q.smLoadWABA(tx, p.WABA)
		if err != nil {
			return err
		}
		topic := ""
		for _, d := range w.Destinations {
			topic = dataText(d["eventDestinationArn"])
		}
		if !smTopicARN.MatchString(topic) || !strings.HasPrefix(topic, "arn:aws:sns:"+q.region+":"+e.cfg.Account+":") || e.cfg.SocialEventPublish == nil {
			return controlRefusal(http.StatusConflict, "The event destination of the WhatsApp Business Account is not a local Amazon SNS topic of this Region, so the message cannot be delivered.")
		}
		now := q.now()
		event := q.smInboundEvent(w, p, in, id, now)
		published, err := e.cfg.SocialEventPublish(ctx, tx, topic, event)
		var refused *EventDeliveryFailure
		if errors.As(err, &refused) {
			return controlRefusal(http.StatusConflict, "The event was not delivered to %s. %s", topic, refused.Reason)
		}
		if err != nil {
			return err
		}
		done = SocialReceipt{MessageID: id, SNSMessageID: published}
		return q.smRecord(tx, p.ID, id, in.From, event, published, now)
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = controlRefusal(http.StatusNotFound, "Phone number %q is not linked in Region %q.", in.PhoneNumberID, in.Region)
	}
	return done, err
}

// smInboundEvent is the event of a received text message in the format of the
// user guide page "Message and event format in AWS End User Messaging Social".
func (q *request) smInboundEvent(w smWABA, p smPhone, in SocialInbound, id string, at time.Time) string {
	from := strings.TrimPrefix(in.From, "+")
	entry := map[string]any{"id": w.MetaID, "changes": []any{map[string]any{"field": "messages", "value": map[string]any{
		"messaging_product": "whatsapp",
		"metadata":          map[string]any{"display_phone_number": strings.TrimPrefix(p.Number, "+"), "phone_number_id": p.MetaID},
		"contacts":          []any{map[string]any{"profile": map[string]any{"name": in.ProfileName}, "wa_id": from}},
		"messages": []any{map[string]any{"from": from, "id": "wamid.local-" + smRandomHex(), "timestamp": strconv.FormatInt(at.Unix(), 10),
			"type": "text", "text": map[string]any{"body": in.Text}}},
	}}}}
	return smEncode(map[string]any{
		"context": map[string]any{
			"MetaWabaIds":        []any{map[string]any{"wabaId": w.MetaID, "arn": q.smARN("waba", w.ID)}},
			"MetaPhoneNumberIds": []any{map[string]any{"metaPhoneNumberId": p.MetaID, "arn": q.smARN("phone-number-id", p.ID)}},
		},
		"whatsAppWebhookEntry": smEncode(entry), "aws_account_id": q.e.cfg.Account,
		"message_timestamp": at.Format(time.RFC3339Nano), "messageId": id,
	})
}
