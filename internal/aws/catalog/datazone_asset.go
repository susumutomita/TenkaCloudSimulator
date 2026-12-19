package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"strings"
)

var (
	// dzTypeName is the simulator rule for custom asset type names: word
	// characters only, so the name is also a valid typeIdentifier.
	dzTypeName = regexp.MustCompile(`^\w+$`)
	// dzTypeIdentifierChars is the official AssetTypeIdentifier pattern
	// ^(?!\.)[\w\.]*\w$ without its lookahead, which RE2 cannot compile; the
	// leading-period rule is checked separately.
	dzTypeIdentifierChars = regexp.MustCompile(`^[\w.]*\w$`)
)

// dzCheckTypeIdentifier restores the official AssetTypeIdentifier pattern.
func dzCheckTypeIdentifier(member, value string) error {
	if strings.HasPrefix(value, ".") || !dzTypeIdentifierChars.MatchString(value) {
		return dzInvalid("%s %q does not match the asset type identifier pattern.", member, value)
	}
	return nil
}

// dzProjectID returns the project ID of a stored project ARN.
func dzProjectID(arn string) string { return arn[strings.LastIndex(arn, "/")+1:] }

type dzAssetType struct {
	Domain, Name, Project, Description, CreatedBy string
	CreatedMS                                     int64
}

func (q *request) dzAssetTypeRow(db querier, domain row, name string) (dzAssetType, error) {
	t := dzAssetType{Domain: domain.ARN, Name: name}
	err := db.QueryRow("SELECT project, description, created_ms, created_by FROM aws_datazone_asset_types WHERE domain=? AND name=?", domain.ARN, name).Scan(&t.Project, &t.Description, &t.CreatedMS, &t.CreatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return t, q.dzMissing("Asset type %s does not exist in domain %s.", name, domain.ID)
	}
	return t, err
}

func dzAssetTypeView(domain row, t dzAssetType) map[string]any {
	out := map[string]any{"domainId": domain.ID, "name": t.Name, "revision": dzAssetTypeRevision, "formsOutput": map[string]any{},
		"owningProjectId": dzProjectID(t.Project), "createdAt": dzTime(t.CreatedMS), "createdBy": t.CreatedBy}
	if t.Description != "" {
		out["description"] = t.Description
	}
	return out
}

// dzNoForms refuses metadata forms: the simulator has no form types.
func (q *request) dzNoForms() error {
	switch forms := q.input["formsInput"].(type) {
	case map[string]any:
		if len(forms) > 0 {
			return dzInvalid("formsInput must be empty: form types are not supported by the simulator.")
		}
	case []any:
		if len(forms) > 0 {
			return dzInvalid("formsInput must be empty: form types are not supported by the simulator.")
		}
	}
	return nil
}

