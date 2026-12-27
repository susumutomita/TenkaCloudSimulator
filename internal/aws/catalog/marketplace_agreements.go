package catalog

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// A team plays both sides of a local trial. The seller owns the Catalog
// draft. No other account, offer, payment or license service is contacted.
const (
	mpaModel    = "marketplace-agreement"
	mpeModel    = "marketplace-entitlement"
	mpaBuyer    = "111122223333"
	mpaCustomer = "local-" + mpaBuyer
	mpaDraftTTL = 24 * time.Hour
	mpaTrialTTL = 7 * 24 * time.Hour
)

var marketplaceAgreements = &Service{
	Model: mpaModel, Title: "AWS Marketplace Agreement Service", IAMPrefix: "aws-marketplace", Issues: []int{217},
	Ops: []Op{
		{Name: "CreateAgreementRequest", Kind: Native, Handle: mpaDispatch},
		{Name: "GetAgreementRequest", Kind: Native, Handle: mpaDispatch},
		{Name: "GetAgreementRequestTerms", Kind: Native, Handle: mpaDispatch},
		{Name: "AcceptAgreementRequest", Kind: Native, Handle: mpaDispatch},
		{Name: "DescribeAgreement", Kind: Native, Handle: mpaDispatch},
		{Name: "GetAgreementTerms", Kind: Native, Handle: mpaDispatch},
		{Name: "SearchAgreements", Kind: Native, Handle: mpaDispatch},
		{Name: "GetAgreementEntitlements", Kind: Native, Handle: mpaDispatch},
		{Name: "CancelAgreement", Kind: Native, Handle: mpaDispatch},
	},
	Bounds: []string{
		"Local us-east-1 trial only. For a settled Catalog SaaSProduct draft, use NEW, ap- followed by its ProductCode and one requested term with id trial. A draft request lasts 24 hours. Accept once per product for one user for seven days. Cancellation and expiry end access and retain the agreement. Search supports EndTime order and Status, ResourceType, ResourceIdentifier, PartyType, AcceptorAccountId and OfferId filters.",
		"One test buyer (111122223333) per team. No publication, paid terms, orders, approvals, registration tokens, license delivery, renewal, metering or real purchase.",
	},
}

var marketplaceEntitlements = &Service{
	Model: mpeModel, Title: "AWS Marketplace Entitlement Service", IAMPrefix: "aws-marketplace", Issues: []int{217},
	Ops: []Op{{Name: "GetEntitlements", Kind: Native, Handle: mpaDispatch}},
	Bounds: []string{
		"Only us-east-1. A seller can read the one users entitlement for an active local Marketplace trial by ProductCode. Filter by DIMENSION and either CUSTOMER_IDENTIFIER or CUSTOMER_AWS_ACCOUNT_ID. No licenses, billing or provisioning outside the simulator.",
	},
}

// Each non-deletable product holds at most one record. Both views of access
// derive from this row, including at expiry, so no job or second write can
// leave the seller granting access after the agreement has ended.
// Index valid documents only. A damaged draft must not prevent startup or
// make unrelated products unavailable. Catalog still reports the damaged row.
const marketplaceAgreementSchema = `
CREATE UNIQUE INDEX IF NOT EXISTS aws_mpc_product_code
 ON aws_mpc_entities(region, json_extract(details,'$.Description.ProductCode')) WHERE json_valid(details);
CREATE TABLE IF NOT EXISTS aws_mp_trials(
 product TEXT PRIMARY KEY NOT NULL REFERENCES aws_mpc_entities(id),
 code TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL UNIQUE, token TEXT UNIQUE,
 created_ms INTEGER NOT NULL,
 agreement_id TEXT UNIQUE, accepted_ms INTEGER, cancelled_ms INTEGER,
 CHECK((agreement_id IS NULL) = (accepted_ms IS NULL)),
 CHECK(cancelled_ms IS NULL OR accepted_ms IS NOT NULL));`

type mpaTrial struct {
	seq                                   int64
	product, code, requestID, agreementID string
	created                               int64
	accepted, cancelled                   sql.NullInt64
}

