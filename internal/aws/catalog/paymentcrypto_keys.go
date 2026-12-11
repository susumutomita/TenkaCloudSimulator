package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// AWS Payment Cryptography keeps its keys, their tags and its aliases in
// three tables of its own. The control plane (payment-cryptography) and the
// data plane (payment-cryptography-data) are two official models over the
// same tables. A key never leaves the database: no operation returns its
// material. Key state is not stored: it follows from delete_ms and the
// engine clock on every read, so no background work exists.
const pcSchema = `
CREATE TABLE IF NOT EXISTS aws_paymentcrypto_keys(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, arn TEXT NOT NULL UNIQUE,
 usage TEXT NOT NULL, class TEXT NOT NULL, algorithm TEXT NOT NULL, modes TEXT NOT NULL,
 kcv TEXT NOT NULL, kcv_algorithm TEXT NOT NULL,
 exportable INTEGER NOT NULL, enabled INTEGER NOT NULL,
 created_ms INTEGER NOT NULL, start_ms INTEGER, stop_ms INTEGER, delete_ms INTEGER,
 material BLOB);
CREATE INDEX IF NOT EXISTS aws_paymentcrypto_keys_region ON aws_paymentcrypto_keys(region, seq);
CREATE TABLE IF NOT EXISTS aws_paymentcrypto_tags(
 arn TEXT NOT NULL REFERENCES aws_paymentcrypto_keys(arn) ON DELETE CASCADE,
 tag TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(arn, tag));
CREATE TABLE IF NOT EXISTS aws_paymentcrypto_aliases(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 region TEXT NOT NULL, name TEXT NOT NULL, key_arn TEXT,
 UNIQUE(region, name));`

const (
	pcModel     = "payment-cryptography"
	pcDataModel = "payment-cryptography-data"
	// pcKeyQuota and pcAliasQuota are the default quotas "Keys" and "Aliases"
	// of the page "AWS Payment Cryptography endpoints and quotas": 2,000 in
	// each Region, keys counted without deleted keys.
	pcKeyQuota   = 2000
	pcAliasQuota = 2000
	// pcTagQuota is the limit of the user guide page "About tags in AWS
	// Payment Cryptography": up to 50 user-created tags on a resource.
	pcTagQuota = 50
	// pcDefaultPage is the documented default of MaxResults.
	pcDefaultPage = 50
	// pcDefaultDeleteDays is the documented default waiting period.
	pcDefaultDeleteDays = 7
	// pcDeletedRetention is how long a deleted key is still reported as
	// DELETE_COMPLETE. AWS does not publish it; the simulator chooses 30 days.
	pcDeletedRetention = 30 * 24 * time.Hour
)

