package catalog

import (
	"database/sql"
	"errors"
	"sort"
)

type dzRequest struct {
	ID, Domain, Listing, Owner, Subscriber, Reason, Status, Comment, Reviewer, CreatedBy, UpdatedBy string
	ListingRevision, CreatedMS, UpdatedMS, Seq                                                      int64
}

const dzRequestColumns = "id, domain, listing, listing_revision, owner, subscriber, reason, status, comment, reviewer, created_ms, created_by, updated_ms, updated_by, seq"

func scanRequest(s scanner) (dzRequest, error) {
	var r dzRequest
	err := s.Scan(&r.ID, &r.Domain, &r.Listing, &r.ListingRevision, &r.Owner, &r.Subscriber, &r.Reason, &r.Status, &r.Comment, &r.Reviewer, &r.CreatedMS, &r.CreatedBy, &r.UpdatedMS, &r.UpdatedBy, &r.Seq)
	return r, err
}

type dzSubscription struct {
	ID, Domain, Request, Listing, Subscriber, Status, CreatedBy, UpdatedBy string
	CreatedMS, UpdatedMS, Seq                                              int64
}

const dzSubscriptionColumns = "id, domain, request, listing, subscriber, status, created_ms, created_by, updated_ms, updated_by, seq"

func scanSubscription(s scanner) (dzSubscription, error) {
	var r dzSubscription
	err := s.Scan(&r.ID, &r.Domain, &r.Request, &r.Listing, &r.Subscriber, &r.Status, &r.CreatedMS, &r.CreatedBy, &r.UpdatedMS, &r.UpdatedBy, &r.Seq)
	return r, err
}

func (q *request) dzRequestRow(db querier, domain row, id string) (dzRequest, error) {
	r, err := scanRequest(db.QueryRow("SELECT "+dzRequestColumns+" FROM aws_datazone_requests WHERE id=? AND domain=?", id, domain.ARN))
	if errors.Is(err, sql.ErrNoRows) {
		return r, q.dzMissing("Subscription request %s does not exist in domain %s.", id, domain.ID)
	}
	return r, err
}

func (q *request) dzSubscriptionRow(db querier, domain row, id string) (dzSubscription, error) {
	s, err := scanSubscription(db.QueryRow("SELECT "+dzSubscriptionColumns+" FROM aws_datazone_subscriptions WHERE id=? AND domain=?", id, domain.ARN))
	if errors.Is(err, sql.ErrNoRows) {
		return s, q.dzMissing("Subscription %s does not exist in domain %s.", id, domain.ID)
	}
	return s, err
}

// dzParties loads the publishing and subscribing projects of a request.
func (q *request) dzParties(db querier, r dzRequest) (owner, subscriber row, err error) {
	if owner, err = q.dzProjectByARN(db, r.Owner); err != nil {
		return
	}
	subscriber, err = q.dzProjectByARN(db, r.Subscriber)
	return
}

// dzParty refuses a caller that owns neither project of a request.
func (q *request) dzParty(owner, subscriber row) error {
	if q.dzOwns(owner) || q.dzOwns(subscriber) {
		return nil
	}
	return dzDenied("Only members of the publishing or the subscribing project can read this record.")
}

// dzListingView is the subscribed listing as it was requested.
func (q *request) dzListingView(db querier, domain row, listing string, revision int64, owner row) (map[string]any, error) {
	l, err := q.dzListingRow(db, domain, listing)
	if err != nil {
		return nil, err
	}
	s, err := q.dzSnapshot(db, l, revision)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": l.ID, "revision": dzRevision(revision), "name": s.Name, "description": s.Description,
		"ownerProjectId": owner.ID, "ownerProjectName": owner.Name,
		"item": map[string]any{"assetListing": map[string]any{"entityId": s.AssetID, "entityRevision": dzRevision(s.AssetRevision), "entityType": s.Type}}}, nil
}

func dzPrincipalView(project row) map[string]any {
	return map[string]any{"project": map[string]any{"id": project.ID, "name": project.Name}}
}

