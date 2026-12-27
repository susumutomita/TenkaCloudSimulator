package catalog

import (
	"testing"
	"time"
)

// The SDK exercise covers acceptance, cancellation, retries and isolation.
// Advance the engine clock here to check both boundaries without a week-long wait.
func TestMarketplaceTrialDeadlines(t *testing.T) {
	h := newHarness(t, marketplaceCatalog, marketplaceAgreements, marketplaceEntitlements)
	product := h.mpcProduct("Short trial")
	detail := h.mpc("DescribeEntity", map[string]any{"EntityId": product})
	expect(t, detail, 200, "")
	description := detail.body["DetailsDocument"].(map[string]any)["Description"].(map[string]any)
	code := str(description["ProductCode"])
	create := func(token string) reply {
		return h.json1(mpaModel, "CreateAgreementRequest", map[string]any{"clientToken": token, "intent": "NEW", "agreementProposalIdentifier": "ap-" + code, "requestedTerms": []any{map[string]any{"id": "trial"}}})
	}
	first := create("first")
	expect(t, first, 200, "")
	old := map[string]any{"agreementRequestId": first.body["agreementRequestId"]}
	h.now = h.now.Add(24*time.Hour - time.Millisecond)
	expect(t, h.json1(mpaModel, "GetAgreementRequest", old), 200, "")
	expect(t, create("second"), 409, "ConflictException")
	h.now = h.now.Add(time.Millisecond)
	expect(t, h.json1(mpaModel, "AcceptAgreementRequest", old), 404, "ResourceNotFoundException")
	next := create("second")
	expect(t, next, 200, "")
	if h.mpcCount("aws_mp_trials") != 1 || first.body["agreementRequestId"] == next.body["agreementRequestId"] {
		t.Fatal("expired request was not replaced")
	}
	accepted := h.json1(mpaModel, "AcceptAgreementRequest", map[string]any{"agreementRequestId": next.body["agreementRequestId"]})
	expect(t, accepted, 200, "")
	id := map[string]any{"agreementId": accepted.body["agreementId"]}
	check := func(status, access string, count int) {
		t.Helper()
		agreement := h.json1(mpaModel, "DescribeAgreement", id)
		buyer := h.json1(mpaModel, "GetAgreementEntitlements", id)
		seller := h.json1(mpeModel, "GetEntitlements", map[string]any{"ProductCode": code})
		for _, r := range []reply{agreement, buyer, seller} {
			expect(t, r, 200, "")
		}
		if agreement.body["status"] != status || buyer.body["agreementEntitlements"].([]any)[0].(map[string]any)["status"] != access || len(seller.body["Entitlements"].([]any)) != count {
			t.Fatalf("inconsistent access at %v: %v %v %v", h.now, agreement.body, buyer.body, seller.body)
		}
	}
	h.now = h.now.Add(7*24*time.Hour - time.Millisecond)
	check("ACTIVE", "PROVISIONED", 1)
	h.now = h.now.Add(time.Millisecond)
	check("EXPIRED", "DEPROVISIONED", 0)
	expect(t, h.json1(mpaModel, "CancelAgreement", id), 409, "ConflictException")
	expect(t, create("another"), 409, "ConflictException")
	expect(t, create("second"), 200, "")
}
