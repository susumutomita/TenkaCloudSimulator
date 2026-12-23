package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// AWS Shield attack records. The simulator detects and mitigates nothing: the
// only source of a record is the simulator operator, who supplies the whole
// set as synthetic data through ShieldSetAttacks. The label stands in the one
// member every attack answer has room for: each AttackId begins with
// shieldSynthetic, and the table refuses any other.

const shieldSynthetic = "synthetic-"

// shieldVectorTypes are the attack types the VectorType documentation lists.
var shieldVectorTypes = []string{"UDP_TRAFFIC", "UDP_FRAGMENT", "GENERIC_UDP_REFLECTION", "DNS_REFLECTION", "NTP_REFLECTION",
	"CHARGEN_REFLECTION", "SSDP_REFLECTION", "PORT_MAPPER", "RIP_REFLECTION", "SNMP_REFLECTION", "MSSQL_REFLECTION", "NET_BIOS_REFLECTION",
	"SYN_FLOOD", "ACK_FLOOD", "REQUEST_FLOOD", "HTTP_REFLECTION", "UDS_REFLECTION", "MEMCACHED_REFLECTION"}

// shieldVolumeUnits maps a counter's Unit to the AttackVolume member it counts
// for. This is the simulator's rule: AWS shows BPS in its own example of a
// counter and does not document how it computes the volume.
var shieldVolumeUnits = map[string]string{"BPS": "BitsPerSecond", "PPS": "PacketsPerSecond", "RPS": "RequestsPerSecond"}

// ShieldAttackSet is the whole set of attack records the operator supplies,
// each an AttackDetail of the official model.
type ShieldAttackSet struct {
	Attacks []json.RawMessage `json:"attacks"`
}

// ShieldAttackCount reports how many synthetic records the simulator now holds.
type ShieldAttackCount struct {
	Attacks   int  `json:"attacks"`
	Synthetic bool `json:"synthetic"`
}

type shieldCounter struct {
	Max  *float64
	Unit string
}

// shieldAttack is one stored AttackDetail: the complete document and the
// members the simulator reads from it.
type shieldAttack struct {
	document       map[string]any
	ID             string `json:"AttackId"`
	ResourceArn    string
	StartTime      time.Time
	EndTime        *time.Time
	AttackCounters []shieldCounter
	SubResources   []struct {
		Counters      []shieldCounter
		AttackVectors []struct {
			VectorType     string
			VectorCounters []shieldCounter
		}
	}
}

// shieldExact decodes one JSON value and keeps its numbers as they are written.
func shieldExact(text []byte, into any) error {
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.UseNumber()
	return decoder.Decode(into)
}

func shieldReadAttack(text []byte) (a shieldAttack, err error) {
	if err = json.Unmarshal(text, &a); err != nil {
		return a, err
	}
	return a, shieldExact(text, &a.document)
}

// vectors lists the distinct attack types of the sub-resources, the only place
// an AttackDetail names them, so a summary always agrees with its detail.
func (a shieldAttack) vectors() []string {
	out := []string{}
	for _, sub := range a.SubResources {
		for _, vector := range sub.AttackVectors {
			if !slices.Contains(out, vector.VectorType) {
				out = append(out, vector.VectorType)
			}
		}
	}
	return out
}

func (a shieldAttack) summary() map[string]any {
	vectors := []any{}
	for _, kind := range a.vectors() {
		vectors = append(vectors, map[string]any{"VectorType": kind})
	}
	out := map[string]any{"AttackVectors": vectors}
	for _, member := range []string{"AttackId", "ResourceArn", "StartTime", "EndTime"} {
		out[member] = a.document[member]
	}
	return out
}

func (a shieldAttack) counters() []shieldCounter {
	out := slices.Clone(a.AttackCounters)
	for _, sub := range a.SubResources {
		out = append(out, sub.Counters...)
		for _, vector := range sub.AttackVectors {
			out = append(out, vector.VectorCounters...)
		}
	}
	return out
}