var (
	pcModeNames = []string{"Encrypt", "Decrypt", "Wrap", "Unwrap", "Generate", "Sign", "Verify", "DeriveKey", "NoRestrictions"}
	// pcARN matches the two resource ARNs of the service authorization reference.
	pcARN = regexp.MustCompile(`^arn:aws:payment-cryptography:([a-z]{2}-[a-z]{1,16}-[0-9]+):([0-9]{12}):(key/[0-9a-zA-Z]{16,64}|alias/[a-zA-Z0-9/_-]+)$`)

	pcDerive   = [][]string{{"DeriveKey"}, {"NoRestrictions"}}
	pcGenerate = [][]string{{"Generate"}, {"Verify"}, {"Generate", "Verify"}, {"NoRestrictions"}}
	pcEncrypt  = [][]string{{"Encrypt", "Decrypt", "Wrap", "Unwrap"}, {"Encrypt", "Wrap"}, {"Decrypt", "Unwrap"}, {"NoRestrictions"}}
	pcBlockKey = []string{"TDES_2KEY", "TDES_3KEY", "AES_128", "AES_192", "AES_256"}
	pcTDESKey  = []string{"TDES_2KEY", "TDES_3KEY"}
	// pcSymmetricUsages copies the section "Symmetric Keys" of the user guide
	// page "Understanding key attributes for AWS Payment Cryptography key":
	// the key algorithms and the combinations of key modes of use allowed for
	// each key usage. TR31_M7_HMAC_KEY also takes the four HMAC algorithms,
	// which the pages "Creating keys" and "Key types for specific data
	// operations" use for it.
	pcSymmetricUsages = map[string]struct {
		algorithms []string
		modes      [][]string
	}{
		"TR31_B0_BASE_DERIVATION_KEY":           {pcBlockKey, pcDerive},
		"TR31_C0_CARD_VERIFICATION_KEY":         {pcBlockKey, pcGenerate},
		"TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY": {pcBlockKey, pcEncrypt},
		"TR31_E0_EMV_MKEY_APP_CRYPTOGRAMS":      {pcBlockKey, pcDerive},
		"TR31_E1_EMV_MKEY_CONFIDENTIALITY":      {pcBlockKey, pcDerive},
		"TR31_E2_EMV_MKEY_INTEGRITY":            {pcBlockKey, pcDerive},
		"TR31_E4_EMV_MKEY_DYNAMIC_NUMBERS":      {pcBlockKey, pcDerive},
		"TR31_E5_EMV_MKEY_CARD_PERSONALIZATION": {pcBlockKey, pcDerive},
		"TR31_E6_EMV_MKEY_OTHER":                {pcBlockKey, pcDerive},
		"TR31_K0_KEY_ENCRYPTION_KEY":            {pcBlockKey, pcEncrypt},
		"TR31_K1_KEY_BLOCK_PROTECTION_KEY":      {pcBlockKey, pcEncrypt},
		"TR31_M1_ISO_9797_1_MAC_KEY":            {pcTDESKey, pcGenerate},
		"TR31_M3_ISO_9797_3_MAC_KEY":            {pcTDESKey, pcGenerate},
		"TR31_M6_ISO_9797_5_CMAC_KEY":           {pcBlockKey, pcGenerate},
		"TR31_M7_HMAC_KEY":                      {append(append([]string{}, pcBlockKey...), "HMAC_SHA224", "HMAC_SHA256", "HMAC_SHA384", "HMAC_SHA512"), pcGenerate},
		"TR31_P0_PIN_ENCRYPTION_KEY":            {pcBlockKey, pcEncrypt},
		"TR31_V1_IBM3624_PIN_VERIFICATION_KEY":  {pcBlockKey, pcGenerate},
		"TR31_V2_VISA_PIN_VERIFICATION_KEY":     {pcBlockKey, pcGenerate},
	}
)

