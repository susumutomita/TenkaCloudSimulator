package catalog

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"
)

// AWS Marketplace Catalog API: a seller account's SaaS product drafts.
//
// Entities and change sets live in the team's SQLite database. A change set
// stays PREPARING for mpcPrepareWindow after StartChangeSet; it is settled
// against the engine clock by the next request that reads or writes the
// catalog, which records it as SUCCEEDED or FAILED at its due time, applies
// its changes atomically and lifts its entity locks. No goroutine runs.
const (
	mpcModel   = "marketplace-catalog"
	mpcCatalog = "AWSMarketplace"
	mpcRegion  = "us-east-1"
	mpcType    = "SaaSProduct"
	mpcTypeVer = "SaaSProduct@1.0"
	// The simulator's preparation window; AWS documents minutes to days.
	mpcPrepareWindow = 10 * time.Second
	// The documented account quota of open StartChangeSet requests.
	mpcMaxOpen = 250
	// The documented retention of change requests after their end time.
	mpcRetention = 90 * 24 * time.Hour
	// Simulator bounds, not AWS quotas.
	mpcMaxEntities   = 1000
	mpcMaxChangeSets = 10000
	mpcMaxTags       = 50
	mpcTimeFormat    = "2006-01-02T15:04:05Z"
	mpcFailedMessage = "Change set preparation has failed. For details see 'ErrorDetailList'."
)

const marketplaceCatalogSchema = `CREATE TABLE IF NOT EXISTS aws_mpc_entities(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=18 AND id GLOB 'prod-*'),
 region TEXT NOT NULL,
 type TEXT NOT NULL CHECK(type='SaaSProduct'),
 revision INTEGER NOT NULL CHECK(revision>=1),
 details TEXT NOT NULL,
 created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_mpc_change_sets(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE CHECK(length(id)=25),
 region TEXT NOT NULL,
 name TEXT NOT NULL,
 token TEXT, fingerprint TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('PREPARING','SUCCEEDED','CANCELLED','FAILED')),
 changes TEXT NOT NULL,
 start_ms INTEGER NOT NULL, due_ms INTEGER NOT NULL, end_ms INTEGER,
 CHECK((status='PREPARING')=(end_ms IS NULL)),
 UNIQUE(region, token));
CREATE TABLE IF NOT EXISTS aws_mpc_change_entities(
 change_set TEXT NOT NULL REFERENCES aws_mpc_change_sets(id) ON DELETE CASCADE,
 entity TEXT NOT NULL,
 PRIMARY KEY(change_set, entity));
CREATE INDEX IF NOT EXISTS aws_mpc_change_entities_entity ON aws_mpc_change_entities(entity);
CREATE TABLE IF NOT EXISTS aws_mpc_tags(
 arn TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL,
 PRIMARY KEY(arn, key))`

var mpcOperations = []string{
	"BatchDescribeEntities", "CancelChangeSet", "DescribeChangeSet", "DescribeEntity", "ListChangeSets",
	"ListEntities", "ListTagsForResource", "StartChangeSet", "TagResource", "UntagResource",
}

func mpcOps() []Op {
	ops := make([]Op, 0, len(mpcOperations))
	for _, name := range mpcOperations {
		ops = append(ops, Op{Name: name, Kind: Native, Check: mpcCheckCatalog, Handle: mpcDispatch})
	}
	return ops
}

