package catalog

import (
	"database/sql"
	"errors"
	"strings"
)

type dzListing struct {
	ID, Domain, Asset, Status, UpdatedBy string
	Revision, UpdatedMS, Seq             int64
}

// dzSnapshot is one listing revision with the asset revision it published.
type dzSnapshot struct {
	Listing                            dzListing
	Revision, AssetRevision, CreatedMS int64
	CreatedBy, Name, Description, Type string
	Project, AssetID                   string
}

const dzListingColumns = "id, domain, asset, status, revision, updated_ms, updated_by, seq"

func scanListing(s scanner) (dzListing, error) {
	var l dzListing
	err := s.Scan(&l.ID, &l.Domain, &l.Asset, &l.Status, &l.Revision, &l.UpdatedMS, &l.UpdatedBy, &l.Seq)
	return l, err
}

func (q *request) dzListingRow(db querier, domain row, id string) (dzListing, error) {
	l, err := scanListing(db.QueryRow("SELECT "+dzListingColumns+" FROM aws_datazone_listings WHERE id=? AND domain=?", id, domain.ARN))
	if errors.Is(err, sql.ErrNoRows) {
		return l, q.dzMissing("Listing %s does not exist in domain %s.", id, domain.ID)
	}
	return l, err
}

func (q *request) dzSnapshot(db querier, l dzListing, revision int64) (dzSnapshot, error) {
	s := dzSnapshot{Listing: l, Revision: revision, AssetID: l.Asset}
	err := db.QueryRow(`SELECT lr.asset_revision, lr.created_ms, lr.created_by, ar.name, ar.description, a.type_name, a.project
		FROM aws_datazone_listing_revisions lr
		JOIN aws_datazone_assets a ON a.id=?
		JOIN aws_datazone_asset_revisions ar ON ar.asset=a.id AND ar.revision=lr.asset_revision
		WHERE lr.listing=? AND lr.revision=?`, l.Asset, l.ID, revision).Scan(&s.AssetRevision, &s.CreatedMS, &s.CreatedBy, &s.Name, &s.Description, &s.Type, &s.Project)
	if errors.Is(err, sql.ErrNoRows) {
		return s, q.dzMissing("Listing %s has no revision %d.", l.ID, revision)
	}
	return s, err
}

