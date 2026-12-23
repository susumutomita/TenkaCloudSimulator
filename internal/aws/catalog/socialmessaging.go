package catalog

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// AWS End User Messaging Social: linked WhatsApp Business Accounts (WABAs),
// their phone numbers, event destinations and tags. Every resource of the
// official API is created by Meta's embedded signup, which the simulator
// never contacts. A documented local signup fixture stands in for Meta: a
// reserved access token names one fictional phone number in the North
// American 555-0100 to 555-0199 range, and every value Meta would supply
// (names, display name, quality rating) is left empty. Nothing is sent to
// WhatsApp, Meta or Amazon Connect; messages stay in the local sink.

const smSchema = `
CREATE TABLE IF NOT EXISTS aws_social_signups(
	region TEXT NOT NULL, token TEXT NOT NULL, fixture TEXT NOT NULL,
	waba_id TEXT NOT NULL, meta_waba_id TEXT NOT NULL,
	phone_id TEXT NOT NULL, meta_phone_id TEXT NOT NULL,
	created_ms INTEGER NOT NULL,
	PRIMARY KEY(region, token));
CREATE TABLE IF NOT EXISTS aws_social_wabas(
	region TEXT NOT NULL, id TEXT NOT NULL, meta_id TEXT NOT NULL, link_ms INTEGER NOT NULL,
	destinations TEXT NOT NULL, tags TEXT NOT NULL,
	PRIMARY KEY(region, id));
CREATE INDEX IF NOT EXISTS aws_social_waba_order ON aws_social_wabas(region, link_ms, id);
CREATE TABLE IF NOT EXISTS aws_social_phones(
	region TEXT NOT NULL, id TEXT NOT NULL, waba TEXT NOT NULL, meta_id TEXT NOT NULL,
	number TEXT NOT NULL, localization TEXT NOT NULL, tags TEXT NOT NULL,
	PRIMARY KEY(region, id), UNIQUE(region, number),
	FOREIGN KEY(region, waba) REFERENCES aws_social_wabas(region, id) ON DELETE CASCADE);
`

const (
	// smWABAQuota is the documented default quota "WhatsApp Business Account
	// (WABA) | 25 per Region" (End User Messaging Social quotas page).
	smWABAQuota = 25
	// Simulator choices, not AWS quotas.
	smPendingLimit  = 25
	smSignupTTL     = time.Hour
	smTagLimit      = 50
	smDefaultPage   = 100
	smFixtureToken  = "tcsim-local-whatsapp-signup-"
	smFixtureNumber = "+1206555"
)

var (
	smFixturePattern = regexp.MustCompile(`^tcsim-local-whatsapp-signup-(0[0-9]|[1-9][0-9])$`)
	smHexID          = regexp.MustCompile(`^[0-9a-f]{32}$`)
	smTopicARN       = regexp.MustCompile(`^arn:aws:sns:[a-z0-9-]+:[0-9]{12}:[A-Za-z0-9_-]{1,256}$`)
	smConnectARN     = regexp.MustCompile(`^arn:aws:connect:[a-z0-9-]+:[0-9]{12}:instance/[A-Za-z0-9-]{1,100}$`)
	// The countries listed by the dataLocalizationRegion documentation of the
	// pinned model (WabaPhoneNumberSetupFinalization).
	smLocalization = []string{"AU", "ID", "IN", "JP", "SG", "KR", "DE", "CH", "GB", "BR", "BH", "ZA", "AE", "CA"}
)

var socialMessagingOperations = []string{
	"AssociateWhatsAppBusinessAccount", "DisassociateWhatsAppBusinessAccount", "GetLinkedWhatsAppBusinessAccount",
	"GetLinkedWhatsAppBusinessAccountPhoneNumber", "ListLinkedWhatsAppBusinessAccounts", "ListTagsForResource",
	"PutWhatsAppBusinessAccountEventDestinations", "SendWhatsAppMessage", "TagResource", "UntagResource",
}

func socialMessagingOps() []Op {
	ops := make([]Op, 0, len(socialMessagingOperations))
	for _, name := range socialMessagingOperations {
		ops = append(ops, Op{Name: name, Kind: Native, Handle: socialMessagingDispatch})
	}
	return ops
}