var marketplaceCatalog = &Service{
	Model: mpcModel, Title: "AWS Marketplace Catalog Service", IAMPrefix: "aws-marketplace", Issues: []int{217},
	Ops: mpcOps(),
	Bounds: []string{
		"Only the AWSMarketplace catalog in us-east-1 is served, the one Region of the Catalog API endpoint; requests signed for any other Region answer ValidationException (the simulator's choice: AWS has no endpoint there). Only SaaSProduct@1.0 entities exist: StartChangeSet accepts the CreateProduct and UpdateInformation change types, and ListEntities accepts the SaaSProduct entity type with SELF ownership. Every other entity type, change type, ownership type, Intent VALIDATE (documented only for single-AMI versions) and cross-change references answer ValidationException before anything is stored. Products stay in Draft. The Agreement and Entitlement APIs support a local free trial for a draft. Seller offers, pricing dimensions, delivery options, ReleaseProduct, UpdateVisibility and purchases are unavailable.",
		"A change set stays PREPARING for 10 seconds (the simulator's choice; AWS documents minutes to days) and can be cancelled only in that window. It is settled against the engine clock by the next Catalog request, with EndTime equal to its due time: all of its changes are applied atomically (SUCCEEDED), or none is (FAILED with FailureCode CLIENT_ERROR and per-change ErrorDetailList). APPLYING is never observed. While a change set is PREPARING its entities are locked and another change set naming one of them answers ResourceInUseException. Change sets are deleted 90 days after their end time (the quotas page; the model's ListChangeSets and CancelChangeSet text says 60 days); entities are never deleted (documented).",
		"CreateProduct accepts only ProductTitle (at most 72 characters, not empty and not starting with whitespace) and creates a Draft SaaS product with a new prod- identifier, a product code and revision 1. UpdateInformation accepts ProductTitle, ShortDescription, LongDescription, Sku (or null), LogoUrl, VideoUrls (one URL), Highlights, AdditionalResources, SupportDescription, Categories, SearchKeywords, and AssociatedProducts or PromotionalMedia only as null; TrustCenter and promotional media are refused because no media is copied and the SaaSProduct entity shape has no trust center. Lengths, list sizes, control characters, the published shape patterns (text that is empty or starts with whitespace, the LogoUrl and AdditionalResources Url patterns) and the API reference's VideoUrls pattern are checked synchronously. The documented asynchronous checks run at settlement: MISSING_DATA for an empty document, and INVALID_INPUT for each missing ProductTitle, ShortDescription, LongDescription, LogoUrl, SupportDescription, highlight, search keyword or category and for search keywords over 250 combined characters. Category names are not checked against the AWS Marketplace category list and no content, trademark or media screening is done. An identifier with @revision must name the latest revision or the request answers ValidationException naming it; each successful change set adds one revision.",
		"DescribeEntity, BatchDescribeEntities and ListEntities return the stored SaaSProductEntityDetail: Description (with Visibility Draft), PromotionalResources (LogoUrl, Videos and AdditionalResources holding only the supplied URL and text), SupportInformation, and empty Dimensions and Versions. ListEntities supports the EntityId filter, the SaaSProductFilters (EntityId, ProductTitle values or substring, Visibility, LastModifiedDate range with inclusive bounds) and sorting by LastModifiedDate (default), EntityId, ProductTitle or Visibility; sorting by DeliveryOptionTypes is refused. ListChangeSets supports the ChangeSetName, Status, EntityId and Before/After Start/End time filters and sorting by StartTime (the simulator's default) or EndTime. Default page sizes are 20 (documented); tokens are bound to the operation and request, unsigned and do not expire. BatchDescribeEntities reports a missing, foreign-catalog or denied entity in Errors with the codes ResourceNotFoundException, ValidationException or AccessDeniedException (the simulator's choice of codes).",
		"Each operation is authorized as aws-marketplace:<Operation> (BatchDescribeEntities as DescribeEntity on each entity) before anything is read: entity operations on arn:aws:aws-marketplace:us-east-1:ACCOUNT:AWSMarketplace/SaaSProduct/ID, change set operations on .../AWSMarketplace/ChangeSet/ID, ListEntities as ListEntities on * and DescribeEntity on .../AWSMarketplace/SaaSProduct/* (the simulator's choice of resource), and ListChangeSets on *. StartChangeSet checks StartChangeSet on each target entity (the new entity's ARN for CreateProduct), DescribeEntity on each existing target, TagResource on the entity or change set when EntityTags or ChangeSetTags are sent, DescribeChangeSet on the new change set, and DescribeAgreement and GetAgreementTerms on *, all listed for the operation by the authorization reference; iam:PassRole and dataexchange:PublishDataSet are not checked because no accepted change type passes a role or names a data set. IAM condition keys (catalog:ChangeType, aws-marketplace:Intent and tag keys) are not evaluated. Resource policies (Put/Get/DeleteResourcePolicy) return UnknownOperationException with HTTP 501.",
		"Limits: 250 open change sets per account (the documented quota, ServiceQuotaExceededException), 1-20 changes per change set (the model), and the simulator's bounds of 1000 SaaS products and 10000 retained change sets per account (ServiceQuotaExceededException) and 50 tags per resource (ValidationException). A ClientRequestToken reused with the same request returns the original change set while it is retained; reused with a different request it answers ValidationException.",
	},
}