func dzCreateListingChangeSet(q *request) (map[string]any, error) {
	if q.dzString("entityType") != "ASSET" {
		return nil, dzInvalid("Only assets can be listed by the simulator; data products are not supported.")
	}
	action := q.dzString("action")
	if _, ok := q.input["entityRevision"]; ok && action == "UNPUBLISH" {
		return nil, dzInvalid("entityRevision applies to PUBLISH only.")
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
		a, _, err := q.dzOwnedAsset(tx, domain, q.dzString("entityIdentifier"))
		if err != nil {
			return err
		}
		l, err := scanListing(tx.QueryRow("SELECT "+dzListingColumns+" FROM aws_datazone_listings WHERE asset=?", a.ID))
		listed := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if result, replay, err := q.dzToken(tx, domain); err != nil {
			return err
		} else if replay && listed {
			// A recorded change always left a listing, which lives as long
			// as its asset.
			out = map[string]any{"listingId": l.ID, "listingRevision": result, "status": l.Status}
			return nil
		}
		now := q.now().UnixMilli()
		if action == "UNPUBLISH" {
			if !listed {
				return q.dzMissing("Asset %s has never been published.", a.ID)
			}
			if l.Status != "ACTIVE" {
				return dzConflict("Listing %s is not published.", l.ID)
			}
			if err := exactlyOne(tx.Exec("UPDATE aws_datazone_listings SET status='INACTIVE', updated_ms=?, updated_by=? WHERE id=? AND status='ACTIVE' AND revision=?", now, q.principal, l.ID, l.Revision)); err != nil {
				return err
			}
			l.Status = "INACTIVE"
		} else {
			revision := a.Latest
			if text, ok := q.input["entityRevision"].(string); ok {
				n, valid := dzParseRevision(text)
				if !valid || n > a.Latest {
					return q.dzMissing("Asset %s has no revision %s.", a.ID, text)
				}
				revision = n
			}
			r, _, err := dzAssetRevisionRow(tx, a.ID, revision)
			if err != nil {
				return err
			}
			if len([]rune(r.Name)) > dzMaxListingName {
				return dzInvalid("A listing name is at most %d characters; rename the asset in a new revision first.", dzMaxListingName)
			}
			current := int64(0)
			if listed {
				if err := tx.QueryRow("SELECT asset_revision FROM aws_datazone_listing_revisions WHERE listing=? AND revision=?", l.ID, l.Revision).Scan(&current); err != nil {
					return err
				}
			}
			switch {
			case listed && l.Status == "ACTIVE" && current == revision:
				// Already published at this revision: nothing changes.
			case listed:
				if l.Revision >= dzMaxListingRevisions {
					return dzQuota("A listing keeps at most %d revisions in the simulator.", dzMaxListingRevisions)
				}
				next := l.Revision + 1
				if err := exactlyOne(tx.Exec("UPDATE aws_datazone_listings SET status='ACTIVE', revision=?, updated_ms=?, updated_by=? WHERE id=? AND revision=?", next, now, q.principal, l.ID, l.Revision)); err != nil {
					return err
				}
				if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_listing_revisions VALUES(?,?,?,?,?)", l.ID, next, revision, now, q.principal)); err != nil {
					return err
				}
				l.Status, l.Revision = "ACTIVE", next
			default:
				id, err := dzNewID()
				if err != nil {
					return err
				}
				seq, err := nextSeq(tx)
				if err != nil {
					return err
				}
				l = dzListing{ID: id, Domain: domain.ARN, Asset: a.ID, Status: "ACTIVE", Revision: 1, UpdatedMS: now, UpdatedBy: q.principal, Seq: seq}
				if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_listings VALUES(?,?,?,?,?,?,?,?)", l.ID, l.Asset, l.Domain, l.Status, l.Revision, l.UpdatedMS, l.UpdatedBy, l.Seq)); err != nil {
					return err
				}
				if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_listing_revisions VALUES(?,?,?,?,?)", l.ID, 1, revision, now, q.principal)); err != nil {
					return err
				}
			}
		}
		if err := q.dzRemember(tx, domain, dzRevision(l.Revision)); err != nil {
			return err
		}
		out = map[string]any{"listingId": l.ID, "listingRevision": dzRevision(l.Revision), "status": l.Status}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzGetListing(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		if err := q.dzMember(tx, domain); err != nil {
			return err
		}
		l, err := q.dzListingRow(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		revision := l.Revision
		if text, ok := q.input["listingRevision"].(string); ok {
			n, valid := dzParseRevision(text)
			if !valid || n > l.Revision {
				return q.dzMissing("Listing %s has no revision %s.", l.ID, text)
			}
			revision = n
		}
		s, err := q.dzSnapshot(tx, l, revision)
		if err != nil {
			return err
		}
		out = map[string]any{"domainId": domain.ID, "id": l.ID, "listingRevision": dzRevision(revision), "name": s.Name, "status": l.Status,
			"createdAt": dzTime(s.CreatedMS), "createdBy": s.CreatedBy, "updatedAt": dzTime(l.UpdatedMS), "updatedBy": l.UpdatedBy,
			"item": map[string]any{"assetListing": map[string]any{"assetId": l.Asset, "assetRevision": dzRevision(s.AssetRevision), "assetType": s.Type,
				"owningProjectId": dzProjectID(s.Project), "createdAt": dzTime(s.CreatedMS)}}}
		if s.Description != "" {
			out["description"] = s.Description
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzSearchListings(q *request) (map[string]any, error) {
	if err := q.dzRefuse("additionalAttributes", "aggregations", "filters", "searchIn", "sort"); err != nil {
		return nil, err
	}
	text := q.dzString("searchText")
	if err := dzText("searchText", text); err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		if err := q.dzMember(tx, domain); err != nil {
			return err
		}
		limit, after, bind, err := q.dzPage(domain, text)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT "+dzListingColumns+" FROM aws_datazone_listings WHERE domain=? AND status='ACTIVE' ORDER BY seq", domain.ARN)
		if err != nil {
			return err
		}
		var listings []dzListing
		for rows.Next() {
			l, err := scanListing(rows)
			if err != nil {
				rows.Close()
				return err
			}
			listings = append(listings, l)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		needle := strings.ToLower(text)
		items := []any{}
		total, more := 0, false
		var last int64
		for _, l := range listings {
			s, err := q.dzSnapshot(tx, l, l.Revision)
			if err != nil {
				return err
			}
			if needle != "" && !strings.Contains(strings.ToLower(s.Name), needle) && !strings.Contains(strings.ToLower(s.Description), needle) {
				continue
			}
			total++
			if l.Seq <= after {
				continue
			}
			if len(items) == limit {
				more = true
				continue
			}
			item := map[string]any{"listingId": l.ID, "listingRevision": dzRevision(l.Revision), "entityId": l.Asset, "entityRevision": dzRevision(s.AssetRevision),
				"entityType": s.Type, "name": s.Name, "owningProjectId": dzProjectID(s.Project), "createdAt": dzTime(s.CreatedMS),
				"listingCreatedBy": s.CreatedBy, "listingUpdatedBy": l.UpdatedBy}
			if s.Description != "" {
				item["description"] = s.Description
			}
			items = append(items, map[string]any{"assetListing": item})
			last = l.Seq
		}
		out = map[string]any{"items": items, "totalMatchCount": total}
		if more {
			out["nextToken"] = q.dzNextToken(bind, last)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}