// shieldAttacks reads the attack records in the order the operator gave them.
func shieldAttacks(db querier) ([]shieldAttack, error) {
	rows, err := db.Query("SELECT document FROM aws_shield_attacks ORDER BY position")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []shieldAttack{}
	for rows.Next() {
		var text []byte
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		attack, err := shieldReadAttack(text)
		if err != nil {
			return nil, err
		}
		out = append(out, attack)
	}
	return out, rows.Err()
}

// ShieldSetAttacks replaces the attack records of the account with set. It is
// not an AWS API; the server exposes it to the simulator operator only. A
// refusal changes nothing.
func (e *Engine) ShieldSetAttacks(ctx context.Context, set ShieldAttackSet) (done ShieldAttackCount, err error) {
	if set.Attacks == nil {
		return done, controlRefusal(http.StatusBadRequest, "attacks must be a list; an empty list removes every record.")
	}
	model, err := loadModel("shield")
	if err != nil {
		return done, err
	}
	q := &request{e: e, ctx: ctx}
	tx, err := q.beginMutation()
	if err != nil {
		return done, err
	}
	defer tx.Rollback()
	if err := q.shieldReplaceAttacks(tx, model, set.Attacks); err != nil {
		var refused *fault
		if !errors.As(err, &refused) {
			return done, err
		}
		status := http.StatusConflict
		if refused.kind == "validation" {
			status = http.StatusBadRequest
		}
		return done, controlRefusal(status, "%s", refused.message)
	}
	return ShieldAttackCount{Attacks: len(set.Attacks), Synthetic: true}, q.commitMutation(tx)
}

func (q *request) shieldReplaceAttacks(tx *sql.Tx, model *Model, records []json.RawMessage) error {
	if _, err := tx.Exec("DELETE FROM aws_shield_attacks"); err != nil || len(records) == 0 {
		return err
	}
	if _, err := q.shieldCurrent(tx); err != nil {
		return err
	}
	protections, err := listKind(tx, "shield", "protection")
	if err != nil {
		return err
	}
	for i, text := range records {
		at := fmt.Sprintf("attacks[%d]", i)
		var raw any
		if err := shieldExact(text, &raw); err != nil {
			return err
		}
		decoded, err := (&decoder{model: model}).decode("AttackDetail", raw, at, 0)
		if err != nil {
			return err
		}
		document := decoded.(map[string]any)
		if _, sent := document["Mitigations"]; sent {
			return invalid("%s.Mitigations must not be sent: the simulator mitigates nothing.", at)
		}
		document["Mitigations"] = []any{}
		encoded, err := json.Marshal(stored(document))
		if err != nil {
			return err
		}
		attack, err := shieldReadAttack(encoded)
		if err != nil {
			return err
		}
		if err := attack.check(at, q.now()); err != nil {
			return err
		}
		if !slices.ContainsFunc(protections, func(p row) bool { return p.Document["ResourceArn"] == attack.ResourceArn }) {
			return &fault{kind: "conflict", message: at + ".ResourceArn is not protected by Shield Advanced in this simulator: " + attack.ResourceArn}
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_shield_attacks VALUES(?,?,?)", i+1, attack.ID, string(encoded))); err != nil {
			return err
		}
	}
	return nil
}

// check applies what the AttackDetail shape cannot express.
func (a shieldAttack) check(at string, now time.Time) error {
	if !strings.HasPrefix(a.ID, shieldSynthetic) {
		return invalid("%s.AttackId must begin with %s, because the record is synthetic.", at, shieldSynthetic)
	}
	if a.StartTime.IsZero() || a.StartTime.After(now) {
		return invalid("%s needs a StartTime that is not in the future.", at)
	}
	if a.EndTime != nil && (a.EndTime.Before(a.StartTime) || a.EndTime.After(now)) {
		return invalid("%s.EndTime must lie between StartTime and now; leave it out for an attack that has not ended.", at)
	}
	for _, kind := range a.vectors() {
		if !slices.Contains(shieldVectorTypes, kind) {
			return invalid("%s names the VectorType %s, which AWS Shield does not document.", at, kind)
		}
	}
	return nil
}