// initPaymentCryptography creates the tables and moves the aliases of the
// previous release, which kept them as shared catalog rows that named no
// key, into the alias table. A row it cannot read stays where it is and is
// reported; start-up never fails because of one stored row.
func initPaymentCryptography(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(pcSchema); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT region, name, "+columns+" FROM aws_catalog_resources WHERE service=? AND kind='alias' ORDER BY seq", pcModel)
	if err != nil {
		return err
	}
	var old []row
	for rows.Next() {
		var region, name string
		r, err := scanRow(keyedScan{rows, []any{&region, &name}})
		if err != nil {
			log.Printf("payment-cryptography: leaving the unreadable stored alias %q in %s in place: %v", name, region, err)
			continue
		}
		old = append(old, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range old {
		// The previous release validated the name against the official
		// pattern; a row that does not hold such a name was not written by it.
		if name, _ := r.Document["AliasName"].(string); name != r.Name || !pcAliasName.MatchString(name) {
			log.Printf("payment-cryptography: leaving the stored alias %q in %s unmigrated: it is not an alias name", r.Name, r.Region)
			continue
		}
		if _, err := tx.Exec("INSERT INTO aws_paymentcrypto_aliases(region, name) VALUES(?, ?) ON CONFLICT(region, name) DO NOTHING", r.Region, r.Name); err != nil {
			return err
		}
		if err := deleteRow(tx, r); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type pcKey struct {
	seq                                  int64
	region, arn, usage, class, algorithm string
	modes                                map[string]bool
	kcv, kcvAlgorithm                    string
	exportable, enabled                  bool
	created                              int64
	start, stop, deletion                sql.NullInt64
	material                             []byte
}

const pcKeyColumns = "seq, region, arn, usage, class, algorithm, modes, kcv, kcv_algorithm, exportable, enabled, created_ms, start_ms, stop_ms, delete_ms, material"

func pcScanKey(s scanner) (*pcKey, error) {
	var k pcKey
	var modes string
	if err := s.Scan(&k.seq, &k.region, &k.arn, &k.usage, &k.class, &k.algorithm, &modes, &k.kcv, &k.kcvAlgorithm, &k.exportable, &k.enabled, &k.created, &k.start, &k.stop, &k.deletion, &k.material); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(modes), &k.modes); err != nil || k.modes == nil {
		return nil, errors.New("stored payment cryptography key modes are corrupt")
	}
	return &k, nil
}

// state derives the key state at the engine clock. gone reports a deleted
// key whose retention has ended: it is no longer reported at all.
func (k *pcKey) state(now time.Time) (state string, gone bool) {
	switch {
	case !k.deletion.Valid:
		return "CREATE_COMPLETE", false
	case now.UnixMilli() < k.deletion.Int64:
		return "DELETE_PENDING", false
	}
	return "DELETE_COMPLETE", now.UnixMilli() >= k.deletion.Int64+pcDeletedRetention.Milliseconds()
}

// pcLoadKey reads one key by ARN. A deleted key past its retention reads as
// absent, like a key that never existed.
func pcLoadKey(db querier, arn string, now time.Time) (*pcKey, error) {
	k, err := pcScanKey(db.QueryRow("SELECT "+pcKeyColumns+" FROM aws_paymentcrypto_keys WHERE arn=?", arn))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, gone := k.state(now); gone {
		return nil, nil
	}
	return k, nil
}

func pcMissing(identifier string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The resource " + identifier + " does not exist in this account and Region.", fields: map[string]any{"ResourceId": identifier}}
}

func pcConflict(format string, args ...any) error {
	f := invalid(format, args...)
	f.kind, f.code = "conflict", "ConflictException"
	return f
}

func pcQuota(format string, args ...any) error {
	f := invalid(format, args...)
	f.kind, f.code = "limit", "ServiceQuotaExceededException"
	return f
}

func (q *request) pcKeyARN(id string) string {
	return "arn:aws:payment-cryptography:" + q.region + ":" + q.e.cfg.Account + ":key/" + id
}

func (q *request) pcAliasARN(name string) string {
	return "arn:aws:payment-cryptography:" + q.region + ":" + q.e.cfg.Account + ":" + name
}

// pcTarget is a parsed KeyIdentifier: a key ARN, or an alias given by name or
// by ARN. local is false for an ARN of another account or Region, which can
// name nothing here.
type pcTarget struct {
	identifier string
	alias      string // alias name, when the identifier names an alias
	arn        string // the ARN the identifier names
	local      bool
}

func (q *request) pcParse(identifier string) pcTarget {
	t := pcTarget{identifier: identifier, local: true}
	if match := pcARN.FindStringSubmatch(identifier); match != nil {
		t.arn = identifier
		t.local = match[1] == q.region && match[2] == q.e.cfg.Account
		if match[3][0] == 'a' {
			t.alias = match[3]
		}
		return t
	}
	t.alias, t.arn = identifier, q.pcAliasARN(identifier)
	return t
}

// pcResolve reads the key a target names at the engine clock, or nil. An
// alias resolves through its row; an alias that names no key, or a key that
// no longer exists, resolves to nothing.
func (q *request) pcResolve(db querier, t pcTarget, now time.Time) (*pcKey, error) {
	if !t.local {
		return nil, nil
	}
	if t.alias != "" {
		alias, err := pcLoadAlias(db, q.region, t.alias)
		if err != nil || alias == nil || !alias.keyARN.Valid {
			return nil, err
		}
		// An alias of a deleted key is unassigned and names nothing.
		key, err := pcLoadKey(db, alias.keyARN.String, now)
		if err != nil || key == nil {
			return nil, err
		}
		if state, _ := key.state(now); state == "DELETE_COMPLETE" {
			return nil, nil
		}
		return key, nil
	}
	return pcLoadKey(db, t.arn, now)
}

// pcAuthorizedKey authorizes the operation and then reads the key that
// KeyIdentifier names. The service authorization reference lists the key for
// every such operation and, for some, the alias as well: withAlias also
// authorizes the alias ARN when the request names an alias. A caller who may
// not act on the key learns nothing: an alias that resolves to no key is
// authorized against every key of the Region before it is reported missing.
func (q *request) pcAuthorizedKey(identifier string, withAlias bool, now time.Time) (*pcKey, pcTarget, error) {
	t := q.pcParse(identifier)
	key, err := q.pcResolve(q.e.store.db, t, now)
	if err != nil {
		return nil, t, err
	}
	if t.alias != "" && withAlias {
		if err := q.authorize(t.arn); err != nil {
			return nil, t, err
		}
	}
	resource := q.pcKeyARN("*")
	switch {
	case key != nil:
		resource = key.arn
	case t.alias == "":
		resource = t.arn
	}
	if err := q.authorize(resource); err != nil {
		return nil, t, err
	}
	if key == nil {
		return nil, t, pcMissing(identifier)
	}
	return key, t, nil
}

// pcSameKey reads, inside the writing transaction, the key the target names
// now. The request was authorized for one key; when the identifier no longer
// names that key (an alias was repointed, the key is gone) the resource is
// reported missing and nothing is written.
func (q *request) pcSameKey(tx querier, t pcTarget, authorized *pcKey, now time.Time) (*pcKey, error) {
	current, err := q.pcResolve(tx, t, now)
	if err != nil {
		return nil, err
	}
	if current == nil || current.arn != authorized.arn {
		return nil, pcMissing(t.identifier)
	}
	return current, nil
}

func pcTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func (k *pcKey) attributes() map[string]any {
	modes := map[string]any{}
	for _, name := range pcModeNames {
		modes[name] = k.modes[name]
	}
	return map[string]any{"KeyUsage": k.usage, "KeyClass": k.class, "KeyAlgorithm": k.algorithm, "KeyModesOfUse": modes}
}

// document renders the official Key structure. A key that is not enabled
// carries the time its use stopped and an enabled one the time it started,
// as the examples of "Enabling and disabling keys" show them.
func (k *pcKey) document(now time.Time) map[string]any {
	state, _ := k.state(now)
	out := map[string]any{
		"KeyArn": k.arn, "KeyAttributes": k.attributes(), "KeyCheckValue": k.kcv, "KeyCheckValueAlgorithm": k.kcvAlgorithm,
		"Enabled": k.enabled, "Exportable": k.exportable, "KeyState": state, "KeyOrigin": "AWS_PAYMENT_CRYPTOGRAPHY",
		"CreateTimestamp": pcTime(k.created),
	}
	if k.start.Valid {
		out["UsageStartTimestamp"] = pcTime(k.start.Int64)
	}
	if k.stop.Valid {
		out["UsageStopTimestamp"] = pcTime(k.stop.Int64)
	}
	switch state {
	case "DELETE_PENDING":
		out["DeletePendingTimestamp"] = pcTime(k.deletion.Int64)
	case "DELETE_COMPLETE":
		out["DeleteTimestamp"] = pcTime(k.deletion.Int64)
	}
	return out
}

// pcOutput projects a handler's result onto the official output shape.
func (q *request) pcOutput(value map[string]any) (map[string]any, error) {
	if q.official.Output == "" {
		return map[string]any{}, nil
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode the payment cryptography output")
	}
	return projected.(map[string]any), nil
}

func (q *request) pcKeyOutput(k *pcKey, now time.Time) (map[string]any, error) {
	return q.pcOutput(map[string]any{"Key": k.document(now)})
}

func pcSameSet(modes map[string]bool, allowed []string) bool {
	count := 0
	for _, on := range modes {
		if on {
			count++
		}
	}
	if count != len(allowed) {
		return false
	}
	for _, name := range allowed {
		if !modes[name] {
			return false
		}
	}
	return true
}

func pcAllows(modes map[string]bool, combinations [][]string) bool {
	for _, allowed := range combinations {
		if pcSameSet(modes, allowed) {
			return true
		}
	}
	return false
}

// pcControl reports a control character, which no tag key or value may hold.
func pcControl(text string) bool {
	return strings.ContainsFunc(text, unicode.IsControl)
}

// pcTags reads the Tags member. It refuses a repeated tag key, a key with the
// reserved aws: prefix and control characters in a key or value. The pinned
// model gives tag keys and values no pattern; the reserved prefix is the rule
// of "Tag naming limits and requirements" in the Tag Editor user guide.
func pcTags(value any) (map[string]string, error) {
	tags := map[string]string{}
	items, _ := value.([]any)
	for _, item := range items {
		tag, _ := item.(map[string]any)
		key, _ := tag["Key"].(string)
		text, _ := tag["Value"].(string)
		if _, repeated := tags[key]; repeated {
			return nil, invalid("Tags names the tag key %q more than once.", key)
		}
		if strings.HasPrefix(key, "aws:") {
			return nil, invalid("Tag keys that begin with aws: are reserved for AWS.")
		}
		if pcControl(key) || pcControl(text) {
			return nil, invalid("Tag keys and values cannot contain control characters.")
		}
		tags[key] = text
	}
	return tags, nil
}

// pcPurge finishes deletions whose deadline has passed in one Region: it
// erases the key material and the tags of keys that are DELETE_COMPLETE, and
// removes the rows whose retention has ended. Neither changes what any read
// reports, because reads derive both from the deadline already.
func pcPurge(tx *sql.Tx, region string, now time.Time) error {
	at := now.UnixMilli()
	if _, err := tx.Exec("UPDATE aws_paymentcrypto_keys SET material=NULL WHERE region=? AND delete_ms<=? AND material IS NOT NULL", region, at); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM aws_paymentcrypto_tags WHERE arn IN (SELECT arn FROM aws_paymentcrypto_keys WHERE region=? AND delete_ms<=?)", region, at); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM aws_paymentcrypto_keys WHERE region=? AND delete_ms<=?", region, at-pcDeletedRetention.Milliseconds())
	return err
}

func pcCreateKey(q *request) (map[string]any, error) {
	attributes, _ := q.input["KeyAttributes"].(map[string]any)
	usage, _ := attributes["KeyUsage"].(string)
	class, _ := attributes["KeyClass"].(string)
	algorithm, _ := attributes["KeyAlgorithm"].(string)
	supplied, _ := attributes["KeyModesOfUse"].(map[string]any)
	modes := map[string]bool{}
	for _, name := range pcModeNames {
		modes[name], _ = supplied[name].(bool)
	}
	if class != "SYMMETRIC_KEY" {
		return nil, invalid("The simulator generates symmetric keys only: KeyClass %s needs an asymmetric key pair or an import, and the certificates that go with it, which are not simulated.", class)
	}
	allowed, ok := pcSymmetricUsages[usage]
	if !ok {
		return nil, invalid("KeyUsage %s has no symmetric key attributes in \"Understanding key attributes\"; asymmetric keys are not simulated.", usage)
	}
	if !containsString(allowed.algorithms, algorithm) {
		return nil, invalid("KeyAlgorithm %s is not allowed for KeyUsage %s.", algorithm, usage)
	}
	if !pcAllows(modes, allowed.modes) {
		return nil, invalid("KeyModesOfUse is not an allowed combination for KeyUsage %s.", usage)
	}
	kcvAlgorithm := pcDefaultKCVAlgorithm(algorithm)
	if requested, sent := q.input["KeyCheckValueAlgorithm"].(string); sent && requested != kcvAlgorithm {
		return nil, invalid("The simulator computes the key check value of a %s key with %s only, as the API reference defines it.", algorithm, kcvAlgorithm)
	}
	if _, sent := q.input["DeriveKeyUsage"]; sent {
		return nil, invalid("DeriveKeyUsage applies to ECC key pairs, which are not simulated.")
	}
	if regions, _ := q.input["ReplicationRegions"].([]any); len(regions) > 0 {
		return nil, invalid("Multi-Region key replication is not simulated; ReplicationRegions would be ignored.")
	}
	tags, err := pcTags(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	id, err := newID("alnum:16", "")
	if err != nil {
		return nil, err
	}
	// The service authorization reference lists no resource type for
	// CreateKey and authorizes it with payment-cryptography:CreateKey and
	// payment-cryptography:TagResource. TagResource is checked on the new
	// key when the request carries tags.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", q.pcKeyARN(id)); err != nil {
			return nil, err
		}
	}
	if len(tags) > pcTagQuota {
		return nil, pcQuota("A key can have up to %d tags.", pcTagQuota)
	}
	material, err := pcNewMaterial(algorithm)
	if err != nil {
		return nil, err
	}
	kcv, err := pcKCV(algorithm, material)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(modes)
	if err != nil {
		return nil, err
	}
	now := q.now()
	key := &pcKey{region: q.region, arn: q.pcKeyARN(id), usage: usage, class: class, algorithm: algorithm, modes: modes, kcv: kcv, kcvAlgorithm: kcvAlgorithm, created: now.UnixMilli()}
	key.exportable, _ = q.input["Exportable"].(bool)
	key.enabled = true
	if enabled, sent := q.input["Enabled"].(bool); sent {
		key.enabled = enabled
	}
	if key.enabled {
		key.start = sql.NullInt64{Int64: now.UnixMilli(), Valid: true}
	}
	err = q.commit(func(tx *sql.Tx) error {
		if err := pcPurge(tx, q.region, now); err != nil {
			return err
		}
		var live int
		if err := tx.QueryRow("SELECT count(*) FROM aws_paymentcrypto_keys WHERE region=? AND (delete_ms IS NULL OR delete_ms>?)", q.region, now.UnixMilli()).Scan(&live); err != nil {
			return err
		}
		if live >= pcKeyQuota {
			return pcQuota("The Region already holds %d keys, the default quota \"Keys\".", pcKeyQuota)
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_paymentcrypto_keys(region, arn, usage, class, algorithm, modes, kcv, kcv_algorithm, exportable, enabled, created_ms, start_ms, material) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
			key.region, key.arn, key.usage, key.class, key.algorithm, string(encoded), key.kcv, key.kcvAlgorithm, key.exportable, key.enabled, key.created, key.start, material)); err != nil {
			return err
		}
		for tag, value := range tags {
			if _, err := tx.Exec("INSERT INTO aws_paymentcrypto_tags(arn, tag, value) VALUES(?,?,?)", key.arn, tag, value); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.pcKeyOutput(key, now)
}

func pcGetKey(q *request) (map[string]any, error) {
	now := q.now()
	key, _, err := q.pcAuthorizedKey(dataText(q.input["KeyIdentifier"]), false, now)
	if err != nil {
		return nil, err
	}
	return q.pcKeyOutput(key, now)
}

// pcPage reads the MaxResults and NextToken members of a list request.
func (q *request) pcPage(scope string) (limit int, after int64, err error) {
	limit = pcDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, invalid("NextToken is not a token of this request.")
		}
	}
	return limit, after, nil
}

func pcListKeys(q *request) (map[string]any, error) {
	wanted, _ := q.input["KeyState"].(string)
	limit, after, err := q.pcPage(wanted)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+pcKeyColumns+" FROM aws_paymentcrypto_keys WHERE region=? AND seq>? ORDER BY seq", q.region, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []any{}
	out := map[string]any{}
	for rows.Next() {
		key, err := pcScanKey(rows)
		if err != nil {
			return nil, err
		}
		state, gone := key.state(now)
		if gone || wanted != "" && state != wanted {
			continue
		}
		if len(keys) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, wanted, after)
			break
		}
		after = key.seq
		keys = append(keys, map[string]any{"KeyArn": key.arn, "KeyState": state, "KeyAttributes": key.attributes(), "KeyCheckValue": key.kcv, "Exportable": key.exportable, "Enabled": key.enabled})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["Keys"] = keys
	return q.pcOutput(out)
}