func (q *request) dzRequestView(db querier, domain row, r dzRequest) (map[string]any, error) {
	owner, subscriber, err := q.dzParties(db, r)
	if err != nil {
		return nil, err
	}
	listing, err := q.dzListingView(db, domain, r.Listing, r.ListingRevision, owner)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"id": r.ID, "domainId": domain.ID, "status": r.Status, "requestReason": r.Reason,
		"createdAt": dzTime(r.CreatedMS), "createdBy": r.CreatedBy, "updatedAt": dzTime(r.UpdatedMS), "updatedBy": r.UpdatedBy,
		"subscribedListings": []any{listing}, "subscribedPrincipals": []any{dzPrincipalView(subscriber)}}
	if r.Comment != "" {
		out["decisionComment"] = r.Comment
	}
	if r.Reviewer != "" {
		out["reviewerId"] = r.Reviewer
	}
	return out, nil
}

func (q *request) dzSubscriptionView(db querier, domain row, s dzSubscription) (map[string]any, error) {
	r, err := q.dzRequestRow(db, domain, s.Request)
	if err != nil {
		return nil, err
	}
	owner, subscriber, err := q.dzParties(db, r)
	if err != nil {
		return nil, err
	}
	listing, err := q.dzListingView(db, domain, r.Listing, r.ListingRevision, owner)
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": s.ID, "domainId": domain.ID, "status": s.Status, "subscriptionRequestId": s.Request,
		"createdAt": dzTime(s.CreatedMS), "createdBy": s.CreatedBy, "updatedAt": dzTime(s.UpdatedMS), "updatedBy": s.UpdatedBy,
		"subscribedListing": listing, "subscribedPrincipal": dzPrincipalView(subscriber)}, nil
}

