package aws

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"time"
)

// AWS WAF checks the rate of a rate-based rule about every 10 seconds. A slot is
// the time between two checks: a check sees the requests of the slots before it,
// and its result holds for the slot that it begins.
const (
	wafRateSlot      = 10 * time.Second
	wafRateWindow    = 300 // seconds, when a rule states none
	wafRateAddresses = 10000
)

var wafRateWindows = []int64{60, 120, wafRateWindow, 600}

// wafRateStatement checks a rate-based statement, gives it the default window
// and returns its capacity.
func wafRateStatement(rate *WAFRateBased) (int, error) {
	if rate.Limit < 10 || rate.Limit > 2_000_000_000 {
		return 0, wafInvalid("Limit must be 10–2000000000.")
	}
	if rate.EvaluationWindowSec == nil {
		window := int64(wafRateWindow)
		rate.EvaluationWindowSec = &window
	}
	if !slices.Contains(wafRateWindows, *rate.EvaluationWindowSec) {
		return 0, wafInvalid("EvaluationWindowSec must be 60, 120, 300 or 600.")
	}
	switch rate.AggregateKeyType {
	case "IP":
	case "CONSTANT":
		if rate.ScopeDownStatement == nil {
			return 0, wafInvalid("AggregateKeyType CONSTANT requires a ScopeDownStatement.")
		}
	default:
		return 0, wafInvalid("Only the AggregateKeyType IP and CONSTANT are supported.")
	}
	if rate.ScopeDownStatement == nil {
		return 2, nil
	}
	cost, err := wafStatement(*rate.ScopeDownStatement, 1)
	return cost + 2, err
}

// slots are the first and the last slot that the check of the present slot sees.
func (rate WAFRateBased) slots(present int64) (int64, int64) {
	return present - *rate.EvaluationWindowSec/int64(wafRateSlot/time.Second), present - 1
}

func (s *WAFStore) slot() int64 { return s.now().Unix() / int64(wafRateSlot/time.Second) }

// overRate counts a request for a rate-based rule and reports whether the rule
// applies to it. A request that the rule refuses counts too, so a client that
// goes on at the same rate stays refused.
func (s *WAFStore) overRate(ctx context.Context, region, acl, token, rule string, rate WAFRateBased, request WAFTraffic) (bool, error) {
	if rate.ScopeDownStatement != nil && !wafMatch(*rate.ScopeDownStatement, request) {
		return false, nil
	}
	key := ""
	if rate.AggregateKeyType == "IP" {
		if !request.Client.IsValid() {
			return false, nil
		}
		key = request.Client.Unmap().WithZone("").String()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	present := s.slot()
	// The web ACL can have changed or gone since it was read for this request, which
	// then counts for no rule of today, and is not judged by the counts of one.
	var requests int64
	err = tx.QueryRowContext(ctx, `INSERT INTO aws_wafv2_rates(region,acl_id,rule,address,slot,requests)
 SELECT region,id,?,?,?,1 FROM aws_wafv2_acls WHERE region=? AND id=? AND lock_token=?
  AND (EXISTS(SELECT 1 FROM aws_wafv2_rates WHERE region=? AND acl_id=? AND rule=? AND address=? AND slot=?)
   OR (SELECT count(*) FROM aws_wafv2_rates WHERE slot=? AND region=? AND acl_id=? AND rule=?)<?)
 ON CONFLICT(region,acl_id,rule,address,slot) DO UPDATE SET requests=requests+1 RETURNING requests`,
		rule, key, present, region, acl, token, region, acl, rule, key, present, present, region, acl, rule, wafRateAddresses).Scan(&requests)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if requests == 1 {
		oldest := present - wafRateWindows[len(wafRateWindows)-1]/int64(wafRateSlot/time.Second)
		if _, err = tx.ExecContext(ctx, "DELETE FROM aws_wafv2_rates WHERE slot<?", oldest); err != nil {
			return false, err
		}
	}
	first, last := rate.slots(present)
	var seen int64
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(sum(requests),0) FROM aws_wafv2_rates WHERE region=? AND acl_id=? AND rule=? AND address=? AND slot BETWEEN ? AND ? AND EXISTS(SELECT 1 FROM aws_wafv2_acls WHERE region=? AND id=? AND lock_token=?)",
		region, acl, rule, key, first, last, region, acl, token).Scan(&seen); err != nil {
		return false, err
	}
	return seen > rate.Limit, tx.Commit()
}

// wafResetRates forgets the counts of the rate-based rules that an update
// changes or removes.
func wafResetRates(ctx context.Context, tx *sql.Tx, region string, old, next WAFWebACL) error {
	for _, rule := range old.Rules {
		if rule.Statement.RateBasedStatement == nil || slices.ContainsFunc(next.Rules, func(r WAFRule) bool {
			return r.Name == rule.Name && reflect.DeepEqual(r.Statement, rule.Statement)
		}) {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM aws_wafv2_rates WHERE region=? AND acl_id=? AND rule=?", region, old.ID, rule.Name); err != nil {
			return err
		}
	}
	return nil
}

type wafManagedKeys struct {
	IPAddressVersion string   `json:"IPAddressVersion"`
	Addresses        []string `json:"Addresses"`
}

// managedKeys lists the addresses that a rate-based rule limits at present.
func (s *WAFStore) managedKeys(ctx context.Context, region, id, name, rule string) (map[string]wafManagedKeys, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	acl, _, err := wafRead(ctx, tx, region, id, name)
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(acl.Rules, func(r WAFRule) bool { return r.Name == rule && r.Statement.RateBasedStatement != nil })
	if at < 0 {
		return nil, ssmFailure{"WAFNonexistentItemException", "The Web ACL has no rate-based rule with this name."}
	}
	rate := *acl.Rules[at].Statement.RateBasedStatement
	if rate.AggregateKeyType != "IP" {
		return nil, ssmFailure{"WAFUnsupportedAggregateKeyTypeException", "Only a rule that aggregates on the IP address has managed keys."}
	}
	first, last := rate.slots(s.slot())
	rows, err := tx.QueryContext(ctx, "SELECT address FROM aws_wafv2_rates WHERE region=? AND acl_id=? AND rule=? AND slot BETWEEN ? AND ? GROUP BY address HAVING sum(requests)>? ORDER BY sum(requests) DESC,address LIMIT ?", region, id, rule, first, last, rate.Limit, wafRateAddresses)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	v4, v6 := wafManagedKeys{"IPV4", []string{}}, wafManagedKeys{"IPV6", []string{}}
	for rows.Next() {
		var text string
		if err = rows.Scan(&text); err != nil {
			return nil, err
		}
		address, err := netip.ParseAddr(text)
		if err != nil {
			return nil, err
		}
		keys := &v4
		if address.Is6() {
			keys = &v6
		}
		keys.Addresses = append(keys.Addresses, netip.PrefixFrom(address, address.BitLen()).String())
	}
	return map[string]wafManagedKeys{"ManagedKeysIPV4": v4, "ManagedKeysIPV6": v6}, rows.Err()
}