// pcChangeKey authorizes a lifecycle operation on one key and applies change
// to the row as it is inside the writing transaction.
func (q *request) pcChangeKey(change func(key *pcKey, state string, now time.Time) error) (map[string]any, error) {
	now := q.now()
	authorized, target, err := q.pcAuthorizedKey(dataText(q.input["KeyIdentifier"]), false, now)
	if err != nil {
		return nil, err
	}
	var key *pcKey
	err = q.commit(func(tx *sql.Tx) error {
		if key, err = q.pcSameKey(tx, target, authorized, now); err != nil {
			return err
		}
		state, _ := key.state(now)
		if state == "DELETE_COMPLETE" {
			return pcMissing(target.identifier)
		}
		if err := change(key, state, now); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_paymentcrypto_keys SET enabled=?, start_ms=?, stop_ms=?, delete_ms=? WHERE arn=?", key.enabled, key.start, key.stop, key.deletion, key.arn))
	})
	if err != nil {
		return nil, err
	}
	return q.pcKeyOutput(key, now)
}

func pcStamp(at time.Time) sql.NullInt64 { return sql.NullInt64{Int64: at.UnixMilli(), Valid: true} }

func (k *pcKey) stopUse(now time.Time) {
	if k.enabled {
		k.enabled, k.start, k.stop = false, sql.NullInt64{}, pcStamp(now)
	}
}