func dzCreateAssetType(q *request) (map[string]any, error) {
	name, description := q.dzString("name"), q.dzString("description")
	if !dzTypeName.MatchString(name) {
		return nil, dzInvalid("Asset type names are letters, digits and underscores in the simulator.")
	}
	if err := dzText("description", description); err != nil {
		return nil, err
	}
	if err := q.dzNoForms(); err != nil {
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
		project, err := q.dzProjectRow(tx, domain, q.dzString("owningProjectIdentifier"))
		if err != nil {
			return err
		}
		if err := q.dzRequireOwner(project); err != nil {
			return err
		}
		existing, err := dzCount(tx, "aws_datazone_asset_types", "domain=? AND name=?", domain.ARN, name)
		if err != nil {
			return err
		}
		if existing > 0 {
			return dzConflict("Asset type %s already exists in domain %s.", name, domain.ID)
		}
		n, err := dzCount(tx, "aws_datazone_asset_types", "domain=?", domain.ARN)
		if err != nil {
			return err
		}
		if n >= dzMaxAssetTypes {
			return dzQuota("A domain holds at most %d asset types in the simulator.", dzMaxAssetTypes)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		t := dzAssetType{Domain: domain.ARN, Name: name, Project: project.ARN, Description: description, CreatedBy: q.principal, CreatedMS: q.now().UnixMilli()}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_asset_types VALUES(?,?,?,?,?,?,?)", t.Domain, t.Name, t.Project, t.Description, t.CreatedMS, t.CreatedBy, seq)); err != nil {
			return err
		}
		out = dzAssetTypeView(domain, t)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

// dzOwnedAssetType resolves a custom asset type and requires the caller to
// own its project.
func (q *request) dzOwnedAssetType(db querier, domain row) (dzAssetType, error) {
	identifier := q.dzString("identifier")
	if err := dzCheckTypeIdentifier("identifier", identifier); err != nil {
		return dzAssetType{}, err
	}
	t, err := q.dzAssetTypeRow(db, domain, identifier)
	if err != nil {
		return t, err
	}
	project, err := q.dzProjectByARN(db, t.Project)
	if err != nil {
		return t, err
	}
	return t, q.dzRequireOwner(project)
}

func dzGetAssetType(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		t, err := q.dzOwnedAssetType(tx, domain)
		if err != nil {
			return err
		}
		if revision, ok := q.input["revision"]; ok && revision != dzAssetTypeRevision {
			return q.dzMissing("Asset type %s has no revision %v.", t.Name, revision)
		}
		out = dzAssetTypeView(domain, t)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzDeleteAssetType(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		t, err := q.dzOwnedAssetType(tx, domain)
		if err != nil {
			return err
		}
		n, err := dzCount(tx, "aws_datazone_assets", "domain=? AND type_name=?", domain.ARN, t.Name)
		if err != nil {
			return err
		}
		if n > 0 {
			return dzConflict("Asset type %s is used by %d assets.", t.Name, n)
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_datazone_asset_types WHERE domain=? AND name=?", domain.ARN, t.Name))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

type dzAsset struct {
	ID, Domain, Project, Type string
	Latest                    int64
}

type dzAssetRevision struct {
	Revision          int64
	Name, Description string
	CreatedMS         int64
	CreatedBy         string
}

func (q *request) dzAssetRow(db querier, domain row, id string) (dzAsset, error) {
	a := dzAsset{ID: id, Domain: domain.ARN}
	err := db.QueryRow("SELECT project, type_name, latest FROM aws_datazone_assets WHERE id=? AND domain=?", id, domain.ARN).Scan(&a.Project, &a.Type, &a.Latest)
	if errors.Is(err, sql.ErrNoRows) {
		return a, q.dzMissing("Asset %s does not exist in domain %s.", id, domain.ID)
	}
	return a, err
}

// dzOwnedAsset resolves an asset and requires the caller to own its project.
func (q *request) dzOwnedAsset(db querier, domain row, id string) (dzAsset, row, error) {
	a, err := q.dzAssetRow(db, domain, id)
	if err != nil {
		return a, row{}, err
	}
	project, err := q.dzProjectByARN(db, a.Project)
	if err != nil {
		return a, row{}, err
	}
	return a, project, q.dzRequireOwner(project)
}

func dzAssetRevisionRow(db querier, asset string, revision int64) (dzAssetRevision, bool, error) {
	r := dzAssetRevision{Revision: revision}
	err := db.QueryRow("SELECT name, description, created_ms, created_by FROM aws_datazone_asset_revisions WHERE asset=? AND revision=?", asset, revision).Scan(&r.Name, &r.Description, &r.CreatedMS, &r.CreatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// dzAssetView builds the official asset description of one revision.
func (q *request) dzAssetView(db querier, domain row, a dzAsset, revision int64) (map[string]any, error) {
	r, found, err := dzAssetRevisionRow(db, a.ID, revision)
	if err != nil {
		return nil, err
	}
	first, foundFirst, err := dzAssetRevisionRow(db, a.ID, 1)
	if err != nil {
		return nil, err
	}
	if !found || !foundFirst {
		return nil, errors.New("stored Amazon DataZone asset has no revision")
	}
	out := map[string]any{"id": a.ID, "domainId": domain.ID, "name": r.Name, "owningProjectId": dzProjectID(a.Project),
		"typeIdentifier": a.Type, "typeRevision": dzAssetTypeRevision, "revision": dzRevision(revision), "formsOutput": []any{},
		"createdAt": dzTime(r.CreatedMS), "createdBy": r.CreatedBy, "firstRevisionCreatedAt": dzTime(first.CreatedMS), "firstRevisionCreatedBy": first.CreatedBy}
	if r.Description != "" {
		out["description"] = r.Description
	}
	var listing, status string
	err = db.QueryRow("SELECT id, status FROM aws_datazone_listings WHERE asset=?", a.ID).Scan(&listing, &status)
	switch {
	case err == nil:
		out["listing"] = map[string]any{"listingId": listing, "listingStatus": status}
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	return out, nil
}

// dzRevisionInput checks the members CreateAsset and CreateAssetRevision
// share.
func (q *request) dzRevisionInput() error {
	if err := q.dzRefuse("glossaryTerms", "predictionConfiguration", "externalIdentifier"); err != nil {
		return err
	}
	if err := dzText("name", q.dzString("name")); err != nil {
		return err
	}
	if err := dzText("description", q.dzString("description")); err != nil {
		return err
	}
	if revision, ok := q.input["typeRevision"]; ok && revision != dzAssetTypeRevision {
		return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "Custom asset types have only revision 1 in the simulator."}
	}
	return q.dzNoForms()
}

func dzCreateAsset(q *request) (map[string]any, error) {
	typeIdentifier := q.dzString("typeIdentifier")
	if err := dzCheckTypeIdentifier("typeIdentifier", typeIdentifier); err != nil {
		return nil, err
	}
	if strings.Contains(typeIdentifier, ".") {
		return nil, dzInvalid("Only custom asset types are supported by the simulator; %s is not one.", typeIdentifier)
	}
	if err := q.dzRevisionInput(); err != nil {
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
		project, err := q.dzProjectRow(tx, domain, q.dzString("owningProjectIdentifier"))
		if err != nil {
			return err
		}
		if err := q.dzRequireOwner(project); err != nil {
			return err
		}
		if result, replay, err := q.dzToken(tx, domain); err != nil {
			return err
		} else if replay {
			a, err := q.dzAssetRow(tx, domain, result)
			if err != nil {
				return dzConflict("The asset created with this clientToken no longer exists.")
			}
			out, err = q.dzAssetView(tx, domain, a, 1)
			return err
		}
		t, err := q.dzAssetTypeRow(tx, domain, typeIdentifier)
		if err != nil {
			return err
		}
		if t.Project != project.ARN {
			return dzInvalid("Asset type %s belongs to another project.", typeIdentifier)
		}
		n, err := dzCount(tx, "aws_datazone_assets", "domain=?", domain.ARN)
		if err != nil {
			return err
		}
		if n >= dzMaxAssets {
			return dzQuota("A domain holds at most %d assets in the simulator.", dzMaxAssets)
		}
		id, err := dzNewID()
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		a := dzAsset{ID: id, Domain: domain.ARN, Project: project.ARN, Type: typeIdentifier, Latest: 1}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_assets VALUES(?,?,?,?,?,?)", a.ID, a.Domain, a.Project, a.Type, a.Latest, seq)); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_asset_revisions VALUES(?,?,?,?,?,?)", a.ID, 1, q.dzString("name"), q.dzString("description"), q.now().UnixMilli(), q.principal)); err != nil {
			return err
		}
		if err := q.dzRemember(tx, domain, a.ID); err != nil {
			return err
		}
		out, err = q.dzAssetView(tx, domain, a, 1)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzCreateAssetRevision(q *request) (map[string]any, error) {
	if err := q.dzRevisionInput(); err != nil {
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
		a, _, err := q.dzOwnedAsset(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		if result, replay, err := q.dzToken(tx, domain); err != nil {
			return err
		} else if replay {
			revision, _ := dzParseRevision(result)
			out, err = q.dzAssetView(tx, domain, a, revision)
			return err
		}
		if a.Latest >= dzMaxAssetRevisions {
			return dzConflict("An asset keeps at most %d revisions in the simulator.", dzMaxAssetRevisions)
		}
		next := a.Latest + 1
		if err := exactlyOne(tx.Exec("UPDATE aws_datazone_assets SET latest=? WHERE id=? AND latest=?", next, a.ID, a.Latest)); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_datazone_asset_revisions VALUES(?,?,?,?,?,?)", a.ID, next, q.dzString("name"), q.dzString("description"), q.now().UnixMilli(), q.principal)); err != nil {
			return err
		}
		if err := q.dzRemember(tx, domain, dzRevision(next)); err != nil {
			return err
		}
		a.Latest = next
		out, err = q.dzAssetView(tx, domain, a, next)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzGetAsset(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		a, _, err := q.dzOwnedAsset(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		revision := a.Latest
		if text, ok := q.input["revision"].(string); ok {
			n, valid := dzParseRevision(text)
			if !valid || n > a.Latest {
				return q.dzMissing("Asset %s has no revision %s.", a.ID, text)
			}
			revision = n
		}
		out, err = q.dzAssetView(tx, domain, a, revision)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dzOut(out)
}

func dzListAssetRevisions(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.dzRead(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		a, _, err := q.dzOwnedAsset(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		limit, after, bind, err := q.dzPage(domain, a.ID)
		if err != nil {
			return err
		}
		rows, err := tx.Query("SELECT revision, created_ms, created_by FROM aws_datazone_asset_revisions WHERE asset=? AND revision>? ORDER BY revision LIMIT ?", a.ID, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		items := []any{}
		var last int64
		more := false
		for rows.Next() {
			var revision, created int64
			var by string
			if err := rows.Scan(&revision, &created, &by); err != nil {
				return err
			}
			if len(items) == limit {
				more = true
				break
			}
			items = append(items, map[string]any{"id": a.ID, "domainId": domain.ID, "revision": dzRevision(revision), "createdAt": dzTime(created), "createdBy": by})
			last = revision
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out = map[string]any{"items": items}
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

func dzDeleteAsset(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		domain, err := q.dzDomain(tx)
		if err != nil {
			return err
		}
		a, _, err := q.dzOwnedAsset(tx, domain, q.dzString("identifier"))
		if err != nil {
			return err
		}
		live, err := dzCount(tx, "aws_datazone_subscriptions s JOIN aws_datazone_listings l ON l.id=s.listing", "l.asset=? AND s.status=?", a.ID, dzSubscriptionApproved)
		if err != nil {
			return err
		}
		if live > 0 {
			return dzConflict("Asset %s has approved subscriptions; revoke them first.", a.ID)
		}
		pending, err := dzCount(tx, "aws_datazone_requests r JOIN aws_datazone_listings l ON l.id=r.listing", "l.asset=? AND r.status='PENDING'", a.ID)
		if err != nil {
			return err
		}
		if pending > 0 {
			return dzConflict("Asset %s has pending subscription requests; reject them first.", a.ID)
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_datazone_assets WHERE id=? AND domain=?", a.ID, domain.ARN))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
