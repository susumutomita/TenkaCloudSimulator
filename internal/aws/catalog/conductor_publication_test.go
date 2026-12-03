package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

func observedConductorFrame(t *testing.T, db *sql.DB) []string {
	t.Helper()
	state := groupCatalogFrame(t, db)
	rows, err := db.Query(`SELECT json_array('g',arn,plan,org,primary_account) FROM aws_conductor_groups
        UNION ALL SELECT json_array('account',group_arn,org,account,generation) FROM aws_conductor_accounts
        UNION ALL SELECT json_array('fee',arn,group_arn,account,generation,period,micros) FROM aws_conductor_charges
        UNION ALL SELECT json_array('pricing',plan,rule) FROM aws_conductor_plan_rules ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		state = append(state, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return state
}

func runConductorLastWriteChecks(t *testing.T, h *harness, plan, member string) {
	t.Helper()
	h.db.SetMaxOpenConns(1)
	drive := func(op, path, trigger string, input map[string]any) string {
		t.Helper()
		before := observedConductorFrame(t, h.db)
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		parent := mskDeferredDelivery{Context: context.Background(), request: ctx, gate: release}
		conn, err := h.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		hits := 0
		err = conn.Raw(func(raw any) error {
			return raw.(driver.Conn).Raw().CreateFunction("conductor_publication_checkpoint", 0, 0, func(r sqlite3.Context, _ ...sqlite3.Value) {
				hits++
				cancel()
				r.ResultNull()
			})
		})
		if err == nil {
			_, err = conn.ExecContext(t.Context(), "CREATE TEMP TRIGGER observe_conductor AFTER "+trigger+" BEGIN SELECT conductor_publication_checkpoint(); END")
		}
		closed := conn.Close()
		if err != nil || closed != nil {
			t.Fatal(err, closed)
		}
		token, _ := input["ClientToken"].(string)
		delete(input, "ClientToken")
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		request := func(ctx context.Context) *http.Request {
			req := httptest.NewRequestWithContext(ctx, "POST", path, bytes.NewReader(body))
			sign(req, "billingconductor", "us-east-1")
			if token != "" {
				req.Header.Set("X-Amzn-Client-Token", token)
			}
			return req
		}
		r := h.do(request(parent))
		close(release)
		cancel()
		if hits != 1 || ctx.Err() != context.Canceled || r.status < 400 {
			t.Fatalf("%s canceled last SQLite write: callback=%d response=%d %s", op, hits, r.status, r.raw)
		}
		if !slices.Equal(before, observedConductorFrame(t, h.db)) {
			t.Fatalf("%s published despite cancel", op)
		}
		if _, err := h.db.Exec("DROP TRIGGER observe_conductor"); err != nil {
			t.Fatal(err)
		}
		retry := h.do(request(t.Context()))
		expect(t, retry, 200, "")
		if slices.Equal(before, observedConductorFrame(t, h.db)) {
			t.Fatalf("%s retry did not publish", op)
		}
		t.Logf("%s: confirmed one physical last write, HTTP %d, owner resource, receipt, sequence, membership & fee unchanged; retry %d", op, r.status, retry.status)
		arn, _ := retry.body["Arn"].(string)
		return arn
	}
	watch := func(op string) string { return "INSERT ON aws_catalog_idempotency WHEN NEW.operation='" + op + "'" }
	whenRemoved := func(kind string) string {
		return "DELETE ON aws_catalog_resources WHEN OLD.service='billingconductor' AND OLD.kind='" + kind + "'"
	}
	g := drive("CreateBillingGroup", "/create-billing-group", watch("CreateBillingGroup"), map[string]any{
		"Name": "CheckpointGroup", "ClientToken": "group-checkpoint", "PrimaryAccountId": member, "ComputationPreference": map[string]any{"PricingPlanArn": plan}, "AccountGrouping": map[string]any{"LinkedAccountIds": []string{member}},
	})
	if !strings.Contains(g, ":billinggroup/") {
		t.Fatal(g)
	}
	start, end := conductorMonthBounds(h.now)
	fee := drive("CreateCustomLineItem", "/create-custom-line-item", watch("CreateCustomLineItem"), map[string]any{
		"Name": "CheckpointFee", "Description": "Signed flat fee", "ClientToken": "line-checkpoint", "AccountId": member, "BillingGroupArn": g,
		"ChargeDetails":      map[string]any{"Type": "FEE", "Flat": map[string]any{"ChargeValue": 1.25}},
		"BillingPeriodRange": map[string]any{"InclusiveStartBillingPeriod": start.Format("2006-01"), "ExclusiveEndBillingPeriod": end.Format("2006-01")},
	})
	if !strings.Contains(fee, ":customlineitem/") {
		t.Fatal(fee)
	}
	drive("DeleteCustomLineItem", "/delete-custom-line-item", whenRemoved("customLineItem"), map[string]any{"Arn": fee})
	drive("DeleteBillingGroup", "/delete-billing-group", whenRemoved("billingGroup"), map[string]any{"Arn": g})
}

func checkConductorDurableWrites(t *testing.T, h *harness, plan, member string) {
	send := func(op, token string, input map[string]any) reply {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		method := http.MethodPost
		switch op {
		case "/associate-pricing-rules", "/disassociate-pricing-rules", "/update-pricing-rule":
			method = http.MethodPut
		}
		req := httptest.NewRequest(method, op, bytes.NewReader(body))
		sign(req, "billingconductor", "us-east-1")
		if token != "" {
			req.Header.Set("X-Amzn-Client-Token", token)
		}
		return h.do(req)
	}
	fault := func(sql, op, token string, input map[string]any) {
		t.Helper()
		before := observedConductorFrame(t, h.db)
		if _, err := h.db.Exec("CREATE TRIGGER undo_conductor " + sql); err != nil {
			t.Fatal(err)
		}
		response := send(op, token, input)
		if _, err := h.db.Exec("DROP TRIGGER undo_conductor"); err != nil {
			t.Fatal(err)
		}
		expect(t, response, 500, "")
		if !slices.Equal(before, observedConductorFrame(t, h.db)) {
			t.Fatalf("%s published a partial mutation", op)
		}
	}
	ok := func(op, token string, input map[string]any) string {
		t.Helper()
		r := send(op, token, input)
		expect(t, r, 200, "")
		return str(r.body["Arn"])
	}
	receipt := func(op, undo string) string {
		return "AFTER INSERT ON aws_catalog_idempotency WHEN NEW.operation='" + op + "' BEGIN " + undo + "; END"
	}
	group := map[string]any{"Name": "DurableGroup", "PrimaryAccountId": member, "ComputationPreference": map[string]any{"PricingPlanArn": plan}, "AccountGrouping": map[string]any{"LinkedAccountIds": []string{member}}}
	for _, undo := range []string{"DELETE FROM aws_conductor_accounts WHERE group_arn=NEW.arn", "UPDATE aws_conductor_accounts SET generation='different' WHERE group_arn=NEW.arn", "UPDATE aws_conductor_groups SET primary_account='wrong' WHERE arn=NEW.arn", "DELETE FROM aws_catalog_idempotency WHERE token=NEW.token", "UPDATE aws_catalog_resources SET name='wrong' WHERE arn=NEW.arn"} {
		fault(receipt("CreateBillingGroup", undo), "/create-billing-group", "same-enrollment", group)
	}
	groupARN := ok("/create-billing-group", "same-enrollment", group)
	start, end := conductorMonthBounds(h.now)
	fee := map[string]any{"Name": "DurableFee", "Description": "Flat fee", "BillingGroupArn": groupARN, "AccountId": member, "BillingPeriodRange": map[string]any{"InclusiveStartBillingPeriod": start.Format("2006-01"), "ExclusiveEndBillingPeriod": end.Format("2006-01")}, "ChargeDetails": map[string]any{"Type": "FEE", "Flat": map[string]any{"ChargeValue": 1.25}}}
	for _, undo := range []string{"DELETE FROM aws_conductor_charges WHERE arn=NEW.arn", "UPDATE aws_conductor_charges SET micros=500000 WHERE arn=NEW.arn", "UPDATE aws_conductor_charges SET generation='different' WHERE arn=NEW.arn", "DELETE FROM aws_conductor_accounts WHERE group_arn=(SELECT group_arn FROM aws_conductor_charges WHERE arn=NEW.arn)"} {
		fault(receipt("CreateCustomLineItem", undo), "/create-custom-line-item", "same-fee", fee)
	}
	feeARN := ok("/create-custom-line-item", "same-fee", fee)
	revive := "AFTER DELETE ON aws_catalog_resources WHEN OLD.arn='"
	restore := "' BEGIN INSERT INTO aws_catalog_resources VALUES(OLD.service,OLD.region,OLD.kind,OLD.parent,OLD.id,OLD.name,OLD.arn,OLD.document,OLD.tags,OLD.seq,OLD.generation); END"
	fault(revive+feeARN+restore, "/delete-custom-line-item", "", map[string]any{"Arn": feeARN})
	ok("/delete-custom-line-item", "", map[string]any{"Arn": feeARN})
	fault(revive+groupARN+restore, "/delete-billing-group", "", map[string]any{"Arn": groupARN})
	ok("/delete-billing-group", "", map[string]any{"Arn": groupARN})

	ruleARN := ok("/create-pricing-rule", "durable-rule", map[string]any{"Name": "DurableMarkup", "Scope": "GLOBAL", "Type": "MARKUP", "ModifierPercentage": 25})
	edge := map[string]any{"Arn": plan, "PricingRuleArns": []string{ruleARN}}
	for _, undo := range []string{"DELETE FROM aws_conductor_plan_rules WHERE plan=NEW.plan AND rule=NEW.rule", "UPDATE aws_catalog_resources SET tags='{\"changed\":\"peer\"}' WHERE arn=NEW.rule"} {
		fault("AFTER INSERT ON aws_conductor_plan_rules BEGIN "+undo+"; END", "/associate-pricing-rules", "", edge)
	}
	ok("/associate-pricing-rules", "", edge)
	fault("AFTER DELETE ON aws_conductor_plan_rules BEGIN INSERT INTO aws_conductor_plan_rules VALUES(OLD.plan,OLD.rule); END", "/disassociate-pricing-rules", "", edge)
	ok("/disassociate-pricing-rules", "", edge)
	ruleChange := map[string]any{"Arn": ruleARN, "Description": "Changed description"}
	fault("AFTER UPDATE OF document ON aws_catalog_resources WHEN NEW.arn='"+ruleARN+"' BEGIN UPDATE aws_catalog_resources SET document=OLD.document WHERE arn=NEW.arn; END", "/update-pricing-rule", "", ruleChange)
	ok("/update-pricing-rule", "", ruleChange)
	fault(revive+ruleARN+restore, "/delete-pricing-rule", "", map[string]any{"Arn": ruleARN})
	ok("/delete-pricing-rule", "", map[string]any{"Arn": ruleARN})
}
