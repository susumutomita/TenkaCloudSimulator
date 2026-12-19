package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Amazon DataZone: custom asset types, assets and their revisions, listings,
// subscription requests and subscriptions inside the stored domains and
// projects.
//
// Domains and projects stay rows of aws_catalog_resources (kind domain and
// project), so the rows written by the previous, generic release keep
// loading. The project that created a row is its owner: CreateProject records
// the calling principal in createdBy, and a project stored by the previous
// release (createdBy simulator) is owned by the team administrator. Every new
// entity lives in its own table and references the owning project row, so a
// project that still holds one cannot be deleted. Nothing is granted: an
// approved subscription is a record, and no data store, permission or
// environment exists behind it.
const dzModel = "datazone"

const dzSchema = `
CREATE TABLE IF NOT EXISTS aws_datazone_asset_types(
 domain TEXT NOT NULL, name TEXT NOT NULL,
 project TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 description TEXT NOT NULL, created_ms INTEGER NOT NULL, created_by TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(domain, name));
CREATE TABLE IF NOT EXISTS aws_datazone_assets(
 id TEXT NOT NULL PRIMARY KEY, domain TEXT NOT NULL,
 project TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 type_name TEXT NOT NULL, latest INTEGER NOT NULL CHECK(latest >= 1), seq INTEGER NOT NULL,
 FOREIGN KEY(domain, type_name) REFERENCES aws_datazone_asset_types(domain, name));
CREATE INDEX IF NOT EXISTS aws_datazone_assets_type ON aws_datazone_assets(domain, type_name);
CREATE INDEX IF NOT EXISTS aws_datazone_assets_project ON aws_datazone_assets(project);
CREATE TABLE IF NOT EXISTS aws_datazone_asset_revisions(
 asset TEXT NOT NULL REFERENCES aws_datazone_assets(id) ON DELETE CASCADE, revision INTEGER NOT NULL,
 name TEXT NOT NULL, description TEXT NOT NULL, created_ms INTEGER NOT NULL, created_by TEXT NOT NULL,
 PRIMARY KEY(asset, revision));
CREATE TABLE IF NOT EXISTS aws_datazone_listings(
 id TEXT NOT NULL PRIMARY KEY, asset TEXT NOT NULL UNIQUE REFERENCES aws_datazone_assets(id) ON DELETE CASCADE,
 domain TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('ACTIVE','INACTIVE')), revision INTEGER NOT NULL,
 updated_ms INTEGER NOT NULL, updated_by TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_datazone_listings_domain ON aws_datazone_listings(domain, seq);
CREATE TABLE IF NOT EXISTS aws_datazone_listing_revisions(
 listing TEXT NOT NULL REFERENCES aws_datazone_listings(id) ON DELETE CASCADE, revision INTEGER NOT NULL,
 asset_revision INTEGER NOT NULL, created_ms INTEGER NOT NULL, created_by TEXT NOT NULL,
 PRIMARY KEY(listing, revision));
CREATE TABLE IF NOT EXISTS aws_datazone_requests(
 id TEXT NOT NULL PRIMARY KEY, domain TEXT NOT NULL,
 listing TEXT NOT NULL, listing_revision INTEGER NOT NULL,
 owner TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 subscriber TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
 reason TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('PENDING','ACCEPTED','REJECTED')),
 comment TEXT NOT NULL, reviewer TEXT NOT NULL,
 created_ms INTEGER NOT NULL, created_by TEXT NOT NULL, updated_ms INTEGER NOT NULL, updated_by TEXT NOT NULL, seq INTEGER NOT NULL,
 FOREIGN KEY(listing, listing_revision) REFERENCES aws_datazone_listing_revisions(listing, revision) ON DELETE CASCADE);
CREATE UNIQUE INDEX IF NOT EXISTS aws_datazone_requests_pending ON aws_datazone_requests(listing, subscriber) WHERE status='PENDING';
CREATE INDEX IF NOT EXISTS aws_datazone_requests_domain ON aws_datazone_requests(domain, seq);
CREATE INDEX IF NOT EXISTS aws_datazone_requests_owner ON aws_datazone_requests(owner);
CREATE INDEX IF NOT EXISTS aws_datazone_requests_subscriber ON aws_datazone_requests(subscriber);
CREATE TABLE IF NOT EXISTS aws_datazone_subscriptions(
 id TEXT NOT NULL PRIMARY KEY, domain TEXT NOT NULL,
 request TEXT NOT NULL UNIQUE REFERENCES aws_datazone_requests(id) ON DELETE CASCADE,
 listing TEXT NOT NULL, subscriber TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('APPROVED','REVOKED')),
 created_ms INTEGER NOT NULL, created_by TEXT NOT NULL, updated_ms INTEGER NOT NULL, updated_by TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS aws_datazone_subscriptions_approved ON aws_datazone_subscriptions(listing, subscriber) WHERE status='APPROVED';
CREATE INDEX IF NOT EXISTS aws_datazone_subscriptions_domain ON aws_datazone_subscriptions(domain, seq);
CREATE TABLE IF NOT EXISTS aws_datazone_tokens(
 domain TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 operation TEXT NOT NULL, principal TEXT NOT NULL, token TEXT NOT NULL,
 fingerprint TEXT NOT NULL, result TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(domain, operation, principal, token));
`

