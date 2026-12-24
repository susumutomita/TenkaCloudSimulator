package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

// AWS End User Messaging SMS (pinpoint-sms-voice-v2): sender IDs, pools of
// sender IDs, SendTextMessage into a local sink, event destinations and message
// feedback.
// Sender IDs and pools are rows of aws_catalog_resources, so the generic tag
// operations reach them by ARN. Pool membership and messages have own tables.

const smsModel = "pinpoint-sms-voice-v2"

const smsVoiceSchema = `
CREATE TABLE IF NOT EXISTS aws_sms_pool_identities(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, pool TEXT NOT NULL, identity TEXT NOT NULL,
 UNIQUE(pool, identity));
CREATE TABLE IF NOT EXISTS aws_sms_messages(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, id TEXT NOT NULL UNIQUE,
 destination TEXT NOT NULL, country TEXT NOT NULL, origination TEXT NOT NULL, pool TEXT NOT NULL,
 configuration_set TEXT NOT NULL, message_type TEXT NOT NULL CHECK(message_type IN ('','TRANSACTIONAL','PROMOTIONAL')),
 body TEXT NOT NULL, outcome TEXT NOT NULL CHECK(outcome IN ('SUCCESS','FAILURE')), accepted_ms INTEGER NOT NULL,
 feedback_enabled INTEGER NOT NULL CHECK(feedback_enabled IN (0,1)),
 feedback TEXT NOT NULL CHECK(feedback IN ('','RECEIVED','FAILED')), feedback_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_sms_messages_region ON aws_sms_messages(region, seq)`

const (
	smsMaxSenderIDs      = 200 // documented quota: "Number of SenderIDs: 200 per account"
	smsMaxPools          = 25  // documented quota: "Number of phone number pools: 25 per account"
	smsMaxPoolIdentities = 100 // documented quota: 100 origination identities per phone number pool
	smsMaxMessages       = 100 // the simulator's retention bound on local sink messages per Region
	smsPage              = 100 // the simulator's default page size; the model's MaxResults maximum
	smsLeasingPrice      = "0.00"
	smsDefaultOptOutList = "Default"
)