// dzApprove records the subscription an accepted request creates. A pending
// request never coexists with an approved subscription of the same project
// and listing (CreateSubscriptionRequest refuses it); the partial unique index
// keeps it so.
func (q *request) dzApprove(tx *sql.Tx, r dzRequest) error {
	id, err := dzNewID()
	if err != nil {
		return err
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	now := q.now().UnixMilli()
	return exactlyOne(tx.Exec("INSERT INTO aws_datazone_subscriptions VALUES(?,?,?,?,?,?,?,?,?,?,?)", id, r.Domain, r.ID, r.Listing, r.Subscriber, dzSubscriptionApproved, now, q.principal, now, q.principal, seq))
}

func dzCreateSubscriptionRequest(q *request) (map[string]any, error) {
	if err := q.dzRefuse("assetPermissions", "assetScopes", "metadataForms"); err != nil {
		return nil, err
	}
	reason := q.dzString("requestReason")
	if err := dzText("requestReason", reason); err != nil {
		return nil, err
	}
	if err := dzText("clientToken", q.dzString("clientToken")); err != nil {
		return nil, err
	}
	listings, _ := q.input["subscribedListings"].([]any)
	principals, _ := q.input["subscribedPrincipals"].([]any)
	listingInput, _ := listings[0].(map[string]any)
	principal, _ := principals[0].(map[string]any)
	projectInput, _ := principal["project"].(map[string]any)
	if len(principal) != 1 || projectInput == nil {
		return nil, dzInvalid("Only a project can subscribe in the simulator; users and groups are not supported.")
	}
	subscriberID, _ := projectInput["identifier"].(string)
	listingID, _ := listingInput["identifier"].(string)
	if subscriberID == "" || listingID == "" {
		return nil, dzInvalid("The subscribed listing and project identifiers are required.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		subscriber, err := q.dzProjectRow(tx, domain, subscriberID)
		if err != nil {
			return err
		}
		if err := q.dzRequireOwner(subscriber); err != nil {
			return err
		}
		l, err := q.dzListingRow(tx, domain, listingID)
		if err != nil {
			return err
		}
		if result, replay, err := q.dzToken(tx, domain); err != nil {
			return err
		} else if replay {
			r, err := q.dzRequestRow(tx, domain, result)
			if err != nil {
				return dzConflict("The subscription request created with this clientToken no longer exists.")
			}
			out, err = q.dzRequestView(tx, domain, r)
			return err
		}
		if l.Status != "ACTIVE" {
			return dzConflict("Listing %s is not published.", l.ID)
		}
		var ownerARN string
		if err := tx.QueryRow("SELECT project FROM aws_datazone_assets WHERE id=?", l.Asset).Scan(&ownerARN); err != nil {
			return err
		}
		owner, err := q.dzProjectByARN(tx, ownerARN)
		if err != nil {
			return err
		}
		if owner.ARN == subscriber.ARN {
			return dzInvalid("A project cannot subscribe to its own listing.")
		}
		pending, err := dzCount(tx, "aws_datazone_requests", "listing=? AND subscriber=? AND status='PENDING'", l.ID, subscriber.ARN)
		if err != nil {
			return err
		}
		if pending > 0 {
			return dzConflict("Project %s already has a pending request for listing %s.", subscriber.ID, l.ID)
		}
		live, err := dzCount(tx, "aws_datazone_subscriptions", "listing=? AND subscriber=? AND status=?", l.ID, subscriber.ARN, dzSubscriptionApproved)
		if err != nil {
			return err
		}
		if live > 0 {
			return dzConflict("Project %s already has an approved subscription to listing %s.", subscriber.ID, l.ID)
		}
		n, err := dzCount(tx, "aws_datazone_requests", "domain=?", domain.ARN)
		if err != nil {
			return err
		}
		if n >= dzMaxRequests {
			return dzQuota("A domain keeps at most %d subscription requests in the simulator.", dzMaxRequests)
		}
		id, err := dzNewID()
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		r := dzRequest{ID: id, Domain: domain.ARN, Listing: l.ID, ListingRevision: l.Revision, Owner: owner.ARN, Subscriber: subscriber.ARN,
			Reason: reason, Status: "PENDING", CreatedMS: now, CreatedBy: q.principal, UpdatedMS: now, UpdatedBy: q.principal, Seq: seq}
		// A requester who is a member of both projects is approved at once.
		if q.dzOwns(owner) {
			r.Status, r.Reviewer = "ACCEPTED", q.principal
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_requests VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", r.ID, r.Domain, r.Listing, r.ListingRevision, r.Owner, r.Subscriber,
			r.Reason, r.Status, r.Comment, r.Reviewer, r.CreatedMS, r.CreatedBy, r.UpdatedMS, r.UpdatedBy, r.Seq)); err != nil {
			return err
		}
		if r.Status == "ACCEPTED" {
			if err := q.dzApprove(tx, r); err != nil {
				return err
			}
		}
		if err := q.dzRemember(tx, domain, r.ID); err != nil {
			return err
		}
		out, err = q.dzRequestView(tx, domain, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

// dzDecide accepts or rejects a pending request for the publishing project.
func dzDecide(q *request) (map[string]any, error) {
	accept := q.op.Name == "AcceptSubscriptionRequest"
	if err := q.dzRefuse("assetPermissions", "assetScopes"); err != nil {
		return nil, err
	}
	comment := q.dzString("decisionComment")
	if err := dzText("decisionComment", comment); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		r, err := q.dzRequestRow(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		owner, _, err := q.dzParties(tx, r)
		if err != nil {
			return err
		}
		if !q.dzOwns(owner) {
			return dzDenied("Only members of the publishing project %s can decide this request.", owner.ID)
		}
		if r.Status != "PENDING" {
			return dzConflict("Subscription request %s is already %s.", r.ID, r.Status)
		}
		status := "REJECTED"
		if accept {
			l, err := q.dzListingRow(tx, domain, r.Listing)
			if err != nil {
				return err
			}
			if l.Status != "ACTIVE" || l.Revision != r.ListingRevision {
				return dzConflict("Listing %s changed since the request was made; reject the request instead.", l.ID)
			}
			status = "ACCEPTED"
		}
		now := q.now().UnixMilli()
		if err := exactlyOne(tx.Exec("UPDATE aws_datazone_requests SET status=?, comment=?, reviewer=?, updated_ms=?, updated_by=? WHERE id=? AND status='PENDING'", status, comment, q.principal, now, q.principal, r.ID)); err != nil {
			return err
		}
		r.Status, r.Comment, r.Reviewer, r.UpdatedMS, r.UpdatedBy = status, comment, q.principal, now, q.principal
		if accept {
			if err := q.dzApprove(tx, r); err != nil {
				return err
			}
		}
		out, err = q.dzRequestView(tx, domain, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzDeleteSubscriptionRequest(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		r, err := q.dzRequestRow(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		_, subscriber, err := q.dzParties(tx, r)
		if err != nil {
			return err
		}
		if !q.dzOwns(subscriber) {
			return dzDenied("Only members of the subscribing project %s can delete this request.", subscriber.ID)
		}
		if r.Status == "ACCEPTED" {
			return dzConflict("Subscription request %s was accepted; its subscription stays until the publisher revokes it.", r.ID)
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_datazone_requests WHERE id=? AND status=?", r.ID, r.Status))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func dzGetSubscriptionRequest(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		r, err := q.dzRequestRow(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		owner, subscriber, err := q.dzParties(tx, r)
		if err != nil {
			return err
		}
		if err := q.dzParty(owner, subscriber); err != nil {
			return err
		}
		out, err = q.dzRequestView(tx, domain, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzGetSubscription(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		s, err := q.dzSubscriptionRow(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		r, err := q.dzRequestRow(tx, domain, s.Request)
		if err != nil {
			return err
		}
		owner, subscriber, err := q.dzParties(tx, r)
		if err != nil {
			return err
		}
		if err := q.dzParty(owner, subscriber); err != nil {
			return err
		}
		out, err = q.dzSubscriptionView(tx, domain, s)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzRevokeSubscription(q *request) (map[string]any, error) {
	retain, given := q.input["retainPermissions"].(bool)
	if retain {
		return nil, dzInvalid("retainPermissions true is not supported: the simulator grants no permissions to retain.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		s, err := q.dzSubscriptionRow(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		r, err := q.dzRequestRow(tx, domain, s.Request)
		if err != nil {
			return err
		}
		owner, _, err := q.dzParties(tx, r)
		if err != nil {
			return err
		}
		if !q.dzOwns(owner) {
			return dzDenied("Only members of the publishing project %s can revoke this subscription.", owner.ID)
		}
		if s.Status != dzSubscriptionApproved {
			return dzConflict("Subscription %s is already %s.", s.ID, s.Status)
		}
		now := q.now().UnixMilli()
		if err := exactlyOne(tx.Exec("UPDATE aws_datazone_subscriptions SET status='REVOKED', updated_ms=?, updated_by=? WHERE id=? AND status=?", now, q.principal, s.ID, dzSubscriptionApproved)); err != nil {
			return err
		}
		s.Status, s.UpdatedMS, s.UpdatedBy = "REVOKED", now, q.principal
		if out, err = q.dzSubscriptionView(tx, domain, s); err != nil {
			return err
		}
		if given {
			out["retainPermissions"] = false
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

// dzSort orders listed records by the documented sort key and order.
func (q *request) dzSort(n int, created, updated func(int) int64, seq func(int) int64, swap func(i, j int)) {
	key := created
	if q.dzString("sortBy") == "UPDATED_AT" {
		key = updated
	}
	descending := q.dzString("sortOrder") == "DESCENDING"
	sort.Sort(dzSorter{n: n, less: func(i, j int) bool {
		a, b := key(i), key(j)
		if a == b {
			a, b = seq(i), seq(j)
		}
		if descending {
			return a > b
		}
		return a < b
	}, swap: swap})
}

type dzSorter struct {
	n    int
	less func(i, j int) bool
	swap func(i, j int)
}

func (s dzSorter) Len() int           { return s.n }
func (s dzSorter) Less(i, j int) bool { return s.less(i, j) }
func (s dzSorter) Swap(i, j int)      { s.swap(i, j) }

// dzPageOffset slices a sorted list by the offset a token continues from.
func (q *request) dzPageOffset(domain row, scope string, total int) (from, to int, next string, err error) {
	limit, after, bind, err := q.dzPage(domain, scope)
	if err != nil {
		return 0, 0, "", err
	}
	// A token past the end (the list shrank) continues at the end. A list
	// holds at most dzMaxRequests records, which bounds the value before it is
	// converted to int.
	from = total
	if after < int64(total) && after <= dzMaxRequests {
		from = int(after)
	}
	to = min(from+limit, total)
	if to < total {
		next = q.dzNextToken(bind, int64(to))
	}
	return from, to, next, nil
}

func (q *request) dzListScope(members ...string) string {
	scope := ""
	for _, member := range members {
		scope += "\x00" + q.dzString(member)
	}
	return scope
}

func dzListSubscriptionRequests(q *request) (map[string]any, error) {
	if err := q.dzRefuse("owningUserId", "owningGroupId"); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	status := q.dzString("status")
	if status == "" {
		status = "PENDING"
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+dzRequestColumns+" FROM aws_datazone_requests WHERE domain=? AND status=?", domain.ARN, status)
		if err != nil {
			return err
		}
		var all []dzRequest
		for rows.Next() {
			r, err := scanRequest(rows)
			if err != nil {
				rows.Close()
				return err
			}
			all = append(all, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		var picked []dzRequest
		for _, r := range all {
			owner, subscriber, err := q.dzParties(tx, r)
			if err != nil {
				return err
			}
			if !q.dzOwns(owner) && !q.dzOwns(subscriber) ||
				q.dzString("owningProjectId") != "" && subscriber.ID != q.dzString("owningProjectId") ||
				q.dzString("approverProjectId") != "" && owner.ID != q.dzString("approverProjectId") ||
				q.dzString("subscribedListingId") != "" && r.Listing != q.dzString("subscribedListingId") {
				continue
			}
			picked = append(picked, r)
		}
		q.dzSort(len(picked), func(i int) int64 { return picked[i].CreatedMS }, func(i int) int64 { return picked[i].UpdatedMS },
			func(i int) int64 { return picked[i].Seq }, func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })
		from, to, next, err := q.dzPageOffset(domain, q.dzListScope("status", "owningProjectId", "approverProjectId", "subscribedListingId", "sortBy", "sortOrder"), len(picked))
		if err != nil {
			return err
		}
		items := []any{}
		for _, r := range picked[from:to] {
			view, err := q.dzRequestView(tx, domain, r)
			if err != nil {
				return err
			}
			items = append(items, view)
		}
		out = map[string]any{"items": items}
		if next != "" {
			out["nextToken"] = next
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzListSubscriptions(q *request) (map[string]any, error) {
	if err := q.dzRefuse("owningUserId", "owningGroupId"); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	status := q.dzString("status")
	if status == "" {
		status = dzSubscriptionApproved
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+dzSubscriptionColumns+" FROM aws_datazone_subscriptions WHERE domain=? AND status=?", domain.ARN, status)
		if err != nil {
			return err
		}
		var all []dzSubscription
		for rows.Next() {
			s, err := scanSubscription(rows)
			if err != nil {
				rows.Close()
				return err
			}
			all = append(all, s)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		var picked []dzSubscription
		for _, s := range all {
			r, err := q.dzRequestRow(tx, domain, s.Request)
			if err != nil {
				return err
			}
			owner, subscriber, err := q.dzParties(tx, r)
			if err != nil {
				return err
			}
			if !q.dzOwns(owner) && !q.dzOwns(subscriber) ||
				q.dzString("owningProjectId") != "" && subscriber.ID != q.dzString("owningProjectId") ||
				q.dzString("approverProjectId") != "" && owner.ID != q.dzString("approverProjectId") ||
				q.dzString("subscribedListingId") != "" && s.Listing != q.dzString("subscribedListingId") ||
				q.dzString("subscriptionRequestIdentifier") != "" && s.Request != q.dzString("subscriptionRequestIdentifier") {
				continue
			}
			picked = append(picked, s)
		}
		q.dzSort(len(picked), func(i int) int64 { return picked[i].CreatedMS }, func(i int) int64 { return picked[i].UpdatedMS },
			func(i int) int64 { return picked[i].Seq }, func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })
		from, to, next, err := q.dzPageOffset(domain, q.dzListScope("status", "owningProjectId", "approverProjectId", "subscribedListingId", "subscriptionRequestIdentifier", "sortBy", "sortOrder"), len(picked))
		if err != nil {
			return err
		}
		items := []any{}
		for _, s := range picked[from:to] {
			view, err := q.dzSubscriptionView(tx, domain, s)
			if err != nil {
				return err
			}
			items = append(items, view)
		}
		out = map[string]any{"items": items}
		if next != "" {
			out["nextToken"] = next
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}