var socialMessaging = &Service{
	Model: "socialmessaging", Title: "AWS End User Messaging Social", IAMPrefix: "social-messaging", Issues: []int{96},
	Ops: socialMessagingOps(),
	Bounds: []string{
		"Every WhatsApp Business Account (WABA) and phone number of the official API comes from Meta's embedded signup. The simulator never contacts Meta: AssociateWhatsAppBusinessAccount accepts only the local signup fixture, a signupCallback whose accessToken is tcsim-local-whatsapp-signup-NN (NN is 00 to 99) and no callbackUrl. It names one fictional phone number, +1206555 01NN, from the North American 555-0100 to 555-0199 range reserved for fictional use. Any other access token answers InvalidParametersException. Values that Meta supplies are not invented: accountName, wabaName, displayPhoneNumberName and qualityRating are empty strings, displayPhoneNumber is the fixture number written as +1 206-555-01NN, and the Meta WABA and phone number ids are local ids that start with local-.",
		"A signup callback returns signupCallbackResult with an associateInProgressToken, a new waba-<32 hex> id and one unregistered phone-number-id-<32 hex>, with registrationStatus INCOMPLETE. A second call with setupFinalization, that token, waba.id equal to the returned id (or no waba) and exactly the returned phone number id links the WABA with registrationStatus COMPLETE and answers statusCode 200. Sending both signupCallback and setupFinalization, or neither, and phoneNumberParent (adding a number to an existing WABA) are refused with InvalidParametersException. A token is used once and expires after one hour; at most 25 unexpired signups are kept per Region (simulator choices). A phone number already linked in the Region cannot be linked again. The two-step verification PIN is required by the model, checked against its length and never stored.",
		"At most 25 WABAs are linked per Region, the documented default quota; the next finalization answers LimitExceededException. ListLinkedWhatsAppBusinessAccounts returns linked WABAs in link order, 100 per page unless maxResults says otherwise (the API reference states no default; this is the simulator's choice). Its nextToken is bound to the Region, signed with a per-process key and refused after a restart. State is kept per Region in the team's SQLite database and survives a restart.",
		"PutWhatsAppBusinessAccountEventDestinations stores at most one destination, an Amazon SNS standard topic ARN or an Amazon Connect instance ARN (the destination types the user guide names; FIFO topics are refused because the user guide says they are not supported), with an optional IAM role ARN; an empty list clears it. An SNS topic of the same Region receives the event of every customer message the operator supplies; nothing is ever sent to Connect, and the roleArn is stored but not used, because AWS documents it for Connect and the topic policy for SNS. DisassociateWhatsAppBusinessAccount removes the WABA, its phone numbers, their tags and their messages at once.",
		"TagResource, UntagResource and ListTagsForResource work on the ARNs of linked WABAs (arn:aws:social-messaging:REGION:ACCOUNT:waba/ID) and phone numbers (.../phone-number-id/ID) of the request's Region; any other ARN answers InvalidParametersException because these operations model no not-found error. Tag keys starting with aws: (any case) are refused with ValidationException because AWS reserves that prefix. At most 50 tags are kept per resource (a simulator choice; no tag quota is documented).",
		"Authorization uses the service authorization reference: social-messaging:<Operation> on the waba or phone-number-id ARN, and on * for AssociateWhatsAppBusinessAccount and ListLinkedWhatsAppBusinessAccounts. A finalization that sets tags also requires social-messaging:TagResource on each tagged new ARN, and an event destination with a roleArn requires iam:PassRole on that role, both before anything is stored. Authorization precedes any lookup, and a refused call changes nothing. IAM condition keys are not evaluated.",
		"SendWhatsAppMessage stores the message in the local sink of its phone number and never hands it to WhatsApp: the returned messageId means stored, not sent. It takes a text message (messaging_product whatsapp, to, type text, text.body of 1 to 4096 characters, optional recipient_type individual, text.preview_url, context.message_id and biz_opaque_callback_data) of at most 64 KiB and a metaApiVersion of v20.0 or later, the versions the General Reference lists; templates, media, reactions, read receipts and any other member are refused with InvalidParametersException. WhatsApp's 24-hour customer service window is not enforced and no status event (accepted, sent, delivered, read, failed or handover) is produced, because nothing is handed over. The team operator reads the newest 100 messages of a phone number with GET, and clears them with DELETE, at /_simulator/v1/social/sink/REGION/PHONE-NUMBER-ID/messages.",
		"A customer message comes from the team operator, not from Meta: POST {region, phoneNumberId, from, text, profileName} at /_simulator/v1/social/inbound publishes the event of a received text message, in the documented format, on the WABA's SNS topic and returns its messageId and snsMessageId. The topic policy must allow social-messaging.amazonaws.com to publish (SNS:Publish); without that permission, a local topic of the Region or an SNS destination the request answers HTTP 409 and nothing is stored. Subscribed SQS queues receive the notification. The WhatsApp message id starts with wamid.local-. Participants can use neither path.",
		"Message media, message templates and the template library are not implemented and answer UnknownOperationException with HTTP 501: they deliver to or read from Meta.",
	},
}