var (
	smsSenderName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,11}$`)
	smsLetter     = regexp.MustCompile(`[A-Za-z]`)
	smsAlnum      = regexp.MustCompile(`^[A-Za-z0-9]+$`)
)

// smsFail builds a modeled exception with its Reason, ResourceType and ResourceId members.
func smsFail(kind, reason, resourceType, id, message string) *fault {
	fields := map[string]any{}
	for name, value := range map[string]string{"Reason": reason, "ResourceType": resourceType, "ResourceId": id} {
		if value != "" {
			fields[name] = value
		}
	}
	return &fault{kind: kind, message: message, fields: fields}
}

func smsNotFound(resourceType, id string) *fault {
	f := smsFail("notfound", "", resourceType, id, "The "+resourceType+" "+id+" does not exist.")
	f.code = "ResourceNotFoundException"
	return f
}

func smsConflict(reason, resourceType, id, message string) *fault {
	f := smsFail("conflict", reason, resourceType, id, message)
	f.code = "ConflictException"
	return f
}

func smsQuota(reason, message string) *fault {
	f := smsFail("limit", reason, "", "", message)
	f.code = "ServiceQuotaExceededException"
	return f
}

func smsInvalid(reason, message string) *fault {
	return smsFail("validation", reason, "", "", message)
}

// smsUnsupported refuses members the bounded model would otherwise ignore.
func smsUnsupported(input map[string]any, members ...string) error {
	for _, member := range members {
		if _, sent := input[member]; sent {
			return smsInvalid("", "Member "+member+" is not supported by the simulator.")
		}
	}
	return nil
}

func (q *request) smsARN(resource string) string {
	return "arn:aws:sms-voice:" + q.region + ":" + q.e.cfg.Account + ":" + resource
}

// smsSenderRule applies the documented sender ID rules that the model pattern does not express.
func smsSenderRule(id, country string) error {
	if !smsLetter.MatchString(id) || strings.HasPrefix(id, "-") || strings.HasSuffix(id, "-") {
		return smsInvalid("FIELD_VALIDATION_FAILED", "A sender ID must contain at least one letter and cannot start or end with a hyphen.")
	}
	if country == "FR" && !smsAlnum.MatchString(id) {
		return smsInvalid("FIELD_VALIDATION_FAILED", "Sender IDs for France must only contain alphanumeric characters.")
	}
	return nil
}

func smsRequestSenderCheck(input map[string]any) error {
	if input["DeletionProtectionEnabled"] == true {
		return smsInvalid("", "Deletion protection is not supported by the simulator, because UpdateSenderId is not implemented.")
	}
	country := dataText(input["IsoCountryCode"])
	switch smsSenderSupport[country] {
	case smsSenderYes:
	case smsSenderNo:
		return smsInvalid("SENDER_ID_NOT_SUPPORTED", "Sender IDs are not supported in "+country+".")
	case smsSenderRegistered:
		return smsInvalid("SENDER_ID_REQUIRES_REGISTRATION", "Sender IDs for "+country+" require registration, which the simulator does not implement.")
	default:
		return smsInvalid("", "The simulator has no sender ID record for "+country+": only countries with a documented destination simulator phone number are modeled.")
	}
	types, _ := input["MessageTypes"].([]any)
	if len(types) == 2 && types[0] == types[1] {
		return smsInvalid("FIELD_VALIDATION_FAILED", "MessageTypes must not repeat a message type.")
	}
	if err := smsSenderRule(dataText(input["SenderId"]), country); err != nil {
		return err
	}
	return smsTagRule(input)
}

// smsTagRule refuses tag keys with the aws: prefix, which the Tag Editor page
// "Best practices and strategies" reserves for AWS use, and NUL
// characters in keys and values. The model patterns (.+ and .*) allow both.
// UntagResource does not apply it, so a key stored earlier stays removable.
func smsTagRule(input map[string]any) error {
	tags, _ := input["Tags"].([]any)
	for _, tag := range tags {
		pair, _ := tag.(map[string]any)
		key, _ := pair["Key"].(string)
		value, _ := pair["Value"].(string)
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return smsInvalid("FIELD_VALIDATION_FAILED", "Tag keys must not start with aws:, which is reserved for AWS use.")
		}
		if strings.ContainsRune(key, 0) || strings.ContainsRune(value, 0) {
			return smsInvalid("FIELD_VALIDATION_FAILED", "Tag keys and values must not contain the NUL character.")
		}
	}
	return nil
}

func smsTags(q *request) (map[string]string, error) {
	tags := map[string]string{}
	if value, ok := q.input["Tags"]; ok {
		tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["Tags"].Shape, value)
	}
	if len(tags) > maxTagsPerResource {
		return nil, smsQuota("TAGS_PER_RESOURCE", "The simulator stores at most 50 tags per resource.")
	}
	return tags, nil
}

// smsAuthorizeTags checks sms-voice:TagResource on the new resource when a
// create operation carries tags: the service authorization reference lists
// TagResource among the authorized actions of RequestSenderId and CreatePool.
func (q *request) smsAuthorizeTags(arn string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	return q.authorizeAction("sms-voice:TagResource", arn)
}

// smsReplay answers a repeated ClientToken: the ARN it produced for an
// identical request, or a refusal when the request differs.
func (q *request) smsReplay(tx *sql.Tx) (string, bool, error) {
	token := dataText(q.input["ClientToken"])
	if token == "" {
		return "", false, nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		smsModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if previous != fingerprint(q.input, "ClientToken") {
		return "", false, smsConflict("", "", "", "The client token was already used with different parameters.")
	}
	return arn, true, nil
}

func (q *request) smsRemember(tx *sql.Tx, arn string) error {
	token := dataText(q.input["ClientToken"])
	if token == "" {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return smsQuota("", "The simulator client-token budget is exhausted.")
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		smsModel, q.region, q.op.Name, token, fingerprint(q.input, "ClientToken"), arn, q.now().Unix()))
}

// smsReplayed reads the resource a replayed client token created.
func (q *request) smsReplayed(tx querier, kind, arn string) (row, error) {
	r, err := q.smsRow(tx, kind, kind, arn, arn)
	var f *fault
	if errors.As(err, &f) {
		return row{}, smsConflict("", "", "", "The resource created with this client token no longer exists.")
	}
	return r, err
}

// smsRow reads a live row of one kind in the request's Region by its ARN.
func (q *request) smsRow(tx querier, kind, resourceType, arn, id string) (row, error) {
	r, err := findARN(tx, smsModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return row{}, smsNotFound(resourceType, id)
	}
	return r, err
}

// smsSenderIdentity names a sender ID by SenderId and country, or by its ARN.
func (q *request) smsSenderIdentity(id, country string) (string, error) {
	if !strings.HasPrefix(id, "arn:") {
		if !smsSenderName.MatchString(id) {
			return "", smsInvalid("FIELD_VALIDATION_FAILED", "A sender ID is 1 to 11 letters, digits, hyphens or underscores, or a sender ID ARN.")
		}
		return q.smsARN("sender-id/" + id + "/" + country), nil
	}
	if !strings.HasSuffix(id, "/"+country) {
		return "", smsInvalid("COUNTRY_CODE_MISMATCH", "IsoCountryCode "+country+" does not match the sender ID ARN.")
	}
	return id, nil
}

// smsOrigination resolves a CreatePool or pool association identity. Only
// sender IDs exist; a phone number form names a resource that cannot exist.
func (q *request) smsOrigination(id, country string) (arn string, sender bool, err error) {
	if strings.HasPrefix(id, "arn:") && !strings.Contains(id, ":sender-id/") {
		return id, false, nil
	}
	if !strings.HasPrefix(id, "arn:") && !smsSenderName.MatchString(id) {
		return q.smsARN("phone-number/" + id), false, nil
	}
	arn, err = q.smsSenderIdentity(id, country)
	return arn, true, err
}

func (q *request) smsPoolARN(id string) string {
	if strings.HasPrefix(id, "arn:") {
		return id
	}
	return q.smsARN("pool/" + id)
}

func (q *request) smsOutput(document map[string]any, tags map[string]string) (map[string]any, error) {
	shape := q.b.model.shape(q.official.Output)
	if member, ok := shape.Members["Tags"]; ok && tags != nil {
		document["Tags"] = q.renderTags(member.Shape, tags)
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(q.official.Output, document, 0)
	projected, _ := out.(map[string]any)
	return projected, nil
}

func smsCopy(document map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range document {
		out[key] = value
	}
	return out
}

// smsAnyResource authorizes CreateConfigurationSet and CreateOptOutList
// against "*": the service authorization reference lists no resource type for
// them, so AWS matches only a statement whose Resource is "*". The TagResource
// check of a tagged create still names the new resource.
func smsAnyResource(*request, string) string { return "*" }

func smsRequestSenderID(q *request) (map[string]any, error) {
	tags, err := smsTags(q)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, country := dataText(q.input["SenderId"]), dataText(q.input["IsoCountryCode"])
	types, _ := q.input["MessageTypes"].([]any)
	if types == nil {
		types = []any{}
	}
	r := row{Service: smsModel, Region: q.region, Kind: "senderId", ID: id + "/" + country, Name: id + "/" + country,
		ARN: q.smsARN("sender-id/" + id + "/" + country), Tags: tags}
	if err := q.smsAuthorizeTags(r.ARN, tags); err != nil {
		return nil, err
	}
	r.Document = map[string]any{"SenderIdArn": r.ARN, "SenderId": id, "IsoCountryCode": country, "MessageTypes": types,
		"MonthlyLeasingPrice": smsLeasingPrice, "DeletionProtectionEnabled": false, "Registered": false}
	err = q.commit(func(tx *sql.Tx) error {
		if arn, replayed, err := q.smsReplay(tx); err != nil {
			return err
		} else if replayed {
			r, err = q.smsReplayed(tx, "senderId", arn)
			return err
		}
		if _, err := findARN(tx, smsModel, r.ARN); err == nil {
			return smsConflict("RESOURCE_ALREADY_EXISTS", "sender-id", id, "The sender ID "+id+" already exists for "+country+".")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		count, err := countKind(tx, smsModel, q.region, "senderId", "")
		if err != nil {
			return err
		}
		if count >= smsMaxSenderIDs {
			return smsQuota("SENDER_IDS_PER_ACCOUNT", "The account already holds 200 sender IDs in this Region.")
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		return q.smsRemember(tx, r.ARN)
	})
	if err != nil {
		return nil, err
	}
	return q.smsOutput(smsCopy(r.Document), r.Tags)
}

// smsListWindow validates the paging members and returns the sequence to
// continue after, the page size and the scope the token is bound to.
func (q *request) smsListWindow() (int64, int, string, error) {
	scope := map[string]any{}
	for key, value := range q.input {
		if key != "NextToken" && key != "MaxResults" {
			scope[key] = value
		}
	}
	digest := fingerprint(scope, "")
	limit := smsPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	after := int64(0)
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, digest); !ok {
			return 0, 0, "", smsInvalid("INVALID_NEXT_TOKEN", "Invalid pagination token for this request.")
		}
	}
	return after, limit, digest, nil
}

func smsDescribeCheck(input map[string]any) error {
	return smsUnsupported(input, "Filters", "Owner")
}

// smsDescribe lists the rows of one kind, or exactly the named ones.
func (q *request) smsDescribe(kind, resourceType, member string, named []string, ids []string) (map[string]any, error) {
	after, limit, scope, err := q.smsListWindow()
	if err != nil {
		return nil, err
	}
	if named == nil {
		if err := q.authorize(q.smsARN(resourceType + "/*")); err != nil {
			return nil, err
		}
	}
	for _, arn := range named {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	rows, err := list(q.e.store.db, smsModel, q.region, kind, "")
	if err != nil {
		return nil, err
	}
	if named != nil {
		selected := []row{}
		for i, arn := range named {
			at := slices.IndexFunc(rows, func(r row) bool { return r.ARN == arn })
			if at < 0 {
				return nil, smsNotFound(resourceType, ids[i])
			}
			if !slices.ContainsFunc(selected, func(r row) bool { return r.ARN == arn }) {
				selected = append(selected, rows[at])
			}
		}
		slices.SortFunc(selected, func(a, b row) int { return int(a.Seq - b.Seq) })
		rows = selected
	}
	items, last := []any{}, int64(0)
	out := map[string]any{}
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		items, last = append(items, map[string]any(smsCopy(r.Document))), r.Seq
	}
	out[member] = items
	return q.smsOutput(out, nil)
}

func smsDescribeSenderIDs(q *request) (map[string]any, error) {
	var named, ids []string
	if list, ok := q.input["SenderIds"].([]any); ok && len(list) > 0 {
		for _, item := range list {
			entry := item.(map[string]any)
			arn, err := q.smsSenderIdentity(dataText(entry["SenderId"]), dataText(entry["IsoCountryCode"]))
			if err != nil {
				return nil, err
			}
			named, ids = append(named, arn), append(ids, dataText(entry["SenderId"]))
		}
	}
	return q.smsDescribe("senderId", "sender-id", "SenderIds", named, ids)
}

func smsReleaseSenderID(q *request) (map[string]any, error) {
	id := dataText(q.input["SenderId"])
	arn, err := q.smsSenderIdentity(id, dataText(q.input["IsoCountryCode"]))
	if err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var released row
	err = q.commit(func(tx *sql.Tx) error {
		if released, err = q.smsRow(tx, "senderId", "sender-id", arn, id); err != nil {
			return err
		}
		var pools int
		if err := tx.QueryRow("SELECT count(*) FROM aws_sms_pool_identities WHERE identity=?", arn).Scan(&pools); err != nil {
			return err
		}
		if pools > 0 {
			return smsConflict("SENDER_ID_ASSOCIATED_TO_POOL", "sender-id", id, "The sender ID is associated with a pool; disassociate it or delete the pool first.")
		}
		return deleteRow(tx, released)
	})
	if err != nil {
		return nil, err
	}
	return q.smsOutput(smsCopy(released.Document), nil)
}

func smsCreatePoolCheck(input map[string]any) error {
	if input["DeletionProtectionEnabled"] == true {
		return smsInvalid("", "Deletion protection is not supported by the simulator, because UpdatePool is not implemented.")
	}
	return smsTagRule(input)
}

// smsPoolSender reads the sender ID a pool operation names and checks that
// it supports the pool's message type, as an association requires.
func (q *request) smsPoolSender(tx querier, arn, id, messageType string) (row, error) {
	sender, err := q.smsRow(tx, "senderId", "sender-id", arn, id)
	if err != nil {
		return row{}, err
	}
	types, _ := sender.Document["MessageTypes"].([]any)
	if !slices.Contains(types, any(messageType)) {
		return row{}, smsConflict("MESSAGE_TYPE_MISMATCH", "sender-id", id, "The sender ID does not support the pool's message type "+messageType+".")
	}
	return sender, nil
}

func smsCreatePool(q *request) (map[string]any, error) {
	tags, err := smsTags(q)
	if err != nil {
		return nil, err
	}
	id, messageType := dataText(q.input["OriginationIdentity"]), dataText(q.input["MessageType"])
	identity, isSender, err := q.smsOrigination(id, dataText(q.input["IsoCountryCode"]))
	if err != nil {
		return nil, err
	}
	if err := q.authorize(identity); err != nil {
		return nil, err
	}
	if !isSender {
		return nil, smsNotFound("phone-number", id)
	}
	poolID, err := newID("hex:32:pool-", "")
	if err != nil {
		return nil, err
	}
	pool := row{Service: smsModel, Region: q.region, Kind: "pool", ID: poolID, Name: poolID, ARN: q.smsARN("pool/" + poolID), Tags: tags}
	if err := q.smsAuthorizeTags(pool.ARN, tags); err != nil {
		return nil, err
	}
	pool.Document = map[string]any{"PoolArn": pool.ARN, "PoolId": poolID, "Status": "ACTIVE", "MessageType": messageType,
		"TwoWayEnabled": false, "SelfManagedOptOutsEnabled": false, "OptOutListName": smsDefaultOptOutList,
		"SharedRoutesEnabled": false, "DeletionProtectionEnabled": false, "CreatedTimestamp": q.now().Format(time.RFC3339Nano)}
	err = q.commit(func(tx *sql.Tx) error {
		if arn, replayed, err := q.smsReplay(tx); err != nil {
			return err
		} else if replayed {
			pool, err = q.smsReplayed(tx, "pool", arn)
			return err
		}
		if _, err := q.smsPoolSender(tx, identity, id, messageType); err != nil {
			return err
		}
		count, err := countKind(tx, smsModel, q.region, "pool", "")
		if err != nil {
			return err
		}
		if count >= smsMaxPools {
			return smsQuota("POOLS_PER_ACCOUNT", "The account already holds 25 pools in this Region.")
		}
		if pool.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, pool); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_sms_pool_identities(region,pool,identity) VALUES(?,?,?)", q.region, pool.ARN, identity)); err != nil {
			return err
		}
		return q.smsRemember(tx, pool.ARN)
	})
	if err != nil {
		return nil, err
	}
	return q.smsOutput(smsCopy(pool.Document), pool.Tags)
}

func smsDescribePools(q *request) (map[string]any, error) {
	var named, ids []string
	if list, ok := q.input["PoolIds"].([]any); ok && len(list) > 0 {
		for _, item := range list {
			named, ids = append(named, q.smsPoolARN(dataText(item))), append(ids, dataText(item))
		}
	}
	return q.smsDescribe("pool", "pool", "Pools", named, ids)
}

func smsDeletePool(q *request) (map[string]any, error) {
	id := dataText(q.input["PoolId"])
	arn := q.smsPoolARN(id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var pool row
	err := q.commit(func(tx *sql.Tx) (err error) {
		if pool, err = q.smsRow(tx, "pool", "pool", arn, id); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_sms_pool_identities WHERE pool=?", arn); err != nil {
			return err
		}
		return deleteRow(tx, pool)
	})
	if err != nil {
		return nil, err
	}
	document := smsCopy(pool.Document)
	document["Status"] = "DELETING"
	return q.smsOutput(document, nil)
}

// smsPoolMember authorizes and resolves the pool and the sender ID of an
// association request.
func (q *request) smsPoolMember() (pool, identity string, err error) {
	id := dataText(q.input["OriginationIdentity"])
	pool = q.smsPoolARN(dataText(q.input["PoolId"]))
	identity, isSender, err := q.smsOrigination(id, dataText(q.input["IsoCountryCode"]))
	if err != nil {
		return "", "", err
	}
	for _, arn := range []string{pool, identity} {
		if err := q.authorize(arn); err != nil {
			return "", "", err
		}
	}
	if !isSender {
		return "", "", smsNotFound("phone-number", id)
	}
	return pool, identity, nil
}

func (q *request) smsMemberOutput(pool row, sender row) (map[string]any, error) {
	return q.smsOutput(map[string]any{"PoolArn": pool.ARN, "PoolId": pool.ID, "OriginationIdentityArn": sender.ARN,
		"OriginationIdentity": sender.Document["SenderId"], "IsoCountryCode": sender.Document["IsoCountryCode"]}, nil)
}

// Check a member receipt before fresh lookups so a deleted resource
// conflicts with the original token instead of looking like a new request.
func (q *request) smsReplayMember(tx *sql.Tx, identity string) (pool, sender row, replayed bool, err error) {
	arn, replayed, err := q.smsReplay(tx)
	if err != nil || !replayed {
		return pool, sender, replayed, err
	}
	pool, err = q.smsReplayed(tx, "pool", arn)
	if err == nil {
		sender, err = q.smsReplayed(tx, "senderId", identity)
	}
	return pool, sender, replayed, err
}

func smsAssociate(q *request) (map[string]any, error) {
	poolARN, identity, err := q.smsPoolMember()
	if err != nil {
		return nil, err
	}
	poolID, id := dataText(q.input["PoolId"]), dataText(q.input["OriginationIdentity"])
	var pool, sender row
	err = q.commit(func(tx *sql.Tx) (err error) {
		var replayed bool
		if pool, sender, replayed, err = q.smsReplayMember(tx, identity); err != nil || replayed {
			return err
		}
		if pool, err = q.smsRow(tx, "pool", "pool", poolARN, poolID); err != nil {
			return err
		}
		if sender, err = q.smsPoolSender(tx, identity, id, dataText(pool.Document["MessageType"])); err != nil {
			return err
		}
		var members, already int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(identity=?),0) FROM aws_sms_pool_identities WHERE pool=?", identity, poolARN).Scan(&members, &already); err != nil {
			return err
		}
		if already > 0 {
			return smsConflict("RESOURCE_ALREADY_EXISTS", "sender-id", id, "The sender ID is already associated with the pool.")
		}
		if members >= smsMaxPoolIdentities {
			return smsQuota("ORIGINATION_IDENTITIES_PER_POOL", "The pool already holds 100 origination identities.")
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_sms_pool_identities(region,pool,identity) VALUES(?,?,?)", q.region, poolARN, identity)); err != nil {
			return err
		}
		return q.smsRemember(tx, poolARN)
	})
	if err != nil {
		return nil, err
	}
	return q.smsMemberOutput(pool, sender)
}

func smsDisassociate(q *request) (map[string]any, error) {
	poolARN, identity, err := q.smsPoolMember()
	if err != nil {
		return nil, err
	}
	poolID, id := dataText(q.input["PoolId"]), dataText(q.input["OriginationIdentity"])
	var pool, sender row
	err = q.commit(func(tx *sql.Tx) (err error) {
		var replayed bool
		if pool, sender, replayed, err = q.smsReplayMember(tx, identity); err != nil || replayed {
			return err
		}
		if pool, err = q.smsRow(tx, "pool", "pool", poolARN, poolID); err != nil {
			return err
		}
		if sender, err = q.smsRow(tx, "senderId", "sender-id", identity, id); err != nil {
			return err
		}
		var members, present int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(identity=?),0) FROM aws_sms_pool_identities WHERE pool=?", identity, poolARN).Scan(&members, &present); err != nil {
			return err
		}
		if present == 0 {
			return smsConflict("", "sender-id", id, "The sender ID is not associated with the pool.")
		}
		if members == 1 {
			return smsConflict("", "pool", poolID, "The last origination identity of a pool cannot be disassociated; delete the pool instead.")
		}
		if err := exactlyOne(tx.Exec("DELETE FROM aws_sms_pool_identities WHERE pool=? AND identity=?", poolARN, identity)); err != nil {
			return err
		}
		return q.smsRemember(tx, poolARN)
	})
	if err != nil {
		return nil, err
	}
	return q.smsMemberOutput(pool, sender)
}

func smsListPoolIdentitiesCheck(input map[string]any) error {
	return smsUnsupported(input, "Filters")
}

func smsListPoolIdentities(q *request) (map[string]any, error) {
	after, limit, scope, err := q.smsListWindow()
	if err != nil {
		return nil, err
	}
	id := dataText(q.input["PoolId"])
	arn := q.smsPoolARN(id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	// One statement reads the pool and its members, so a concurrent deletion
	// yields either the complete page or the not-found answer.
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT p.id, coalesce(m.seq,0), coalesce(s.arn,''), coalesce(s.id,'')
		FROM aws_catalog_resources p LEFT JOIN aws_sms_pool_identities m ON m.pool=p.arn AND m.seq>?
		LEFT JOIN aws_catalog_resources s ON s.service=p.service AND s.arn=m.identity
		WHERE p.service=? AND p.arn=? AND p.kind='pool' AND p.region=? ORDER BY m.seq LIMIT ?`, after, smsModel, arn, q.region, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]any{"PoolArn": arn}
	items, last, found := []any{}, int64(0), false
	for rows.Next() {
		var poolID, senderARN, senderID string
		var seq int64
		if err := rows.Scan(&poolID, &seq, &senderARN, &senderID); err != nil {
			return nil, err
		}
		found, out["PoolId"] = true, poolID
		if seq == 0 {
			continue
		}
		if len(items) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		name, country, _ := strings.Cut(senderID, "/")
		items, last = append(items, map[string]any{"OriginationIdentityArn": senderARN, "OriginationIdentity": name,
			"IsoCountryCode": country, "NumberCapabilities": []any{"SMS"}}), seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, smsNotFound("pool", id)
	}
	out["OriginationIdentities"] = items
	return q.smsOutput(out, nil)
}