func mpcCheckCatalog(input map[string]any) error {
	if catalog, ok := input["Catalog"].(string); ok && catalog != mpcCatalog {
		return invalid("Catalog must be %s.", mpcCatalog)
	}
	return nil
}

// relaxMarketplaceCatalogPatterns adds the repetition that the official
// NextToken and ChangeName patterns omit (without it no token or name longer
// than one character could match) and the @Version suffix of entity types.
func relaxMarketplaceCatalogPatterns(model *Model) {
	if shape := model.Shapes["NextToken"]; shape != nil && shape.Pattern == `^[\w+=.:@\-\/]$` {
		shape.Pattern = `^[\w+=.:@\-\/]+$`
	}
	// Change entities are typed EntityType@Version (for example
	// SaaSProduct@1.0) in the API reference, which the pattern does not admit.
	if shape := model.Shapes["EntityType"]; shape != nil && shape.Pattern == `^[a-zA-Z]+$` {
		shape.Pattern = `^[a-zA-Z]+(@[0-9]+\.[0-9]+)?$`
	}
	if shape := model.Shapes["ChangeName"]; shape != nil && shape.Pattern == `^[a-zA-Z]$` {
		shape.Pattern = `^[a-zA-Z]+$`
	}
}

func mpcDispatch(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "StartChangeSet":
		out, err = q.mpcStartChangeSet()
	case "CancelChangeSet":
		out, err = q.mpcCancelChangeSet()
	case "DescribeChangeSet":
		out, err = q.mpcDescribeChangeSet()
	case "ListChangeSets":
		out, err = q.mpcListChangeSets()
	case "DescribeEntity":
		out, err = q.mpcDescribeEntity()
	case "BatchDescribeEntities":
		out, err = q.mpcBatchDescribeEntities()
	case "ListEntities":
		out, err = q.mpcListEntities()
	default:
		out, err = q.mpcTags()
	}
	return q.marketplaceAnswer(out, err)
}

func (q *request) marketplaceAnswer(out map[string]any, err error) (map[string]any, error) {
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode Marketplace output")
	}
	projected, _ := raw.(map[string]any)
	if projected == nil {
		projected = map[string]any{}
	}
	return projected, nil
}

// ---- shared helpers ----

func (q *request) mpcARN(path string) string {
	return "arn:aws:aws-marketplace:" + q.region + ":" + q.e.cfg.Account + ":" + mpcCatalog + "/" + path
}

func (q *request) mpcEntityARN(id string) string    { return q.mpcARN(mpcType + "/" + id) }
func (q *request) mpcChangeSetARN(id string) string { return q.mpcARN("ChangeSet/" + id) }

func (q *request) mpcAuthorize(action, resource string) error {
	return q.authorizeAction("aws-marketplace:"+action, resource)
}

func mpcTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(mpcTimeFormat) }

func mpcParseTime(text string) (int64, bool) {
	t, err := time.Parse(mpcTimeFormat, text)
	if err != nil || t.Format(mpcTimeFormat) != text {
		return 0, false
	}
	return t.UnixMilli(), true
}

func mpcNotFound(message string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: message}
}

func mpcInUse(message string) error {
	return &fault{kind: "conflict", code: "ResourceInUseException", message: message}
}

func mpcQuota(message string) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: message}
}

const mpcAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