func pcDeleteKey(q *request) (map[string]any, error) {
	days := int64(pcDefaultDeleteDays)
	if n, ok := q.input["DeleteKeyInDays"].(int64); ok {
		days = n
	}
	return q.pcChangeKey(func(key *pcKey, state string, now time.Time) error {
		if state != "CREATE_COMPLETE" {
			return pcConflict("The key is already scheduled for deletion.")
		}
		// DeleteKey "disables the specified key" for the waiting period.
		key.stopUse(now)
		key.deletion = pcStamp(now.Add(time.Duration(days) * 24 * time.Hour))
		return nil
	})
}

func pcRestoreKey(q *request) (map[string]any, error) {
	return q.pcChangeKey(func(key *pcKey, state string, _ time.Time) error {
		if state != "DELETE_PENDING" {
			return pcConflict("The key is not scheduled for deletion.")
		}
		key.deletion = sql.NullInt64{}
		return nil
	})
}

func pcStartKeyUsage(q *request) (map[string]any, error) {
	return q.pcChangeKey(func(key *pcKey, state string, now time.Time) error {
		if state != "CREATE_COMPLETE" {
			return pcConflict("A key that is scheduled for deletion cannot be enabled; restore it first.")
		}
		if !key.enabled {
			key.enabled, key.start, key.stop = true, pcStamp(now), sql.NullInt64{}
		}
		return nil
	})
}

