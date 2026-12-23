package catalog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Sender ID support of the countries that have a destination simulator phone
// number, from the "Supports Sender IDs" column of the AWS End User Messaging
// SMS user guide page "Supported countries and regions for SMS messaging".
// Sudan has a simulator number but no row on that page, so it has no entry.
const (
	smsSenderYes = iota + 1
	smsSenderNo
	smsSenderRegistered
)

var smsSenderSupport = map[string]int{
	"AT": smsSenderYes, "CZ": smsSenderYes, "DK": smsSenderYes, "EE": smsSenderYes, "FI": smsSenderYes, "FR": smsSenderYes,
	"DE": smsSenderYes, "HK": smsSenderYes, "IL": smsSenderYes, "IT": smsSenderYes, "JE": smsSenderYes, "LU": smsSenderYes,
	"MX": smsSenderYes, "NL": smsSenderYes, "NO": smsSenderYes, "PK": smsSenderYes, "PL": smsSenderYes, "PT": smsSenderYes,
	"RO": smsSenderYes, "SG": smsSenderYes, "SE": smsSenderYes, "CH": smsSenderYes,
	"BE": smsSenderNo, "BR": smsSenderNo, "CA": smsSenderNo, "CL": smsSenderNo, "HU": smsSenderNo, "TW": smsSenderNo, "US": smsSenderNo,
	"AU": smsSenderRegistered, "IN": smsSenderRegistered, "ES": smsSenderRegistered, "GB": smsSenderRegistered,
}

type smsSimulatorNumber struct {
	country string
	success bool
}

// The destination simulator phone numbers of the AWS End User Messaging SMS
// user guide page "Simulator phone numbers", with the ISO 3166-1 alpha-2 code
// of the country the page names and the event type it lists (Success or
// Failure). AWS documents that messages to them never reach a carrier.
var smsSimulatorNumbers = map[string]smsSimulatorNumber{
	"+61455944038": {"AU", true}, "+61480089447": {"AU", true}, "+61455944039": {"AU", false},
	"+43676800442031": {"AT", true}, "+43676800442032": {"AT", false},
	"+32460213922": {"BE", true}, "+32460213923": {"BE", false},
	"+5511950105030": {"BR", true},
	"+12044801529":   {"CA", true}, "+12049005874": {"CA", false},
	"+56229140630": {"CL", true}, "+56229140631": {"CL", false},
	"+420790542286": {"CZ", true}, "+420790542287": {"CZ", false},
	"+4525919410": {"DK", true}, "+4525919215": {"DK", false},
	"+37282720792": {"EE", true}, "+37282720793": {"EE", false},
	"+3584573979110": {"FI", true}, "+3584573979111": {"FI", false},
	"+33755512501": {"FR", true}, "+33755512502": {"FR", false},
	"+4917717817034": {"DE", true},
	"+85257048426":   {"HK", true}, "+85257048854": {"HK", false},
	"+36707178770": {"HU", true}, "+36707178772": {"HU", false},
	"+918108030855": {"IN", true}, "+918422874003": {"IN", false},
	"+972523326876": {"IL", true},
	"+394390009172": {"IT", true}, "+393399958579": {"IT", true}, "+394390009174": {"IT", false},
	"+447937404990": {"JE", true}, "+447937404992": {"JE", false},
	"+352691385880": {"LU", true}, "+352691385882": {"LU", false},
	"+525549998170":  {"MX", true},
	"+3197008100148": {"NL", true}, "+3197008100150": {"NL", false},
	"+4759449384": {"NO", true}, "+4759449387": {"NO", false},
	"+923000506431": {"PK", true},
	"+48732141440":  {"PL", true}, "+48732141442": {"PL", false},
	"+351927946948": {"PT", true}, "+351927946950": {"PT", false},
	"+40783900330": {"RO", true}, "+40783900332": {"RO", false},
	"+6580283846": {"SG", true}, "+6580283847": {"SG", false},
	"+34683783440": {"ES", true}, "+34683789540": {"ES", true}, "+34683783442": {"ES", false},
	"+249156559862": {"SD", true},
	"+46790645100":  {"SE", true}, "+46790645102": {"SE", false},
	"+41798075872": {"CH", true}, "+41798075874": {"CH", false},
	"+886903444630": {"TW", true}, "+886903444632": {"TW", false},
	"+447860019066": {"GB", true}, "+447449541606": {"GB", true}, "+447860019067": {"GB", false},
	"+14254147755": {"US", true}, "+14254147167": {"US", false},
}

// smsRandomSimulatorNumber is the United States number documented as
// "Random (returns either Success or Failure events)". The simulator has no
// basis for a random outcome and refuses it.
const smsRandomSimulatorNumber = "+14254147970"

// smsFeedbackWindow is the documented time after which a message feedback
// record that was not set to received is set to failed.
const smsFeedbackWindow = time.Hour