func mpcRandom(n int) string {
	out := make([]byte, n)
	limit := big.NewInt(int64(len(mpcAlphabet)))
	for i := range out {
		k, _ := rand.Int(rand.Reader, limit)
		out[i] = mpcAlphabet[k.Int64()]
	}
	return string(out)
}

type mpcQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// mpcSettle settles every change set of this Region whose preparation window
// has passed and deletes change sets past their retention. It runs inside
// the caller's write transaction.
func (q *request) mpcSettle(tx *sql.Tx) error {
	now := q.now().UnixMilli()
	rows, err := tx.QueryContext(q.ctx, "SELECT id FROM aws_mpc_change_sets WHERE region=? AND status='PREPARING' AND due_ms<=? ORDER BY due_ms,seq", q.region, now)
	if err != nil {
		return err
	}
	var due []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		due = append(due, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range due {
		if err := q.mpcApply(tx, id); err != nil {
			return err
		}
	}
	cutoff := now - mpcRetention.Milliseconds()
	if _, err := tx.ExecContext(q.ctx, `DELETE FROM aws_mpc_tags WHERE arn IN
 (SELECT ? || id FROM aws_mpc_change_sets WHERE region=? AND end_ms IS NOT NULL AND end_ms<?)`, q.mpcChangeSetARN(""), q.region, cutoff); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_mpc_change_sets WHERE region=? AND end_ms IS NOT NULL AND end_ms<?", q.region, cutoff)
	return err
}

// mpcSettled commits the settlement before a read.
func (q *request) mpcSettled() error {
	return q.commit(q.mpcSettle)
}

// ---- stored change sets ----

type mpcChange struct {
	ChangeType string         `json:"ChangeType"`
	EntityID   string         `json:"EntityId"`
	Identifier string         `json:"Identifier,omitempty"`
	Details    string         `json:"Details"`
	Document   map[string]any `json:"Document"`
	ChangeName string         `json:"ChangeName,omitempty"`
	EntityTags []mpcTag       `json:"EntityTags,omitempty"`
	Errors     []mpcError     `json:"Errors,omitempty"`
}

type mpcTag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type mpcError struct {
	Code    string `json:"ErrorCode"`
	Message string `json:"ErrorMessage"`
}

type mpcChangeSet struct {
	seq              int64
	id, name, status string
	token            sql.NullString
	fingerprint      string
	changes          []mpcChange
	start, due       int64
	end              sql.NullInt64
}

const mpcChangeSetColumns = "seq,id,name,token,fingerprint,status,changes,start_ms,due_ms,end_ms"

func (c *mpcChangeSet) scan(s scanner) error {
	var changes string
	if err := s.Scan(&c.seq, &c.id, &c.name, &c.token, &c.fingerprint, &c.status, &changes, &c.start, &c.due, &c.end); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(changes), &c.changes); err != nil || len(c.changes) == 0 {
		return fmt.Errorf("invalid stored Marketplace change set %s", c.id)
	}
	for _, change := range c.changes {
		if change.ChangeType != "CreateProduct" && change.ChangeType != "UpdateInformation" || !mpcProductID(change.EntityID) {
			return fmt.Errorf("invalid stored Marketplace change set %s", c.id)
		}
	}
	return nil
}

func (q *request) mpcLoadChangeSet(db mpcQuerier, id string) (mpcChangeSet, error) {
	var c mpcChangeSet
	err := c.scan(db.QueryRowContext(q.ctx, "SELECT "+mpcChangeSetColumns+" FROM aws_mpc_change_sets WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, mpcNotFound("The change set " + id + " does not exist.")
	}
	return c, err
}

// ---- stored entities ----

type mpcEntity struct {
	seq      int64
	id       string
	revision int64
	details  map[string]any
	modified int64
}

const mpcEntityColumns = "seq,id,revision,details,modified_ms"

func (e *mpcEntity) scan(s scanner) error {
	var details string
	if err := s.Scan(&e.seq, &e.id, &e.revision, &details, &e.modified); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(details), &e.details); err != nil || e.details == nil {
		return fmt.Errorf("invalid stored Marketplace entity %s", e.id)
	}
	if _, ok := e.details["Description"].(map[string]any); !ok {
		return fmt.Errorf("invalid stored Marketplace entity %s", e.id)
	}
	return nil
}