func pcStopKeyUsage(q *request) (map[string]any, error) {
	return q.pcChangeKey(func(key *pcKey, state string, now time.Time) error {
		if state != "CREATE_COMPLETE" {
			return pcConflict("A key that is scheduled for deletion is already disabled.")
		}
		key.stopUse(now)
		return nil
	})
}

// pcTaggedKey authorizes a tag operation on the key ARN and reads the key.
// A deleted key has no tags left and is reported missing.
func (q *request) pcTaggedKey(now time.Time) (*pcKey, pcTarget, error) {
	key, target, err := q.pcAuthorizedKey(dataText(q.input["ResourceArn"]), false, now)
	if err != nil {
		return nil, target, err
	}
	if state, _ := key.state(now); state == "DELETE_COMPLETE" {
		return nil, target, pcMissing(target.identifier)
	}
	return key, target, nil
}

// pcRetag changes the tags of a key that is not pending deletion: the user
// guide allows tagging and untagging "unless they are pending deletion".
func (q *request) pcRetag(change func(tx *sql.Tx, arn string) error) (map[string]any, error) {
	now := q.now()
	authorized, target, err := q.pcTaggedKey(now)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		key, err := q.pcSameKey(tx, target, authorized, now)
		if err != nil {
			return err
		}
		if state, _ := key.state(now); state != "CREATE_COMPLETE" {
			return pcConflict("The tags of a key that is pending deletion cannot be changed.")
		}
		return change(tx, key.arn)
	})
	return map[string]any{}, err
}