// smsDestination validates a destination against the documented simulator numbers.
func smsDestination(number string) (string, smsSimulatorNumber, error) {
	if !strings.HasPrefix(number, "+") {
		number = "+" + number
	}
	if number == smsRandomSimulatorNumber {
		return "", smsSimulatorNumber{}, smsInvalid("", "The random-outcome simulator number "+number+" is not supported: the simulator records only the documented Success and Failure numbers.")
	}
	entry, ok := smsSimulatorNumbers[number]
	if !ok {
		return "", smsSimulatorNumber{}, smsInvalid("", "The local sink accepts only the destination simulator phone numbers that AWS End User Messaging SMS documents; no message leaves the simulator.")
	}
	return number, entry, nil
}

func smsSendCheck(input map[string]any) error {
	if err := smsUnsupported(input, "Keyword", "MaxPrice", "TimeToLive", "Context", "DestinationCountryParameters", "ProtectConfigurationId"); err != nil {
		return err
	}
	if input["DryRun"] == true {
		return smsInvalid("", "DryRun is not supported by the simulator.")
	}
	if _, sent := input["OriginationIdentity"]; !sent {
		return smsInvalid("", "OriginationIdentity is required: the simulator does not choose an origination identity for the account.")
	}
	if _, sent := input["MessageBody"]; !sent {
		return smsInvalid("MISSING_PARAMETER", "MessageBody is required.")
	}
	if strings.TrimSpace(dataText(input["MessageBody"])) == "" {
		return smsInvalid("FIELD_VALIDATION_FAILED", "MessageBody must contain a character that is not white space.")
	}
	_, _, err := smsDestination(dataText(input["DestinationPhoneNumber"]))
	return err
}

// smsSendOrigination names the origination identity of a send: a pool, or a
// sender ID of the destination's country.
func (q *request) smsSendOrigination(id, country string) (arn, kind string, err error) {
	switch {
	case strings.HasPrefix(id, "arn:") && strings.Contains(id, ":pool/"):
		return id, "pool", nil
	case strings.HasPrefix(id, "arn:") && strings.Contains(id, ":sender-id/"):
		if !strings.HasSuffix(id, "/"+country) {
			return "", "", smsInvalid("INVALID_IDENTITY_FOR_DESTINATION_COUNTRY", "The sender ID is not an origination identity for the destination country "+country+".")
		}
		return id, "senderId", nil
	case strings.HasPrefix(id, "arn:"):
		return id, "", nil
	case strings.HasPrefix(id, "pool-") && len(id) > 11:
		return q.smsARN("pool/" + id), "pool", nil
	case smsSenderName.MatchString(id):
		return q.smsARN("sender-id/" + id + "/" + country), "senderId", nil
	}
	return q.smsARN("phone-number/" + id), "", nil
}