func (q *request) mpcLoadEntity(db mpcQuerier, id string) (mpcEntity, error) {
	var e mpcEntity
	err := e.scan(db.QueryRowContext(q.ctx, "SELECT "+mpcEntityColumns+" FROM aws_mpc_entities WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return e, mpcNotFound("The entity " + id + " does not exist.")
	}
	return e, err
}

func (e mpcEntity) title() string {
	title, _ := e.details["Description"].(map[string]any)["ProductTitle"].(string)
	return title
}

func (e mpcEntity) visibility() string {
	visibility, _ := e.details["Description"].(map[string]any)["Visibility"].(string)
	return visibility
}

func (q *request) mpcEntityOutput(e mpcEntity) (map[string]any, error) {
	details, err := json.Marshal(e.details)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"EntityType": mpcTypeVer, "EntityIdentifier": fmt.Sprintf("%s@%d", e.id, e.revision),
		"EntityArn": q.mpcEntityARN(e.id), "LastModifiedDate": mpcTime(e.modified),
		"Details": string(details), "DetailsDocument": e.details,
	}, nil
}

func mpcProductID(id string) bool {
	if len(id) != 18 || !strings.HasPrefix(id, "prod-") {
		return false
	}
	for _, c := range id[5:] {
		if !strings.ContainsRune(mpcAlphabet, c) {
			return false
		}
	}
	return true
}

// ---- tags ----

func mpcInputTags(value any, at string) ([]mpcTag, error) {
	list, _ := value.([]any)
	if len(list) > mpcMaxTags {
		return nil, invalid("%s holds at most %d tags.", at, mpcMaxTags)
	}
	seen := map[string]bool{}
	tags := make([]mpcTag, 0, len(list))
	for _, item := range list {
		m, _ := item.(map[string]any)
		key, _ := m["Key"].(string)
		value, _ := m["Value"].(string)
		if seen[key] {
			return nil, invalid("%s repeats the tag key %s.", at, key)
		}
		seen[key] = true
		tags = append(tags, mpcTag{Key: key, Value: value})
	}
	return tags, nil
}

func (q *request) mpcPutTags(tx *sql.Tx, arn string, tags []mpcTag) error {
	for _, tag := range tags {
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_mpc_tags(arn,key,value) VALUES(?,?,?) ON CONFLICT(arn,key) DO UPDATE SET value=excluded.value", arn, tag.Key, tag.Value); err != nil {
			return err
		}
	}
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_mpc_tags WHERE arn=?", arn).Scan(&n); err != nil {
		return err
	}
	if n > mpcMaxTags {
		return invalid("A resource holds at most %d tags in the simulator.", mpcMaxTags)
	}
	return nil
}

// mpcResource resolves a tag operation's ARN to a stored entity or change set.
func (q *request) mpcResource(db mpcQuerier, arn string) error {
	entityPrefix, changePrefix := q.mpcEntityARN(""), q.mpcChangeSetARN("")
	var query, id string
	switch {
	case strings.HasPrefix(arn, entityPrefix):
		query, id = "SELECT count(*) FROM aws_mpc_entities WHERE region=? AND id=?", strings.TrimPrefix(arn, entityPrefix)
	case strings.HasPrefix(arn, changePrefix):
		query, id = "SELECT count(*) FROM aws_mpc_change_sets WHERE region=? AND id=?", strings.TrimPrefix(arn, changePrefix)
	default:
		return mpcNotFound("The resource " + arn + " does not exist.")
	}
	var n int
	if err := db.QueryRowContext(q.ctx, query, q.region, id).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return mpcNotFound("The resource " + arn + " does not exist.")
	}
	return nil
}