func (e *Engine) initSocialMessaging(db *sql.DB) error {
	// crypto/rand.Read never returns an error (Go 1.24 and later).
	_, _ = rand.Read(e.smPageKey[:])
	_, err := db.Exec(smSchema + smSinkSchema)
	return err
}

// smDB is a database or a transaction.
type smDB interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type smWABA struct {
	ID, MetaID   string
	LinkMS       int64
	Destinations []map[string]any
	Tags         map[string]string
}

type smPhone struct {
	ID, WABA, MetaID, Number, Localization string
	Tags                                   map[string]string
}

func socialMessagingDispatch(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "AssociateWhatsAppBusinessAccount":
		out, err = q.smAssociate()
	case "ListLinkedWhatsAppBusinessAccounts":
		out, err = q.smList()
	case "GetLinkedWhatsAppBusinessAccount":
		out, err = q.smGetWABA()
	case "GetLinkedWhatsAppBusinessAccountPhoneNumber":
		out, err = q.smGetPhone()
	case "DisassociateWhatsAppBusinessAccount":
		out, err = q.smDisassociate()
	case "PutWhatsAppBusinessAccountEventDestinations":
		out, err = q.smPutDestinations()
	case "SendWhatsAppMessage":
		out, err = q.smSend()
	default:
		out, err = q.smTags()
	}
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// Every handler returns a map, so the structure projection always succeeds.
	value, _ := enc.project(q.official.Output, out, 0)
	return value.(map[string]any), nil
}

func smInvalid(format string, args ...any) error {
	return Failure("InvalidParametersException", fmt.Sprintf(format, args...))
}

func smNotFound(what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The " + what + " is not linked in this Region."}
}

func smRandomHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// smChange runs one statement that must change exactly one row; no change answers missing.
func (q *request) smChange(tx *sql.Tx, missing error, query string, args ...any) error {
	res, err := tx.ExecContext(q.ctx, query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return missing
	}
	return nil
}

func (q *request) smARN(kind, id string) string {
	return "arn:aws:social-messaging:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

// smTarget turns a documented identifier (waba-ID or a waba ARN; phone-number-id-ID
// or a phone-number-id ARN) into the ARN to authorize and, when it names a
// resource of this account and Region, the stored id.
func (q *request) smTarget(kind, value string) (arn, id string) {
	if strings.HasPrefix(value, "arn:") {
		local, ok := strings.CutPrefix(value, q.smARN(kind, ""))
		if ok && smHexID.MatchString(local) {
			return value, local
		}
		return value, ""
	}
	local, ok := strings.CutPrefix(value, kind+"-")
	if !ok || local == "" {
		return "", ""
	}
	arn = q.smARN(kind, local)
	if smHexID.MatchString(local) {
		return arn, local
	}
	return arn, ""
}

func (q *request) smRequireTarget(kind, member string) (string, string, error) {
	arn, id := q.smTarget(kind, dataText(q.input[member]))
	if arn == "" {
		return "", "", Failure("ValidationException", fmt.Sprintf("%s must be a %s-<id> identifier or its ARN.", member, kind))
	}
	return arn, id, nil
}

// ---- tags ----

func smTagMap(value any) (map[string]string, error) {
	tags := map[string]string{}
	items, _ := value.([]any)
	for _, item := range items {
		tag, _ := item.(map[string]any)
		key := dataText(tag["key"])
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, Failure("ValidationException", "Tag keys starting with aws: are reserved for AWS.")
		}
		if _, dup := tags[key]; dup {
			return nil, Failure("ValidationException", "Tag key "+key+" is repeated.")
		}
		tags[key] = dataText(tag["value"])
	}
	return tags, nil
}

func smTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"key": k, "value": tags[k]})
	}
	return out
}

func smDecodeTags(raw string) (map[string]string, error) {
	tags := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &tags); err != nil || tags == nil {
		return nil, errors.New("invalid stored social messaging tags")
	}
	return tags, nil
}