// Simulator limits. The documented quotas are 1,000 asset types and
// 1,000,000 assets per domain (Amazon DataZone endpoints and quotas page);
// the simulator keeps far fewer.
const (
	dzMaxAssetTypes        = 64
	dzMaxAssets            = 256
	dzMaxRequests          = 512 // subscription requests per domain, any status
	dzMaxAssetRevisions    = 32
	dzMaxListingRevisions  = 32
	dzMaxListingName       = 64 // ListingName in the official model
	dzPage                 = 50 // MaxResults maximum; also the simulator's default
	dzTokenLifetimeMillis  = 24 * 3600 * 1000
	dzLegacyCreator        = "simulator"
	dzAssetTypeRevision    = "1"
	dzSubscriptionApproved = "APPROVED"
)

func dzInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...)}
}

func dzConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func dzDenied(format string, args ...any) error {
	return &fault{kind: "denied", code: "AccessDeniedException", message: fmt.Sprintf(format, args...)}
}

func dzQuota(format string, args ...any) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...)}
}

// dzMissing reports a reference that does not exist. CreateAssetType and
// SearchListings declare no ResourceNotFoundException and answer
// ValidationException instead.
func (q *request) dzMissing(format string, args ...any) error {
	if q.op.Name == "CreateAssetType" || q.op.Name == "SearchListings" {
		return dzInvalid(format, args...)
	}
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

// dzText refuses control characters in a stored text member: the model has no
// pattern for names, descriptions and reasons, and SQLite length() stops at
// U+0000.
func dzText(member, value string) error {
	for _, r := range value {
		if unicode.IsControl(r) {
			return dzInvalid("%s must not contain control characters.", member)
		}
	}
	return nil
}

// dzRefuse refuses members the simulator would otherwise ignore.
func (q *request) dzRefuse(members ...string) error {
	for _, member := range members {
		if _, ok := q.input[member]; ok {
			return dzInvalid("%s is not supported by the simulator.", member)
		}
	}
	return nil
}

func (q *request) dzString(member string) string {
	text, _ := q.input[member].(string)
	return text
}

func dzRevision(n int64) string { return strconv.FormatInt(n, 10) }

// dzParseRevision reads a revision given by the caller. Revisions are the
// decimal numbers the simulator issues; anything else names no revision.
func dzParseRevision(text string) (int64, bool) {
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil && n >= 1 && dzRevision(n) == text
}

func dzTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func (q *request) dzProject(shape string, value map[string]any) (map[string]any, error) {
	// The values are strings, numbers, booleans, maps and lists built by
	// the handlers, so the round trip cannot fail.
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(shape, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Amazon DataZone output")
	}
	return out.(map[string]any), nil
}

func (q *request) dzOut(value map[string]any) (map[string]any, error) {
	return q.dzProject(q.official.Output, value)
}

// dzRead runs reads in one transaction so a concurrent delete between two
// reads answers not found instead of an inconsistent view.
func (q *request) dzRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

// dzDomain resolves the domainIdentifier path member in this Region.
func (q *request) dzDomain(db querier) (row, error) {
	id := q.dzString("domainIdentifier")
	r, err := scanRow(db.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind='domain' AND parent='' AND id=?", dzModel, q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, q.dzMissing("Domain %s does not exist.", id)
	}
	return r, err
}

// dzProjectRow resolves a project of the domain by its ID.
func (q *request) dzProjectRow(db querier, domain row, id string) (row, error) {
	r, err := scanRow(db.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind='project' AND parent=? AND id=?", dzModel, q.region, domain.ID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, q.dzMissing("Project %s does not exist in domain %s.", id, domain.ID)
	}
	return r, err
}

func (q *request) dzProjectByARN(db querier, arn string) (row, error) {
	r, err := scanRow(db.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND arn=? AND kind='project'", dzModel, arn))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, errors.New("stored Amazon DataZone record names a missing project")
	}
	return r, err
}

// dzOwner is the principal that owns a project. Projects stored by the
// previous release say createdBy simulator and belong to the administrator.
func (q *request) dzOwner(project row) string {
	by, _ := project.Document["createdBy"].(string)
	if by == "" || by == dzLegacyCreator {
		return q.e.cfg.DefaultPrincipal
	}
	return by
}

func (q *request) dzOwns(project row) bool { return q.dzOwner(project) == q.principal }

// dzRequireOwner refuses a caller that does not own the project.
func (q *request) dzRequireOwner(project row) error {
	if !q.dzOwns(project) {
		return dzDenied("The caller is not a member of project %s.", project.ID)
	}
	return nil
}

// dzMember refuses a caller that owns no project of the domain.
func (q *request) dzMember(db querier, domain row) error {
	rows, err := db.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind='project' AND parent=?", dzModel, q.region, domain.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return err
		}
		if q.dzOwns(r) {
			return rows.Close()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return dzDenied("The caller is not a member of any project of domain %s.", domain.ID)
}

func dzNewID() (string, error) { return newID("alnum:14", "") }

// dzToken looks up an idempotency record of this caller. A replay with the
// same input returns the recorded result; different input is a conflict.
// Expired records of the domain are removed first.
func (q *request) dzToken(tx *sql.Tx, domain row) (result string, replay bool, err error) {
	token := q.dzString("clientToken")
	if token == "" {
		return "", false, nil
	}
	now := q.now().UnixMilli()
	if _, err := tx.Exec("DELETE FROM aws_datazone_tokens WHERE domain=? AND created_ms<=?", domain.ARN, now-dzTokenLifetimeMillis); err != nil {
		return "", false, err
	}
	var stored string
	err = tx.QueryRow("SELECT fingerprint, result FROM aws_datazone_tokens WHERE domain=? AND operation=? AND principal=? AND token=?", domain.ARN, q.op.Name, q.principal, token).Scan(&stored, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if stored != fingerprint(q.input, "clientToken") {
		return "", false, dzConflict("clientToken %s was already used with different input.", token)
	}
	return result, true, nil
}

func (q *request) dzRemember(tx *sql.Tx, domain row, result string) error {
	token := q.dzString("clientToken")
	if token == "" {
		return nil
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_datazone_tokens VALUES(?,?,?,?,?,?,?)", domain.ARN, q.op.Name, q.principal, token, fingerprint(q.input, "clientToken"), result, q.now().UnixMilli()))
}

// dzPage reads maxResults and the position a nextToken continues after. The
// token is bound to the operation, Region, caller, domain and filters.
func (q *request) dzPage(domain row, scope string) (limit int, after int64, bind string, err error) {
	limit = dzPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	bind = q.principal + "\x00" + domain.ARN + "\x00" + scope
	if token := q.dzString("nextToken"); token != "" {
		var ok bool
		if after, ok = pageAfter(token, q.op.Name, q.region, bind); !ok {
			return 0, 0, "", dzInvalid("The nextToken is not valid for this request.")
		}
	}
	return limit, after, bind, nil
}

func (q *request) dzNextToken(bind string, last int64) string {
	return pageToken(q.op.Name, q.region, bind, last)
}

// dzCount counts rows of one table that belong to a domain.
func dzCount(tx querier, table, where string, args ...any) (int64, error) {
	var n int64
	err := tx.QueryRow("SELECT count(*) FROM "+table+" WHERE "+where, args...).Scan(&n)
	return n, err
}

// dzProjectInUse keeps a project that still owns DataZone entities, or is a
// party to a subscription request, from being deleted. DeleteProject declares
// no ConflictException, so the refusal is a ValidationException.
func dzProjectInUse(q *request, db querier, project row) error {
	for _, check := range []struct{ table, where, what string }{
		{"aws_datazone_asset_types", "project=?", "asset types"},
		{"aws_datazone_assets", "project=?", "assets"},
		{"aws_datazone_requests", "owner=? OR subscriber=?", "subscription requests"},
	} {
		args := []any{project.ARN}
		if strings.Contains(check.where, " OR ") {
			args = append(args, project.ARN)
		}
		n, err := dzCount(db, check.table, check.where, args...)
		if err != nil {
			return err
		}
		if n > 0 {
			return dzInvalid("Project %s still has %s; delete them first.", project.ID, check.what)
		}
	}
	return nil
}