func smsSendTextMessage(q *request) (map[string]any, error) {
	// smsSendCheck already refused every destination outside the table.
	number, target, _ := smsDestination(dataText(q.input["DestinationPhoneNumber"]))
	originID := dataText(q.input["OriginationIdentity"])
	origin, kind, err := q.smsSendOrigination(originID, target.country)
	if err != nil {
		return nil, err
	}
	if err := q.authorize(origin); err != nil {
		return nil, err
	}
	set, setARN := dataText(q.input["ConfigurationSetName"]), ""
	if set != "" {
		setARN = q.smsSetARN()
		if err := q.authorize(setARN); err != nil {
			return nil, err
		}
	}
	if kind == "" {
		return nil, smsNotFound("phone-number", originID)
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	outcome := "FAILURE"
	if target.success {
		outcome = "SUCCESS"
	}
	feedback := q.input["MessageFeedbackEnabled"] == true
	err = q.commit(func(tx *sql.Tx) error {
		sender, pool := origin, ""
		if kind == "senderId" {
			if _, err := q.smsRow(tx, "senderId", "sender-id", origin, originID); err != nil {
				return err
			}
		} else {
			if _, err := q.smsRow(tx, "pool", "pool", origin, originID); err != nil {
				return err
			}
			// The pool's first associated sender ID of the destination country sends.
			err := tx.QueryRow("SELECT identity FROM aws_sms_pool_identities WHERE pool=? AND identity LIKE ? ORDER BY seq LIMIT 1", origin, "%/"+target.country).Scan(&sender)
			if errors.Is(err, sql.ErrNoRows) {
				return smsConflict("NO_ORIGINATION_IDENTITIES_FOUND", "pool", originID, "The pool has no origination identity for the destination country "+target.country+".")
			}
			if err != nil {
				return err
			}
			pool = origin
		}
		if setARN != "" {
			if _, err := q.smsRow(tx, "configurationSet", "configuration-set", setARN, set); err != nil {
				return err
			}
		}
		var held int
		if err := tx.QueryRow("SELECT count(*) FROM aws_sms_messages WHERE region=?", q.region).Scan(&held); err != nil {
			return err
		}
		if held >= smsMaxMessages {
			return smsQuota("", "The local sink of this Region already holds 100 messages; the operator can delete messages.")
		}
		if err := exactlyOne(tx.Exec(`INSERT INTO aws_sms_messages(region,id,destination,country,origination,pool,configuration_set,message_type,body,outcome,accepted_ms,feedback_enabled,feedback,feedback_ms)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'',0)`, q.region, id, number, target.country, sender, pool, setARN, dataText(q.input["MessageType"]),
			dataText(q.input["MessageBody"]), outcome, q.now().UnixMilli(), feedback)); err != nil || setARN == "" {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_sms_progress(message,step) VALUES(?,0)", id))
	})
	if err != nil {
		return nil, err
	}
	return q.smsOutput(map[string]any{"MessageId": id}, nil)
}

func smsPutMessageFeedback(q *request) (map[string]any, error) {
	id, status := dataText(q.input["MessageId"]), dataText(q.input["MessageFeedbackStatus"])
	if err := q.authorize(q.smsARN("message/" + id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		result, err := tx.Exec("UPDATE aws_sms_messages SET feedback=?, feedback_ms=? WHERE region=? AND id=? AND feedback_enabled=1", status, q.now().UnixMilli(), q.region, id)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n != 1 {
			return smsNotFound("message", id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.smsOutput(map[string]any{"MessageId": id, "MessageFeedbackStatus": status}, nil)
}

// SMSMessage is one message of the regional local sink as the operator
// inspects it. It is a simulator record, not an AWS event.
type SMSMessage struct {
	MessageID           string `json:"messageId"`
	Destination         string `json:"destination"`
	Country             string `json:"country"`
	OriginationIdentity string `json:"originationIdentity"`
	Pool                string `json:"pool,omitempty"`
	ConfigurationSet    string `json:"configurationSet,omitempty"`
	MessageType         string `json:"messageType,omitempty"`
	Body                string `json:"body"`
	AcceptedAt          string `json:"acceptedAt"`
	// Status is the documented message status of the last state in History.
	Status string `json:"status"`
	// StatusDescription says that the delivery is simulated.
	StatusDescription string `json:"statusDescription"`
	// Outcome is SUCCESS or FAILURE once the final state is reached.
	Outcome string `json:"outcome,omitempty"`
	// History holds the states reached so far, oldest first.
	History []SMSTransition `json:"history"`
	// Feedback is NOT_REQUESTED, PENDING, RECEIVED or FAILED. FeedbackAt is
	// the time PutMessageFeedback set it, or the end of the one-hour window.
	Feedback   string `json:"feedback"`
	FeedbackAt string `json:"feedbackAt,omitempty"`
	accepted   time.Time
}

const smsMessageColumns = `SELECT id,destination,country,origination,pool,configuration_set,message_type,body,outcome,accepted_ms,feedback_enabled,feedback,feedback_ms,
 (SELECT json_group_array(json_object('Step',p.step,'Destination',p.destination,'Status',p.status,'Detail',p.detail,'At',p.at_ms)) FROM aws_sms_publications p WHERE p.message=aws_sms_messages.id)
 FROM aws_sms_messages`

func smsReadMessage(scanner interface{ Scan(...any) error }, now time.Time) (SMSMessage, error) {
	var m SMSMessage
	var accepted, feedbackAt int64
	var enabled bool
	var feedback, outcome, publications string
	err := scanner.Scan(&m.MessageID, &m.Destination, &m.Country, &m.OriginationIdentity, &m.Pool, &m.ConfigurationSet, &m.MessageType, &m.Body, &outcome, &accepted, &enabled, &feedback, &feedbackAt, &publications)
	if err != nil {
		return m, err
	}
	m.accepted = time.UnixMilli(accepted)
	m.AcceptedAt = smsTime(m.accepted)
	if err := m.setHistory(outcome, publications, now); err != nil {
		return m, err
	}
	expires := m.accepted.Add(smsFeedbackWindow)
	switch {
	case !enabled:
		m.Feedback = "NOT_REQUESTED"
	case feedback != "":
		m.Feedback, m.FeedbackAt = feedback, smsTime(time.UnixMilli(feedbackAt))
	case !now.Before(expires):
		m.Feedback, m.FeedbackAt = "FAILED", smsTime(expires)
	default:
		m.Feedback = "PENDING"
	}
	return m, nil
}

// SMSSinkList returns the messages of a Region's local sink, newest first.
func (e *Engine) SMSSinkList(ctx context.Context, region string) ([]SMSMessage, error) {
	rows, err := e.store.db.QueryContext(ctx, smsMessageColumns+" WHERE region=? ORDER BY seq DESC", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []SMSMessage{}
	for rows.Next() {
		m, err := smsReadMessage(rows, e.cfg.Now())
		if err != nil {
			return nil, err
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// SMSSinkMessage reads one message of a Region's local sink and, when remove
// is set, deletes it in the same transaction.
func (e *Engine) SMSSinkMessage(ctx context.Context, region, id string, remove bool) (SMSMessage, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return SMSMessage{}, err
	}
	defer tx.Rollback()
	m, err := smsReadMessage(tx.QueryRowContext(ctx, smsMessageColumns+" WHERE region=? AND id=?", region, id), e.cfg.Now())
	if err != nil {
		return m, err
	}
	if remove {
		if err := exactlyOne(tx.ExecContext(ctx, "DELETE FROM aws_sms_messages WHERE region=? AND id=?", region, id)); err != nil {
			return m, err
		}
	}
	return m, tx.Commit()
}