func (q *request) mpcTags() (map[string]any, error) {
	arn, _ := q.input["ResourceArn"].(string)
	if err := q.mpcAuthorize(q.op.Name, arn); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "ListTagsForResource":
		if err := q.mpcSettled(); err != nil {
			return nil, err
		}
		if err := q.mpcResource(q.e.store.db, arn); err != nil {
			return nil, err
		}
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT key,value FROM aws_mpc_tags WHERE arn=? ORDER BY key", arn)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		tags := []any{}
		for rows.Next() {
			var key, value string
			if err := rows.Scan(&key, &value); err != nil {
				return nil, err
			}
			tags = append(tags, map[string]any{"Key": key, "Value": value})
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return map[string]any{"ResourceArn": arn, "Tags": tags}, nil
	case "TagResource":
		tags, err := mpcInputTags(q.input["Tags"], "Tags")
		if err != nil {
			return nil, err
		}
		return map[string]any{}, q.commit(func(tx *sql.Tx) error {
			if err := q.mpcSettle(tx); err != nil {
				return err
			}
			if err := q.mpcResource(tx, arn); err != nil {
				return err
			}
			return q.mpcPutTags(tx, arn, tags)
		})
	default:
		keys, _ := q.input["TagKeys"].([]any)
		return map[string]any{}, q.commit(func(tx *sql.Tx) error {
			if err := q.mpcSettle(tx); err != nil {
				return err
			}
			if err := q.mpcResource(tx, arn); err != nil {
				return err
			}
			for _, key := range keys {
				if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_mpc_tags WHERE arn=? AND key=?", arn, key); err != nil {
					return err
				}
			}
			return nil
		})
	}
}

// ---- pagination ----

// mpcScope binds a token to the request members that select and order a list.
func mpcScope(input map[string]any, members ...string) string {
	picked := map[string]any{}
	for _, member := range members {
		if value, ok := input[member]; ok {
			picked[member] = value
		}
	}
	data, _ := json.Marshal(picked)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type mpcCursor struct {
	key string
	seq int64
}

func mpcToken(op, region, scope string, c mpcCursor) string {
	return pageDigest(op, region, scope) + fmt.Sprintf("%016x", c.seq) + hex.EncodeToString([]byte(c.key))
}

func mpcAfter(token, op, region, scope string) (mpcCursor, bool) {
	if len(token) < 32 || (len(token)-32)%2 != 0 {
		return mpcCursor{}, false
	}
	seq, ok := pageAfter(token[:32], op, region, scope)
	key, err := hex.DecodeString(token[32:])
	c := mpcCursor{key: string(key), seq: seq}
	if !ok || err != nil || token != mpcToken(op, region, scope, c) {
		return mpcCursor{}, false
	}
	return c, true
}

// mpcPage orders items by (key, seq), skips those up to the token's cursor
// and returns one page and the next token.
func mpcPage[T any](q *request, items []T, cursor func(T) mpcCursor, descending bool, limit int, scope string) ([]T, string, error) {
	less := func(a, b mpcCursor) bool {
		if a.key != b.key {
			return a.key < b.key
		}
		return a.seq < b.seq
	}
	sort.SliceStable(items, func(i, j int) bool {
		if descending {
			return less(cursor(items[j]), cursor(items[i]))
		}
		return less(cursor(items[i]), cursor(items[j]))
	})
	if token, _ := q.input["NextToken"].(string); token != "" {
		after, ok := mpcAfter(token, q.op.Name, q.region, scope)
		if !ok {
			return nil, "", &fault{kind: "token", code: "ValidationException", message: "The NextToken is not valid for this request."}
		}
		start := 0
		for start < len(items) {
			c := cursor(items[start])
			if descending && less(c, after) || !descending && less(after, c) {
				break
			}
			start++
		}
		items = items[start:]
	}
	if len(items) <= limit {
		return items, "", nil
	}
	return items[:limit], mpcToken(q.op.Name, q.region, scope, cursor(items[limit-1])), nil
}

// mpcSortKey encodes a millisecond time so that strings order like numbers.
func mpcSortKey(ms int64) string { return fmt.Sprintf("%020d", ms) }