func smEncode(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// ---- reads ----

func (q *request) smLoadWABA(db smDB, id string) (smWABA, error) {
	var w smWABA
	var dest, tags string
	err := db.QueryRowContext(q.ctx, "SELECT id,meta_id,link_ms,destinations,tags FROM aws_social_wabas WHERE region=? AND id=?", q.region, id).Scan(&w.ID, &w.MetaID, &w.LinkMS, &dest, &tags)
	if errors.Is(err, sql.ErrNoRows) {
		return w, smNotFound("WhatsApp Business Account")
	}
	if err != nil {
		return w, err
	}
	if err := json.Unmarshal([]byte(dest), &w.Destinations); err != nil || w.Destinations == nil || len(w.Destinations) > 1 {
		return w, errors.New("invalid stored social messaging event destinations")
	}
	w.Tags, err = smDecodeTags(tags)
	return w, err
}

func (q *request) smPhones(db smDB, waba string) ([]smPhone, error) {
	rows, err := db.QueryContext(q.ctx, "SELECT id,waba,meta_id,number,localization,tags FROM aws_social_phones WHERE region=? AND waba=? ORDER BY number", q.region, waba)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []smPhone
	for rows.Next() {
		var p smPhone
		var tags string
		if err := rows.Scan(&p.ID, &p.WABA, &p.MetaID, &p.Number, &p.Localization, &tags); err != nil {
			return nil, err
		}
		if p.Tags, err = smDecodeTags(tags); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (q *request) smLoadPhone(db smDB, id string) (smPhone, error) {
	var p smPhone
	var tags string
	err := db.QueryRowContext(q.ctx, "SELECT id,waba,meta_id,number,localization,tags FROM aws_social_phones WHERE region=? AND id=?", q.region, id).Scan(&p.ID, &p.WABA, &p.MetaID, &p.Number, &p.Localization, &tags)
	if errors.Is(err, sql.ErrNoRows) {
		return p, smNotFound("phone number")
	}
	if err != nil {
		return p, err
	}
	p.Tags, err = smDecodeTags(tags)
	return p, err
}

func smDisplay(number string) string {
	// +1206555NNNN -> +1 206-555-NNNN, the NANP presentation of the fixture number.
	return "+1 " + number[2:5] + "-" + number[5:8] + "-" + number[8:]
}

func (q *request) smPhoneView(p smPhone) map[string]any {
	v := map[string]any{
		"arn": q.smARN("phone-number-id", p.ID), "phoneNumber": p.Number, "phoneNumberId": "phone-number-id-" + p.ID,
		"metaPhoneNumberId": p.MetaID, "displayPhoneNumberName": "", "displayPhoneNumber": smDisplay(p.Number), "qualityRating": "",
	}
	if p.Localization != "" {
		v["dataLocalizationRegion"] = p.Localization
	}
	return v
}

func (q *request) smSummary(w smWABA) map[string]any {
	dest := make([]any, 0, len(w.Destinations))
	for _, d := range w.Destinations {
		dest = append(dest, d)
	}
	return map[string]any{
		"arn": q.smARN("waba", w.ID), "id": "waba-" + w.ID, "wabaId": w.MetaID, "registrationStatus": "COMPLETE",
		"linkDate": time.UnixMilli(w.LinkMS).UTC(), "wabaName": "", "eventDestinations": dest,
	}
}

func (q *request) smGetWABA() (map[string]any, error) {
	arn, id, err := q.smRequireTarget("waba", "id")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	// One transaction so a concurrent disassociation answers not found, never a partial read.
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	w, err := q.smLoadWABA(tx, id)
	if err != nil {
		return nil, err
	}
	phones, err := q.smPhones(tx, id)
	if err != nil {
		return nil, err
	}
	account := q.smSummary(w)
	list := make([]any, 0, len(phones))
	for _, p := range phones {
		list = append(list, q.smPhoneView(p))
	}
	account["phoneNumbers"] = list
	return map[string]any{"account": account}, nil
}

func (q *request) smGetPhone() (map[string]any, error) {
	arn, id, err := q.smRequireTarget("phone-number-id", "id")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	p, err := q.smLoadPhone(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{"phoneNumber": q.smPhoneView(p), "linkedWhatsAppBusinessAccountId": "waba-" + p.WABA}, nil
}

func (q *request) smPageMAC(ms int64, id string) string {
	mac := hmac.New(sha256.New, q.e.smPageKey[:])
	fmt.Fprintf(mac, "socialmessaging:%s:%d:%s", q.region, ms, id)
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

func (q *request) smList() (map[string]any, error) {
	limit := int64(smDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	afterMS, afterID := int64(-1), ""
	if token, ok := q.input["nextToken"].(string); ok {
		parts := strings.Split(token, ".")
		ms, perr := int64(0), error(nil)
		if len(parts) == 3 {
			ms, perr = strconv.ParseInt(parts[0], 10, 64)
		}
		if len(parts) != 3 || perr != nil || ms < 0 || !smHexID.MatchString(parts[1]) || !hmac.Equal([]byte(parts[2]), []byte(q.smPageMAC(ms, parts[1]))) {
			return nil, Failure("ValidationException", "The nextToken does not belong to this list.")
		}
		afterMS, afterID = ms, parts[1]
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT id,meta_id,link_ms,destinations,tags FROM aws_social_wabas WHERE region=? AND (link_ms>? OR (link_ms=? AND id>?)) ORDER BY link_ms,id LIMIT ?", q.region, afterMS, afterMS, afterID, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []any
	var last smWABA
	more := false
	for rows.Next() {
		if int64(len(list)) == limit {
			more = true
			break
		}
		var w smWABA
		var dest, tags string
		if err := rows.Scan(&w.ID, &w.MetaID, &w.LinkMS, &dest, &tags); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(dest), &w.Destinations); err != nil || w.Destinations == nil || len(w.Destinations) > 1 {
			return nil, errors.New("invalid stored social messaging event destinations")
		}
		list = append(list, q.smSummary(w))
		last = w
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"linkedAccounts": append([]any{}, list...)}
	if more {
		out["nextToken"] = strconv.FormatInt(last.LinkMS, 10) + "." + last.ID + "." + q.smPageMAC(last.LinkMS, last.ID)
	}
	return out, nil
}

// ---- event destinations ----

// smDestinations validates an eventDestinations list and returns it with the
// iam:PassRole targets it names.
func smDestinations(value any) ([]map[string]any, []string, error) {
	items, _ := value.([]any)
	out := []map[string]any{}
	var roles []string
	for _, item := range items {
		d, _ := item.(map[string]any)
		arn := dataText(d["eventDestinationArn"])
		if !smTopicARN.MatchString(arn) && !smConnectARN.MatchString(arn) {
			return nil, nil, smInvalid("An event destination must be an Amazon SNS topic ARN or an Amazon Connect instance ARN.")
		}
		entry := map[string]any{"eventDestinationArn": arn}
		if role, ok := d["roleArn"].(string); ok {
			// The model's RoleArn pattern has already refused anything but an IAM role ARN.
			entry["roleArn"] = role
			roles = append(roles, role)
		}
		out = append(out, entry)
	}
	return out, roles, nil
}

func (q *request) smPassRoles(roles []string) error {
	for _, role := range roles {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) smPutDestinations() (map[string]any, error) {
	arn, id, err := q.smRequireTarget("waba", "id")
	if err != nil {
		return nil, err
	}
	dest, roles, err := smDestinations(q.input["eventDestinations"])
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.smPassRoles(roles); err != nil {
		return nil, err
	}
	// PutWhatsAppBusinessAccountEventDestinations models no not-found error.
	// An id that names no resource of this Region is empty and changes no row.
	missing := smInvalid("The WhatsApp Business Account is not linked in this Region.")
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		return q.smChange(tx, missing, "UPDATE aws_social_wabas SET destinations=? WHERE region=? AND id=?", smEncode(dest), q.region, id)
	})
}

func (q *request) smDisassociate() (map[string]any, error) {
	arn, id, err := q.smRequireTarget("waba", "id")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		return q.smChange(tx, smNotFound("WhatsApp Business Account"), "DELETE FROM aws_social_wabas WHERE region=? AND id=?", q.region, id)
	})
}

// ---- tags ----

func (q *request) smTags() (map[string]any, error) {
	arn := dataText(q.input["resourceArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	table, id := "", ""
	for _, kind := range []string{"waba", "phone-number-id"} {
		if local, ok := strings.CutPrefix(arn, q.smARN(kind, "")); ok && smHexID.MatchString(local) {
			table, id = map[string]string{"waba": "aws_social_wabas", "phone-number-id": "aws_social_phones"}[kind], local
		}
	}
	missing := smInvalid("The resource %s is not a linked WhatsApp Business Account or phone number in this Region.", arn)
	if table == "" {
		return nil, missing
	}
	read := func(db smDB) (map[string]string, error) {
		var raw string
		err := db.QueryRowContext(q.ctx, "SELECT tags FROM "+table+" WHERE region=? AND id=?", q.region, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, missing
		}
		if err != nil {
			return nil, err
		}
		return smDecodeTags(raw)
	}
	if q.op.Name == "ListTagsForResource" {
		tags, err := read(q.e.store.db)
		if err != nil {
			return nil, err
		}
		return map[string]any{"statusCode": int64(200), "tags": smTagList(tags)}, nil
	}
	var change map[string]string
	var drop []string
	if q.op.Name == "TagResource" {
		var err error
		if change, err = smTagMap(q.input["tags"]); err != nil {
			return nil, err
		}
	} else {
		keys, _ := q.input["tagKeys"].([]any)
		for _, k := range keys {
			drop = append(drop, dataText(k))
		}
	}
	err := q.commit(func(tx *sql.Tx) error {
		tags, err := read(tx)
		if err != nil {
			return err
		}
		for k, v := range change {
			tags[k] = v
		}
		for _, k := range drop {
			delete(tags, k)
		}
		if len(tags) > smTagLimit {
			return Failure("ValidationException", fmt.Sprintf("A resource holds at most %d tags in the simulator.", smTagLimit))
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE "+table+" SET tags=? WHERE region=? AND id=?", smEncode(tags), q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"statusCode": int64(200)}, nil
}

// ---- association ----

func (q *request) smAssociate() (map[string]any, error) {
	callback, hasCallback := q.input["signupCallback"].(map[string]any)
	final, hasFinal := q.input["setupFinalization"].(map[string]any)
	if hasCallback == hasFinal {
		return nil, smInvalid("Send exactly one of signupCallback and setupFinalization.")
	}
	if hasCallback {
		return q.smSignup(callback)
	}
	return q.smFinalize(final)
}

func (q *request) smSignup(callback map[string]any) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	match := smFixturePattern.FindStringSubmatch(dataText(callback["accessToken"]))
	if match == nil {
		return nil, smInvalid("The simulator never contacts Meta. Use the local signup fixture access token %sNN with NN from 00 to 99.", smFixtureToken)
	}
	if _, ok := callback["callbackUrl"]; ok {
		return nil, smInvalid("callbackUrl is not supported: the simulator receives no WhatsApp callbacks.")
	}
	number := smFixtureNumber + "01" + match[1]
	ids := []string{smRandomHex(), smRandomHex(), smRandomHex(), smRandomHex(), smRandomHex()}
	token, waba, phone, metaWABA, metaPhone := ids[0], ids[1], ids[2], "local-waba-"+ids[3][:16], "local-phone-"+ids[4][:16]
	now := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_social_signups WHERE region=? AND created_ms<=?", q.region, now-smSignupTTL.Milliseconds()); err != nil {
			return err
		}
		var pending, linked int
		if err := tx.QueryRowContext(q.ctx, "SELECT (SELECT count(*) FROM aws_social_signups WHERE region=?), (SELECT count(*) FROM aws_social_phones WHERE region=? AND number=?)", q.region, q.region, number).Scan(&pending, &linked); err != nil {
			return err
		}
		if linked != 0 {
			return smInvalid("The fixture phone number %s is already linked in this Region.", number)
		}
		if pending >= smPendingLimit {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("At most %d unfinished signups are kept per Region.", smPendingLimit)}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_social_signups(region,token,fixture,waba_id,meta_waba_id,phone_id,meta_phone_id,created_ms) VALUES(?,?,?,?,?,?,?,?)", q.region, token, number, waba, metaWABA, phone, metaPhone, now))
	})
	if err != nil {
		return nil, err
	}
	detail := q.smPhoneView(smPhone{ID: phone, MetaID: metaPhone, Number: number})
	return map[string]any{"statusCode": int64(200), "signupCallbackResult": map[string]any{
		"associateInProgressToken": token,
		"linkedAccountsWithIncompleteSetup": map[string]any{metaWABA: map[string]any{
			"accountName": "", "registrationStatus": "INCOMPLETE", "wabaId": "waba-" + waba,
			"unregisteredWhatsAppPhoneNumbers": []any{detail},
		}},
	}}, nil
}

type smSignupRow struct {
	token, number, waba, metaWABA, phone, metaPhone string
	created                                         int64
}

func (q *request) smFinalize(final map[string]any) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if _, ok := final["phoneNumberParent"]; ok {
		return nil, smInvalid("phoneNumberParent is not supported: the local signup fixture always creates a new WhatsApp Business Account.")
	}
	phones, _ := final["phoneNumbers"].([]any)
	if len(phones) != 1 {
		return nil, smInvalid("The local signup fixture links exactly one phone number.")
	}
	phone, _ := phones[0].(map[string]any)
	localization := ""
	if v, ok := phone["dataLocalizationRegion"].(string); ok {
		if !slices.Contains(smLocalization, v) {
			return nil, Failure("ValidationException", "dataLocalizationRegion must be one of the documented countries: "+strings.Join(smLocalization, ", ")+".")
		}
		localization = v
	}
	phoneTags, err := smTagMap(phone["tags"])
	if err != nil {
		return nil, err
	}
	waba, _ := final["waba"].(map[string]any)
	wabaTags, err := smTagMap(waba["tags"])
	if err != nil {
		return nil, err
	}
	if len(phoneTags) > smTagLimit || len(wabaTags) > smTagLimit {
		return nil, Failure("ValidationException", fmt.Sprintf("A resource holds at most %d tags in the simulator.", smTagLimit))
	}
	dest, roles, err := smDestinations(waba["eventDestinations"])
	if err != nil {
		return nil, err
	}
	token := dataText(final["associateInProgressToken"])
	now := q.now().UnixMilli()
	var s smSignupRow
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT token,fixture,waba_id,meta_waba_id,phone_id,meta_phone_id,created_ms FROM aws_social_signups WHERE region=? AND token=?", q.region, token).Scan(&s.token, &s.number, &s.waba, &s.metaWABA, &s.phone, &s.metaPhone, &s.created)
	if errors.Is(err, sql.ErrNoRows) || err == nil && s.created <= now-smSignupTTL.Milliseconds() {
		return nil, smInvalid("The associateInProgressToken is unknown, used or expired.")
	}
	if err != nil {
		return nil, err
	}
	if id, ok := waba["id"]; ok && id != "waba-"+s.waba {
		return nil, smInvalid("waba.id must be the id returned by the signup callback.")
	}
	if dataText(phone["id"]) != "phone-number-id-"+s.phone {
		return nil, smInvalid("phoneNumbers[0].id must be the phone number id returned by the signup callback.")
	}
	wabaARN, phoneARN := q.smARN("waba", s.waba), q.smARN("phone-number-id", s.phone)
	if len(wabaTags) > 0 {
		if err := q.authorizeAction("social-messaging:TagResource", wabaARN); err != nil {
			return nil, err
		}
	}
	if len(phoneTags) > 0 {
		if err := q.authorizeAction("social-messaging:TagResource", phoneARN); err != nil {
			return nil, err
		}
	}
	if err := q.smPassRoles(roles); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		// The signup was read before authorization: consume exactly that row.
		if err := q.smChange(tx, smInvalid("The associateInProgressToken is unknown, used or expired."),
			"DELETE FROM aws_social_signups WHERE region=? AND token=? AND waba_id=? AND phone_id=? AND created_ms>?", q.region, s.token, s.waba, s.phone, now-smSignupTTL.Milliseconds()); err != nil {
			return err
		}
		var linked, taken int
		if err := tx.QueryRowContext(q.ctx, "SELECT (SELECT count(*) FROM aws_social_wabas WHERE region=?), (SELECT count(*) FROM aws_social_phones WHERE region=? AND number=?)", q.region, q.region, s.number).Scan(&linked, &taken); err != nil {
			return err
		}
		if taken != 0 {
			return smInvalid("The fixture phone number %s is already linked in this Region.", s.number)
		}
		if linked >= smWABAQuota {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("At most %d WhatsApp Business Accounts are linked per Region.", smWABAQuota)}
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_social_wabas(region,id,meta_id,link_ms,destinations,tags) VALUES(?,?,?,?,?,?)", q.region, s.waba, s.metaWABA, now, smEncode(dest), smEncode(wabaTags))); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_social_phones(region,id,waba,meta_id,number,localization,tags) VALUES(?,?,?,?,?,?,?)", q.region, s.phone, s.waba, s.metaPhone, s.number, localization, smEncode(phoneTags)))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"statusCode": int64(200)}, nil
}
