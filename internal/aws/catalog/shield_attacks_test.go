package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// attacks supplies operator records from JSON, as the server control does.
func (h *harness) attacks(list string) error {
	h.t.Helper()
	var set ShieldAttackSet
	if err := json.Unmarshal([]byte(`{"attacks":`+list+`}`), &set); err != nil {
		h.t.Fatal(err)
	}
	_, err := h.engine.ShieldSetAttacks(h.t.Context(), set)
	return err
}

// attackIDs lists the attack IDs ListAttacks answers for input.
func (h *harness) attackIDs(input map[string]any) string {
	h.t.Helper()
	r := h.shield("ListAttacks", input)
	expect(h.t, r, 200, "")
	ids := []string{}
	for _, summary := range shieldList(r, "AttackSummaries") {
		ids = append(ids, strings.TrimPrefix(str(summary.(map[string]any)["AttackId"]), shieldSynthetic))
	}
	return strings.Join(ids, " ")
}

const shieldTwoAttacks = `[
 {"AttackId":"synthetic-flood","ResourceArn":"` + shieldCF + `","StartTime":"2026-10-01T00:00:00Z","EndTime":"2026-10-01T01:00:00Z",
  "AttackCounters":[{"Name":"SYN_FLOOD_BPS","Max":2000.5,"Unit":"BPS"}],
  "SubResources":[{"Type":"IP","Id":"192.0.2.1","AttackVectors":[{"VectorType":"SYN_FLOOD","VectorCounters":[{"Max":900,"Unit":"PPS"},{"Max":7000,"Unit":"BPS"}]}]},
                  {"Type":"IP","Id":"192.0.2.2","AttackVectors":[{"VectorType":"SYN_FLOOD"},{"VectorType":"UDP_TRAFFIC"}]}],
  "AttackProperties":[{"AttackLayer":"NETWORK","AttackPropertyIdentifier":"SOURCE_ASN","TopContributors":[{"Name":"64496","Value":9007199254740993}],"Unit":"BYTES"}]},
 {"AttackId":"synthetic-today","ResourceArn":"` + shieldZone + `","StartTime":"2026-11-06T01:00:00Z"}]`

func TestShieldServesOnlyTheAttackRecordsOfTheOperator(t *testing.T) {
	h := shieldHarness(t, shieldCF, shieldZone)
	h.subscribe()
	h.protect(shieldCF)
	h.protect(shieldZone)
	if err := h.attacks(shieldTwoAttacks); err != nil {
		t.Fatal(err)
	}
	day := func(month, day int) int64 { return h.now.AddDate(0, month, day).Unix() }
	for want, input := range map[string]map[string]any{
		"flood today": nil,
		"flood":       {"StartTime": map[string]any{"FromInclusive": day(-2, 0), "ToExclusive": day(-1, 0)}},
		"today":       {"ResourceArns": []any{shieldZone}},
		"":            {"EndTime": map[string]any{"FromInclusive": day(0, -1)}}, // one ended earlier, one has not ended
	} {
		if got := h.attackIDs(input); got != want {
			t.Errorf("ListAttacks %v lists %q, want %q", input, got, want)
		}
	}
	first := h.shield("ListAttacks", map[string]any{"MaxResults": 1})
	vectors := shieldList(first, "AttackSummaries")[0].(map[string]any)["AttackVectors"]
	if fmt.Sprint(vectors) != "[map[VectorType:SYN_FLOOD] map[VectorType:UDP_TRAFFIC]]" {
		t.Errorf("summary vectors %v", vectors)
	}
	next := map[string]any{"MaxResults": 1, "NextToken": first.body["NextToken"]}
	if got := h.attackIDs(next); got != "today" {
		t.Errorf("second page %q", got)
	}
	detail := h.shield("DescribeAttack", map[string]any{"AttackId": "synthetic-flood"})
	expect(t, detail, 200, "")
	if attack := detail.body["Attack"].(map[string]any); fmt.Sprint(attack["Mitigations"]) != "[]" || !strings.Contains(detail.raw, "9007199254740993") || !strings.Contains(detail.raw, "192.0.2.2") {
		t.Errorf("detail %s", detail.raw)
	}
	expect(t, h.shield("DescribeAttack", map[string]any{"AttackId": "synthetic-other"}), 400, "AccessDeniedException")
	h.policy.calls = nil
	h.policy.deny["shield:DescribeAttack"] = true
	expect(t, h.shield("DescribeAttack", map[string]any{"AttackId": "synthetic-flood"}), 403, "AccessDeniedException")
	if want := "simulator-admin shield:DescribeAttack arn:aws:shield::000000000000:attack/synthetic-flood"; h.policy.calls[0] != want {
		t.Errorf("authorized %v, want %s", h.policy.calls, want)
	}
	// Today's record is outside the documented range, which ends at midnight UTC today.
	item := shieldList(h.shield("DescribeAttackStatistics", nil), "DataItems")[0].(map[string]any)
	if fmt.Sprint(item["AttackCount"]) != "1" || fmt.Sprint(item["AttackVolume"]) != "map[BitsPerSecond:map[Max:7000] PacketsPerSecond:map[Max:900]]" {
		t.Errorf("statistics %v", item)
	}

	// A refused set leaves the stored one unchanged.
	one := func(from, to string) string { return strings.Replace(shieldTwoAttacks, from, to, 1) }
	for name, c := range map[string]struct {
		text   string
		status int
	}{
		"unlabelled":     {one("synthetic-today", "a1b2"), 400},
		"unprotected":    {one(shieldZone, shieldCF2), 409},
		"same ID":        {one("synthetic-today", "synthetic-flood"), 409},
		"future start":   {one("2026-11-06T01", "2026-11-06T13"), 400},
		"end first":      {one("2026-10-01T01", "2026-09-01T01"), 400},
		"unknown vector": {one("UDP_TRAFFIC", "SLOW_READ"), 400},
		"unknown member": {one(`"AttackCounters"`, `"Counters"`), 400},
		"mitigated":      {one(`"AttackCounters":[`, `"Mitigations":[{"MitigationName":"m"}],"AttackCounters":[`), 400},
		"no list":        {"null", 400},
	} {
		var refused *ControlError
		if err := h.attacks(c.text); !errors.As(err, &refused) || refused.Status != c.status {
			t.Errorf("%s: %v, want a refusal with %d", name, err, c.status)
		}
	}
	if got := h.attackIDs(nil); got != "flood today" {
		t.Errorf("a refused set changed the records to %q", got)
	}
	if err := h.attacks("[]"); err != nil || h.attackIDs(nil) != "" {
		t.Errorf("an empty set must clear the records: %v", err)
	}
	expect(t, h.shield("ListAttacks", next), 400, "InvalidParameterException") // the list it continued is gone
}