func pcTagResource(q *request) (map[string]any, error) {
	tags, err := pcTags(q.input["Tags"])
	if err != nil {
		return nil, err
	}
	return q.pcRetag(func(tx *sql.Tx, arn string) error {
		for tag, value := range tags {
			if _, err := tx.Exec("INSERT INTO aws_paymentcrypto_tags(arn, tag, value) VALUES(?,?,?) ON CONFLICT(arn, tag) DO UPDATE SET value=excluded.value", arn, tag, value); err != nil {
				return err
			}
		}
		var total int
		if err := tx.QueryRow("SELECT count(*) FROM aws_paymentcrypto_tags WHERE arn=?", arn).Scan(&total); err != nil {
			return err
		}
		if total > pcTagQuota {
			return pcQuota("A key can have up to %d tags.", pcTagQuota)
		}
		return nil
	})
}

func pcUntagResource(q *request) (map[string]any, error) {
	keys, _ := q.input["TagKeys"].([]any)
	return q.pcRetag(func(tx *sql.Tx, arn string) error {
		for _, key := range keys {
			if _, err := tx.Exec("DELETE FROM aws_paymentcrypto_tags WHERE arn=? AND tag=?", arn, dataText(key)); err != nil {
				return err
			}
		}
		return nil
	})
}

func pcListTags(q *request) (map[string]any, error) {
	arn := dataText(q.input["ResourceArn"])
	limit, after, err := q.pcPage(arn)
	if err != nil {
		return nil, err
	}
	key, _, err := q.pcTaggedKey(q.now())
	if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT tag, value FROM aws_paymentcrypto_tags WHERE arn=?", key.arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all [][2]string
	for rows.Next() {
		var tag [2]string
		if err := rows.Scan(&tag[0], &tag[1]); err != nil {
			return nil, err
		}
		all = append(all, tag)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Tags are listed in byte order of their keys; a token is the number of
	// tags already returned.
	sort.Slice(all, func(i, j int) bool { return all[i][0] < all[j][0] })
	out := map[string]any{}
	tags := []any{}
	for index := range all {
		// The token counts the tags already returned; one that points past
		// the last tag yields an empty page.
		if int64(index) < after {
			continue
		}
		if len(tags) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, arn, int64(index))
			break
		}
		tags = append(tags, map[string]any{"Key": all[index][0], "Value": all[index][1]})
	}
	out["Tags"] = tags
	return q.pcOutput(out)
}