// shieldRange reads a TimeRange filter. A time that is absent, such as the end
// of an attack that has not ended, lies in no range that has a bound.
func (q *request) shieldRange(member string) (func(*time.Time) bool, error) {
	window, _ := q.input[member].(map[string]any)
	from, hasFrom := window["FromInclusive"].(time.Time)
	to, hasTo := window["ToExclusive"].(time.Time)
	if hasFrom && hasTo && !from.Before(to) {
		return nil, Failure("InvalidParameterException", member+" must have FromInclusive before ToExclusive.")
	}
	return func(at *time.Time) bool {
		return !hasFrom && !hasTo || at != nil && (!hasFrom || !at.Before(from)) && (!hasTo || at.Before(to))
	}, nil
}

func shieldListAttacks(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	started, err := q.shieldRange("StartTime")
	if err != nil {
		return nil, err
	}
	ended, err := q.shieldRange("EndTime")
	if err != nil {
		return nil, err
	}
	attacks, err := shieldAttacks(q.e.store.db)
	if err != nil {
		return nil, err
	}
	resources, _ := q.input["ResourceArns"].([]any)
	// A token names the filters and the records it was issued for, so it does
	// not continue a list the operator has replaced.
	scope := fingerprint(q.input, "NextToken", "MaxResults")
	rows := []row{}
	for i, a := range attacks {
		scope += " " + a.ID
		if (len(resources) == 0 || slices.Contains(resources, any(a.ResourceArn))) && started(&a.StartTime) && ended(a.EndTime) {
			rows = append(rows, row{Seq: int64(i + 1), Document: a.summary()})
		}
	}
	page, next, err := q.shieldPage(rows, scope)
	if err != nil {
		return nil, err
	}
	summaries := []any{}
	for _, r := range page {
		summaries = append(summaries, r.Document)
	}
	out := map[string]any{"AttackSummaries": summaries}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

// shieldDescribeAttack answers an ID without a record with the documented
// error for an attack that does not exist.
func shieldDescribeAttack(q *request) (map[string]any, error) {
	id, _ := q.input["AttackId"].(string)
	if err := q.authorize(q.shieldARN("attack", id)); err != nil {
		return nil, err
	}
	attacks, err := shieldAttacks(q.e.store.db)
	if err != nil {
		return nil, err
	}
	for _, a := range attacks {
		if a.ID == id {
			return map[string]any{"Attack": a.document}, nil
		}
	}
	return nil, Failure("AccessDeniedException", "The attack does not exist, or you do not have permission to access it.")
}

// shieldAttackStatistics counts the records that started in the documented
// range: from midnight UTC one year ago to midnight UTC today.
func shieldAttackStatistics(q *request) (map[string]any, error) {
	if err := q.shieldAuthorize(); err != nil {
		return nil, err
	}
	attacks, err := shieldAttacks(q.e.store.db)
	if err != nil {
		return nil, err
	}
	today := q.now().Truncate(24 * time.Hour)
	from := today.AddDate(-1, 0, 0)
	count, largest := int64(0), map[string]float64{}
	for _, a := range attacks {
		if a.StartTime.Before(from) || !a.StartTime.Before(today) {
			continue
		}
		count++
		for _, c := range a.counters() {
			if member := shieldVolumeUnits[c.Unit]; member != "" && c.Max != nil {
				largest[member] = max(largest[member], *c.Max)
			}
		}
	}
	item := map[string]any{"AttackCount": count}
	if len(largest) > 0 {
		volume := map[string]any{}
		for member, value := range largest {
			volume[member] = map[string]any{"Max": value}
		}
		item["AttackVolume"] = volume
	}
	return map[string]any{"TimeRange": map[string]any{"FromInclusive": from, "ToExclusive": today}, "DataItems": []any{item}}, nil
}