const mpaTrials = `SELECT e.seq, t.product, t.code, t.request_id, t.created_ms,
 coalesce(t.agreement_id,''), t.accepted_ms, t.cancelled_ms
 FROM aws_mp_trials t JOIN aws_mpc_entities e ON e.id=t.product WHERE e.region=?`

func (a *mpaTrial) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&a.seq, &a.product, &a.code, &a.requestID, &a.created, &a.agreementID, &a.accepted, &a.cancelled)
}

func (a mpaTrial) end() int64 {
	if a.cancelled.Valid {
		return a.cancelled.Int64
	}
	return a.accepted.Int64 + mpaTrialTTL.Milliseconds()
}

func (a mpaTrial) status(now int64) string {
	switch {
	case !a.accepted.Valid:
		return "DRAFT"
	case a.cancelled.Valid:
		return "CANCELLED"
	case now >= a.end():
		return "EXPIRED"
	default:
		return "ACTIVE"
	}
}

func mpaDispatch(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if q.region != mpcRegion {
		return nil, invalid("Marketplace trials are available in us-east-1.")
	}
	if q.op.Name == "SearchAgreements" {
		return q.marketplaceAnswer(q.mpaSearch())
	}
	if q.input["nextToken"] != nil || q.input["NextToken"] != nil {
		return nil, invalid("There is no additional page of trial terms or entitlements.")
	}
	switch q.op.Name {
	case "GetEntitlements":
		return q.marketplaceAnswer(q.mpaEntitlements())
	case "CreateAgreementRequest", "AcceptAgreementRequest", "CancelAgreement":
		var out map[string]any
		err := q.commit(func(tx *sql.Tx) error {
			now := q.now().UnixMilli()
			var err error
			if q.op.Name == "CreateAgreementRequest" {
				out, err = q.mpaCreate(tx, now)
			} else {
				out, err = q.mpaChange(tx, now)
			}
			return err
		})
		return q.marketplaceAnswer(out, err)
	default:
		return q.marketplaceAnswer(q.mpaRead())
	}
}

func mpaConflict(message string) error {
	return &fault{kind: "conflict", code: "ConflictException", message: message}
}

func (q *request) mpaCreate(tx *sql.Tx, now int64) (map[string]any, error) {
	terms, _ := q.input["requestedTerms"].([]any)
	if q.input["intent"] != "NEW" || q.input["sourceAgreementIdentifier"] != nil ||
		q.input["taxConfiguration"] != nil || q.input["acceptorContact"] != nil ||
		len(terms) != 1 || len(terms[0].(map[string]any)) != 1 || terms[0].(map[string]any)["id"] != "trial" {
		return nil, invalid("Specify NEW and only the trial term id, without configuration, contacts or tax details.")
	}
	code, ok := strings.CutPrefix(dataText(q.input["agreementProposalIdentifier"]), "ap-")
	if !ok {
		return nil, invalid("A trial requires ap- followed by the draft product code.")
	}
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_mp_trials WHERE agreement_id IS NULL AND created_ms<=?", now-mpaDraftTTL.Milliseconds()); err != nil {
		return nil, err
	}
	var a mpaTrial
	if token := q.input["clientToken"]; token != nil {
		err := a.scan(tx.QueryRowContext(q.ctx, mpaTrials+" AND t.token=?", q.region, token))
		if err == nil {
			if a.code != code {
				return nil, mpaConflict("The clientToken already identifies a different proposal.")
			}
			return a.createdRequest(), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	var used bool
	err := tx.QueryRowContext(q.ctx, `SELECT id, EXISTS(SELECT 1 FROM aws_mp_trials WHERE product=e.id)
        FROM aws_mpc_entities e WHERE region=? AND type=? AND json_valid(details)
        AND json_extract(details,'$.Description.ProductCode')=?
        AND json_extract(details,'$.Description.Visibility')='Draft'`, q.region, mpcType, code).Scan(&a.product, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &fault{kind: "notfound", message: "The local trial proposal does not exist."}
	}
	if err != nil {
		return nil, err
	}
	if used {
		return nil, mpaConflict("This product already has a draft request or a used trial.")
	}
	a.requestID, a.created = "ar-"+mpcRandom(24), now
	_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_mp_trials(product,code,request_id,token,created_ms) VALUES(?,?,?,?,?)`, a.product, code, a.requestID, q.input["clientToken"], now)
	return a.createdRequest(), err
}

func (a mpaTrial) createdRequest() map[string]any {
	return map[string]any{"agreementRequestId": a.requestID, "agreementType": "PurchaseAgreement", "status": "DRAFT", "createdAt": time.UnixMilli(a.created), "approvalRequirement": "NOT_REQUIRED",
		"chargeSummary": map[string]any{"currencyCode": "USD", "newAgreementValue": "0.00", "newAgreementValueAfterTax": "0.00"}}
}

func (q *request) mpaFind(db mpcQuerier, now int64) (mpaTrial, error) {
	var a mpaTrial
	query, id := " AND t.agreement_id=?", q.input["agreementId"]
	if req := q.input["agreementRequestId"]; req != nil {
		query, id = " AND t.request_id=?", req
	}
	err := a.scan(db.QueryRowContext(q.ctx, mpaTrials+query, q.region, id))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !a.accepted.Valid && now >= a.created+mpaDraftTTL.Milliseconds()) {
		return a, &fault{kind: "notfound", message: "The trial request or agreement does not exist."}
	}
	return a, err
}

func (q *request) mpaChange(tx *sql.Tx, now int64) (map[string]any, error) {
	if q.input["purchaseOrders"] != nil {
		return nil, invalid("Local trials do not accept purchase orders.")
	}
	a, err := q.mpaFind(tx, now)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "AcceptAgreementRequest" {
		if a.accepted.Valid {
			return nil, mpaConflict("The trial request was already accepted.")
		}
		id := "ag-" + mpcRandom(24)
		err = exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_mp_trials SET agreement_id=?,accepted_ms=? WHERE request_id=? AND agreement_id IS NULL", id, now, a.requestID))
		return map[string]any{"agreementId": id}, err
	}
	if a.status(now) != "ACTIVE" {
		return nil, mpaConflict("Only an active trial can be cancelled.")
	}
	err = exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_mp_trials SET cancelled_ms=? WHERE agreement_id=? AND cancelled_ms IS NULL", now, a.agreementID))
	return map[string]any{}, err
}

func (a mpaTrial) resource() map[string]any { return map[string]any{"id": a.product, "type": mpcType} }
func (a mpaTrial) proposal() map[string]any {
	return map[string]any{"resources": []any{a.resource()}, "offerId": "offer-" + a.code}
}

func (a mpaTrial) agreement(seller string, now int64) map[string]any {
	start, end := time.UnixMilli(a.accepted.Int64), time.UnixMilli(a.end())
	updated := start
	if a.status(now) != "ACTIVE" {
		updated = end
	}
	return map[string]any{
		"agreementId": a.agreementID, "agreementType": "PurchaseAgreement", "status": a.status(now),
		"startTime": start, "acceptanceTime": start, "endTime": end, "lastUpdateTime": updated,
		"freeTrialEndTime": end, "freeTrialSummary": map[string]any{"trialEndTime": end},
		"acceptor": map[string]any{"accountId": mpaBuyer}, "proposer": map[string]any{"accountId": seller},
		"proposalSummary": a.proposal(), "estimatedCharges": map[string]any{"currencyCode": "USD", "agreementValue": "0.00"},
	}
}

func (q *request) mpaRead() (map[string]any, error) {
	now := q.now().UnixMilli()
	a, err := q.mpaFind(q.e.store.db, now)
	if err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetAgreementRequest":
		out := a.createdRequest()
		out["intent"] = "NEW"
		out["proposer"] = map[string]any{"accountId": q.e.cfg.Account}
		out["proposalSummary"] = a.proposal()
		if a.accepted.Valid {
			out["status"], out["agreementId"] = "ACCEPTED", a.agreementID
		}
		return out, nil
	case "GetAgreementRequestTerms", "GetAgreementTerms":
		member := "terms"
		if q.op.Name == "GetAgreementTerms" {
			member = "acceptedTerms"
		}
		trial := map[string]any{"type": "FreeTrialPricingTerm", "id": "trial", "duration": "P7D",
			"grants": []any{map[string]any{"dimensionKey": "users", "maxQuantity": 1}}}
		return map[string]any{member: []any{map[string]any{"freeTrialPricingTerm": trial}}}, nil
	case "GetAgreementEntitlements":
		status := "DEPROVISIONED"
		if a.status(now) == "ACTIVE" {
			status = "PROVISIONED"
		}
		return map[string]any{"agreementEntitlements": []any{map[string]any{"resource": a.resource(), "status": status}}}, nil
	case "DescribeAgreement":
		return a.agreement(q.e.cfg.Account, now), nil
	}
	return nil, invalid("Unsupported trial operation.")
}

func (q *request) mpaEntitlements() (map[string]any, error) {
	filters, _ := q.input["Filter"].(map[string]any)
	if filters["CUSTOMER_IDENTIFIER"] != nil && filters["CUSTOMER_AWS_ACCOUNT_ID"] != nil {
		return nil, invalid("Specify a single customer identifier type.")
	}
	matches := true
	for k, v := range filters {
		want := map[string]string{"DIMENSION": "users", "CUSTOMER_AWS_ACCOUNT_ID": mpaBuyer, "CUSTOMER_IDENTIFIER": mpaCustomer}[k]
		if want == "" {
			return nil, invalid("This trial does not have a license ARN.")
		}
		matches = matches && slices.Contains(v.([]any), any(want))
	}
	out := map[string]any{"Entitlements": []any{}}
	var a mpaTrial
	err := a.scan(q.e.store.db.QueryRowContext(q.ctx, mpaTrials+" AND t.code=?", q.region, q.input["ProductCode"]))
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	if matches && a.status(q.now().UnixMilli()) == "ACTIVE" {
		out["Entitlements"] = []any{map[string]any{"ProductCode": a.code, "CustomerIdentifier": mpaCustomer, "CustomerAWSAccountId": mpaBuyer,
			"Dimension": "users", "Value": map[string]any{"IntegerValue": 1}, "ExpirationDate": time.UnixMilli(a.end())}}
	}
	return out, nil
}

func (q *request) mpaSearch() (map[string]any, error) {
	if c := q.input["catalog"]; c != nil && c != mpcCatalog {
		return nil, invalid("Specify AWSMarketplace.")
	}
	order, _ := q.input["sort"].(map[string]any)
	if key := order["sortBy"]; key != nil && key != "EndTime" {
		return nil, invalid("Local trial agreements support EndTime order.")
	}
	filters, _ := q.input["filters"].([]any)
	criteria := map[string][]any{}
	for _, raw := range filters {
		filter := raw.(map[string]any)
		name := dataText(filter["name"])
		values, _ := filter["values"].([]any)
		if len(values) == 0 || criteria[name] != nil {
			return nil, invalid("Use one filter with values for each name.")
		}
		switch name {
		case "Status", "ResourceIdentifier", "ResourceType", "AcceptorAccountId", "OfferId":
		case "PartyType":
			if len(values) != 1 || (values[0] != "Proposer" && values[0] != "Acceptor") {
				return nil, invalid("Specify Proposer or Acceptor.")
			}
			// The local team plays both parties to every trial.
		default:
			return nil, invalid("Unsupported agreement filter.")
		}
		criteria[name] = values
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, mpaTrials+" AND t.agreement_id IS NOT NULL", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := q.now().UnixMilli()
	var agreements []mpaTrial
	for rows.Next() {
		var a mpaTrial
		if err := a.scan(rows); err != nil {
			return nil, err
		}
		matches := true
		for key, values := range criteria {
			if key == "PartyType" {
				continue
			}
			value := map[string]string{"Status": a.status(now), "ResourceIdentifier": a.product, "ResourceType": mpcType, "AcceptorAccountId": mpaBuyer, "OfferId": "offer-" + a.code}[key]
			if !slices.Contains(values, any(value)) {
				matches = false
				break
			}
		}
		if matches {
			agreements = append(agreements, a)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if q.input["maxResults"] == nil {
		q.input["maxResults"] = int64(50)
	}
	// Catalog products are never deleted. Their sequence breaks ties when
	// multiple agreements end within the same millisecond.
	return agentPage(q, "agreementViewSummaries", agreements, func(a mpaTrial) int64 { return a.end()*(mpcMaxEntities+1) + a.seq },
		order["sortOrder"] == "DESCENDING", func(a mpaTrial) any { return a.agreement(q.e.cfg.Account, now) })
}
