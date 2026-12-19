package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// AWS Service Catalog products, provisioning artifacts (versions), portfolio
// access and provisioned products. Portfolios stay generic catalog rows
// (aws_catalog_resources kind portfolio), so rows written before these tables
// existed keep loading. Every other resource lives in the tables below.
const scSchema = `
CREATE TABLE IF NOT EXISTS aws_sc_products(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, view_id TEXT NOT NULL, name TEXT NOT NULL,
	document TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
	UNIQUE(region, id));
CREATE TABLE IF NOT EXISTS aws_sc_artifacts(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, product TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL,
	description TEXT NOT NULL, template_url TEXT NOT NULL, template TEXT NOT NULL,
	active INTEGER NOT NULL, guidance TEXT NOT NULL, created_ms INTEGER NOT NULL,
	UNIQUE(region, id),
	FOREIGN KEY(region, product) REFERENCES aws_sc_products(region, id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_sc_tokens(
	region TEXT NOT NULL, operation TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
	product TEXT NOT NULL, artifact TEXT NOT NULL,
	PRIMARY KEY(region, operation, token),
	FOREIGN KEY(region, product) REFERENCES aws_sc_products(region, id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_sc_principals(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	portfolio TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
	principal_arn TEXT NOT NULL, principal_type TEXT NOT NULL,
	UNIQUE(portfolio, principal_arn));
CREATE TABLE IF NOT EXISTS aws_sc_portfolio_products(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, portfolio TEXT NOT NULL REFERENCES aws_catalog_resources(arn),
	product TEXT NOT NULL, path_id TEXT NOT NULL,
	UNIQUE(portfolio, product), UNIQUE(region, path_id),
	FOREIGN KEY(region, product) REFERENCES aws_sc_products(region, id));
CREATE TABLE IF NOT EXISTS aws_sc_provisioned(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, name TEXT NOT NULL UNIQUE, owner TEXT NOT NULL,
	product TEXT NOT NULL, artifact TEXT NOT NULL, path_id TEXT NOT NULL,
	status TEXT NOT NULL, status_message TEXT NOT NULL, stack_id TEXT NOT NULL,
	token TEXT NOT NULL, fingerprint TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
	last_record TEXT NOT NULL, last_provisioning_record TEXT NOT NULL, last_success_record TEXT NOT NULL,
	UNIQUE(region, id));
CREATE TABLE IF NOT EXISTS aws_sc_records(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL, id TEXT NOT NULL, record_type TEXT NOT NULL, status TEXT NOT NULL,
	pp_id TEXT NOT NULL, pp_name TEXT NOT NULL, product TEXT NOT NULL, artifact TEXT NOT NULL,
	path_id TEXT NOT NULL, errors TEXT NOT NULL, tags TEXT NOT NULL,
	created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
	UNIQUE(region, id));
`

// Documented quotas (https://docs.aws.amazon.com/general/latest/gr/servicecatalog.html)
// and the simulator's own bounds, which are labelled as such in Bounds.
const (
	scProductsPerRegion     = 350 // "Products per region"
	scVersionsPerProduct    = 100 // "Product versions per product"
	scProductsPerPortfolio  = 150 // "Products per portfolio"
	scPrincipalsPerPortfol  = 100 // "Users, groups, and roles per portfolio"
	scPatternsPerPortfolio  = 10  // AssociatePrincipalWithPortfolio: IAM_PATTERN maximum
	scTagsPerProduct        = 20  // "Tags per product"
	scProvisionedPerRegion  = 100 // simulator limit
	scRecordsPerRegion      = 1000
	scTemplateBytes         = 51200 // simulator limit
	scDefaultPageSize       = 20    // simulator choice: the models' maximum PageSize
	scStackFailureTextBytes = 2000
)

// ServiceCatalogStacks is the trusted bridge to the local CloudFormation
// engine. Create compiles and creates a stack with the caller's policy
// snapshot and returns the stack ID; Delete deletes one by ID and succeeds
// when the stack no longer exists. A refusal by the engine is a *StackFailure.
type ServiceCatalogStacks struct {
	Validate func(body string) error
	Create   func(ctx context.Context, region, name, body string, parameters, tags map[string]string, decide func(action, resource string) string) (string, error)
	Delete   func(ctx context.Context, region, stackID string, decide func(action, resource string) string) error
}

// StackFailure is a refusal or failure reported by the local CloudFormation
// engine: its error code and message.
type StackFailure struct{ Code, Message string }

func (f *StackFailure) Error() string { return f.Code + ": " + f.Message }

// scInflight holds the provisioned products whose stack request is running in
// this process. A stored UNDER_CHANGE row that is not listed here belongs to a
// request that was interrupted (the process stopped) and is reported as ERROR.
type scInflight struct{ ids sync.Map }

var scInflightByEngine sync.Map // *Engine -> *scInflight

func (q *request) scInflight() *scInflight {
	value, _ := scInflightByEngine.LoadOrStore(q.e, &scInflight{})
	return value.(*scInflight)
}

var (
	scS3Host        = regexp.MustCompile(`^(?:([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])\.)?s3(?:[.-]([a-z]{2}(?:-[a-z]+)+-[0-9]))?\.amazonaws\.com$`)
	scBucket        = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	scIAMPrincipal  = regexp.MustCompile(`^arn:aws:iam::[0-9]{12}:(user|role|group)/[\x21-\x7e]+$`)
	scIAMPattern    = regexp.MustCompile(`^arn:aws:iam:::(user|role|group)/[\x21-\x7e]+$`)
	scArtifactSpace = regexp.MustCompile(`\s`)
)

// scHandlers holds the native handler of every bound operation; DeletePortfolio
// is native because it must refuse a portfolio that still has associations.
var scHandlers = map[string]func(*request) (map[string]any, error){
	"CreateProduct": (*request).scCreateProduct, "DescribeProductAsAdmin": (*request).scDescribeProduct, "DescribeProduct": (*request).scDescribeProduct,
	"UpdateProduct": (*request).scUpdateProduct, "DeleteProduct": (*request).scDeleteProduct, "SearchProductsAsAdmin": (*request).scSearchProducts,
	"CreateProvisioningArtifact": (*request).scCreateArtifact, "DescribeProvisioningArtifact": (*request).scDescribeArtifact,
	"ListProvisioningArtifacts": (*request).scListArtifacts, "UpdateProvisioningArtifact": (*request).scUpdateArtifact,
	"DeleteProvisioningArtifact": (*request).scDeleteArtifact, "DeletePortfolio": (*request).scDeletePortfolio,
	"AssociatePrincipalWithPortfolio": (*request).scPrincipalAssociation, "DisassociatePrincipalFromPortfolio": (*request).scPrincipalAssociation,
	"ListPrincipalsForPortfolio": (*request).scListPrincipals, "AssociateProductWithPortfolio": (*request).scProductAssociation,
	"DisassociateProductFromPortfolio": (*request).scProductAssociation, "ListPortfoliosForProduct": (*request).scListPortfoliosForProduct,
	"ListLaunchPaths": (*request).scListLaunchPaths, "ProvisionProduct": (*request).scProvision, "TerminateProvisionedProduct": (*request).scTerminate,
	"DescribeProvisionedProduct": (*request).scDescribeProvisioned, "ScanProvisionedProducts": (*request).scScanProvisioned, "DescribeRecord": (*request).scDescribeRecord,
}

func scHandle(q *request) (map[string]any, error) {
	if err := englishOnly(q.input); err != nil {
		return nil, err
	}
	out, err := scHandlers[q.op.Name](q)
	if err != nil || out == nil {
		return out, err
	}
	return q.scProject(out)
}

// scProject passes a native answer through the official output shape, so
// timestamps take their wire type and only modeled members leave.
func (q *request) scProject(output map[string]any) (map[string]any, error) {
	// The answer holds only strings, numbers, booleans, maps and slices built
	// here, so the round trip that normalizes number types cannot fail.
	raw, _ := json.Marshal(output)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, _ := enc.project(q.official.Output, normalized, 0)
	projected, _ := value.(map[string]any)
	return projected, nil
}

// scID returns prefix and 13 random lowercase letters or digits, the form of
// Service Catalog identifiers. crypto/rand.Read does not fail (Go 1.24+).
func scID(prefix string) string {
	b := make([]byte, 13)
	_, _ = rand.Read(b)
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return prefix + string(b)
}

func (q *request) scProductARN(id string) string {
	return "arn:aws:catalog:" + q.region + ":" + q.e.cfg.Account + ":product/" + id
}

func (q *request) scPortfolioARN(id string) string {
	return "arn:aws:catalog:" + q.region + ":" + q.e.cfg.Account + ":portfolio/" + id
}

func scMillis(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func scString(input map[string]any, member string) string {
	text, _ := input[member].(string)
	return text
}

// scOneOf enforces the documented "the name or ID, but not both" rule.
func scOneOf(input map[string]any, id, name string, required bool) error {
	_, hasID := input[id]
	_, hasName := input[name]
	if hasID && hasName {
		return Failure("InvalidParametersException", "Specify "+id+" or "+name+", not both.")
	}
	if required && !hasID && !hasName {
		return Failure("InvalidParametersException", "Specify "+id+" or "+name+".")
	}
	return nil
}

func scNotFound(what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: what + " was not found."}
}

// scPage reads PageSize (0 or absent means the simulator default of 20) and a
// PageToken bound to the operation, Region and scope.
func (q *request) scPage(scope string) (int, int64, error) {
	size := scDefaultPageSize
	if n, ok := q.input["PageSize"].(int64); ok && n > 0 {
		size = int(n)
	}
	after := int64(0)
	if text, ok := q.input["PageToken"].(string); ok && text != "" {
		var valid bool
		if after, valid = pageAfter(text, q.op.Name, q.region, scope); !valid {
			return 0, 0, Failure("InvalidParametersException", "The page token is not valid for this request.")
		}
	}
	return size, after, nil
}

func (q *request) scNextToken(out map[string]any, scope string, more bool, last int64) {
	if more {
		out["NextPageToken"] = pageToken(q.op.Name, q.region, scope, last)
	}
}

// scTx records the outcome of a stack request that already happened, without
// the request's cancellation, and reads the finished record in the same
// transaction so a committed outcome is never reported as a failure.
func (q *request) scTx(ctx context.Context, change func(*sql.Tx) error, record *scRecord, id string) error {
	tx, err := q.e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := change(tx); err != nil {
		return err
	}
	if *record, err = q.scRecordByID(tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- products ----

type scProduct struct {
	Seq                                                                    int64
	ID, ViewID, Name                                                       string
	Owner, Description, Distributor, SupportDescription, SupportEmail, URL string
	Tags                                                                   []scTag
	Created                                                                int64
}

type scTag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

type scProductDocument struct {
	Owner              string `json:"Owner"`
	Description        string `json:"Description,omitempty"`
	Distributor        string `json:"Distributor,omitempty"`
	SupportDescription string `json:"SupportDescription,omitempty"`
	SupportEmail       string `json:"SupportEmail,omitempty"`
	SupportURL         string `json:"SupportUrl,omitempty"`
}

const scProductColumns = "seq,id,view_id,name,document,tags,created_ms"

func scScanProduct(s scanner) (scProduct, error) {
	var p scProduct
	var document, tags string
	if err := s.Scan(&p.Seq, &p.ID, &p.ViewID, &p.Name, &document, &tags, &p.Created); err != nil {
		return p, err
	}
	var d scProductDocument
	if err := json.Unmarshal([]byte(document), &d); err != nil {
		return p, errors.New("invalid stored service catalog product")
	}
	if err := json.Unmarshal([]byte(tags), &p.Tags); err != nil {
		return p, errors.New("invalid stored service catalog product tags")
	}
	p.Owner, p.Description, p.Distributor, p.SupportDescription, p.SupportEmail, p.URL = d.Owner, d.Description, d.Distributor, d.SupportDescription, d.SupportEmail, d.SupportURL
	return p, nil
}

func (p scProduct) document() (string, string, error) {
	document, err := json.Marshal(scProductDocument{p.Owner, p.Description, p.Distributor, p.SupportDescription, p.SupportEmail, p.URL})
	if err != nil {
		return "", "", err
	}
	tags := p.Tags
	if tags == nil {
		tags = []scTag{}
	}
	encoded, err := json.Marshal(tags)
	return string(document), string(encoded), err
}

func (q *request) scProductByID(db querier, id string) (scProduct, error) {
	p, err := scScanProduct(db.QueryRow("SELECT "+scProductColumns+" FROM aws_sc_products WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, scNotFound("The product " + id)
	}
	return p, err
}

// scProductByName resolves a product name; several products may share one
// name, and such a name cannot identify a product.
func (q *request) scProductByName(db querier, name string) (scProduct, error) {
	rows, err := db.Query("SELECT "+scProductColumns+" FROM aws_sc_products WHERE region=? AND name=? ORDER BY seq LIMIT 2", q.region, name)
	if err != nil {
		return scProduct{}, err
	}
	defer rows.Close()
	var found []scProduct
	for rows.Next() {
		p, err := scScanProduct(rows)
		if err != nil {
			return p, err
		}
		found = append(found, p)
	}
	if err := rows.Err(); err != nil {
		return scProduct{}, err
	}
	switch len(found) {
	case 0:
		return scProduct{}, scNotFound("The product named " + name)
	case 1:
		return found[0], nil
	}
	return scProduct{}, Failure("InvalidParametersException", "Several products are named "+name+"; use the product ID.")
}

// scResolveProduct authorizes and reads the product named by Id or Name. The
// decision precedes any answer about whether the product exists: an unknown
// name is authorized against the account's product ARN pattern.
func (q *request) scResolveProduct(idMember, nameMember string, decide func(string) error) (scProduct, error) {
	db := q.e.store.db
	if id := scString(q.input, idMember); id != "" {
		if err := decide(q.scProductARN(id)); err != nil {
			return scProduct{}, err
		}
		return q.scProductByID(db, id)
	}
	p, err := q.scProductByName(db, scString(q.input, nameMember))
	var f *fault
	if errors.As(err, &f) && f.kind == "notfound" {
		if denied := decide(q.scProductARN("*")); denied != nil {
			return p, denied
		}
		return p, err
	}
	if err != nil {
		return p, err
	}
	if err := decide(q.scProductARN(p.ID)); err != nil {
		return scProduct{}, err
	}
	return p, nil
}

func (q *request) scViewSummary(db querier, p scProduct) (map[string]any, error) {
	summary := map[string]any{"Id": p.ViewID, "ProductId": p.ID, "Name": p.Name, "Owner": p.Owner, "Type": "CLOUD_FORMATION_TEMPLATE"}
	for member, value := range map[string]string{"ShortDescription": p.Description, "Distributor": p.Distributor, "SupportDescription": p.SupportDescription, "SupportEmail": p.SupportEmail, "SupportUrl": p.URL} {
		if value != "" {
			summary[member] = value
		}
	}
	if db != nil {
		paths, err := q.scPaths(db, p.ID)
		if err != nil {
			return nil, err
		}
		summary["HasDefaultPath"] = len(paths) == 1
	}
	return summary, nil
}

func (q *request) scViewDetail(db querier, p scProduct) (map[string]any, error) {
	summary, err := q.scViewSummary(nil, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProductViewSummary": summary, "Status": "AVAILABLE", "ProductARN": q.scProductARN(p.ID), "CreatedTime": scMillis(p.Created)}, nil
}

func scTagList(tags []scTag) []any {
	out := make([]any, 0, len(tags))
	for _, tag := range tags {
		out = append(out, map[string]any{"Key": tag.Key, "Value": tag.Value})
	}
	return out
}

// scInputTags reads a tag list; its length is already bounded by the model.
func scInputTags(input map[string]any, member string) ([]scTag, error) {
	items, _ := input[member].([]any)
	var tags []scTag
	seen := map[string]bool{}
	for _, item := range items {
		object, _ := item.(map[string]any)
		key, value := scString(object, "Key"), scString(object, "Value")
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, Failure("InvalidParametersException", "Tag keys starting with aws: are reserved.")
		}
		if seen[key] {
			return nil, Failure("InvalidParametersException", "The tag key "+key+" is repeated.")
		}
		seen[key] = true
		tags = append(tags, scTag{key, value})
	}
	return tags, nil
}

// scTemplateSource validates ProvisioningArtifactParameters. Only a
// CloudFormation template loaded from a local S3 URL is supported.
type scArtifactInput struct {
	name, description, url string
	skipValidation         bool
	bucket, key            string
}

// scPlainText refuses control characters other than tab, line feed and
// carriage return in the named text members, where text enters the store.
func scPlainText(input map[string]any, members ...string) error {
	for _, member := range members {
		text, _ := input[member].(string)
		for _, r := range text {
			if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f {
				return Failure("InvalidParametersException", member+" contains a control character.")
			}
		}
	}
	return nil
}

func (q *request) scArtifactInput(params map[string]any) (scArtifactInput, error) {
	var in scArtifactInput
	if err := scPlainText(params, "Name", "Description"); err != nil {
		return in, err
	}
	if kind, sent := params["Type"]; sent && kind != "CLOUD_FORMATION_TEMPLATE" {
		return in, Failure("InvalidParametersException", "Only provisioning artifacts of Type CLOUD_FORMATION_TEMPLATE are supported.")
	}
	in.name, in.description = scString(params, "Name"), scString(params, "Description")
	if scArtifactSpace.MatchString(in.name) {
		return in, Failure("InvalidParametersException", "Provisioning artifact names contain no spaces.")
	}
	in.skipValidation, _ = params["DisableTemplateValidation"].(bool)
	info, _ := params["Info"].(map[string]any)
	if _, imported := info["ImportFromPhysicalId"]; imported {
		return in, Failure("InvalidParametersException", "ImportFromPhysicalId is not supported; use LoadTemplateFromURL with a local S3 object.")
	}
	in.url, _ = info["LoadTemplateFromURL"].(string)
	if len(info) != 1 || in.url == "" {
		return in, Failure("InvalidParametersException", "Info must hold exactly one key, LoadTemplateFromURL.")
	}
	bucket, key, err := q.scTemplateLocation(in.url)
	if err != nil {
		return in, err
	}
	in.bucket, in.key = bucket, key
	return in, nil
}

// scTemplateLocation accepts the virtual-hosted and path-style forms of an
// Amazon S3 HTTPS URL. A Region in the host must be the request's Region.
func (q *request) scTemplateLocation(raw string) (string, string, error) {
	refuse := Failure("InvalidParametersException", "LoadTemplateFromURL must be an https:// Amazon S3 URL of an object in a local bucket of this Region; GitHub and other hosts are not reachable.")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", refuse
	}
	match := scS3Host.FindStringSubmatch(strings.ToLower(u.Hostname()))
	if match == nil || match[2] != "" && match[2] != q.region {
		return "", "", refuse
	}
	bucket, key := match[1], strings.TrimPrefix(u.Path, "/")
	if bucket == "" {
		bucket, key, _ = strings.Cut(key, "/")
	}
	if !scBucket.MatchString(bucket) || key == "" {
		return "", "", refuse
	}
	return bucket, key, nil
}

// scLoadTemplate reads and validates the template inside the writing
// transaction, so the stored copy is the object as it was at that moment.
func (q *request) scLoadTemplate(tx *sql.Tx, in scArtifactInput) (string, error) {
	if q.e.cfg.DiscoveryImportObject == nil {
		return "", Failure("InvalidParametersException", "This provider has no local S3 store to load templates from.")
	}
	data, err := q.e.cfg.DiscoveryImportObject(q.ctx, tx, q.region, in.bucket, in.key, scTemplateBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Failure("InvalidParametersException", "The template must be an existing object of at most 51,200 bytes in a local bucket of this Region.")
	}
	if err != nil {
		return "", err
	}
	body := string(data)
	if !in.skipValidation {
		stacks := q.e.cfg.ServiceCatalogStacks
		if stacks == nil || stacks.Validate == nil {
			return "", Failure("InvalidParametersException", "This provider has no local CloudFormation engine to validate templates.")
		}
		if err := stacks.Validate(body); err != nil {
			return "", Failure("InvalidParametersException", "The template is not valid: "+scClip(err.Error()))
		}
	}
	return body, nil
}

func scClip(text string) string {
	if len(text) > scStackFailureTextBytes {
		return text[:scStackFailureTextBytes]
	}
	return text
}

// scReplay answers a repeated idempotency token: the stored result for the
// same input, or InvalidParametersException for a different one.
func (q *request) scReplay(tx *sql.Tx, fp string) (string, string, bool, error) {
	token := scString(q.input, "IdempotencyToken")
	var prior, product, artifact string
	err := tx.QueryRowContext(q.ctx, "SELECT fingerprint,product,artifact FROM aws_sc_tokens WHERE region=? AND operation=? AND token=?", q.region, q.op.Name, token).Scan(&prior, &product, &artifact)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	if prior != fp {
		return "", "", false, Failure("InvalidParametersException", "The idempotency token was used with a different request.")
	}
	return product, artifact, true, nil
}

func (q *request) scCreateProduct() (map[string]any, error) {
	if err := scPlainText(q.input, "Name", "Owner", "Description", "Distributor", "SupportDescription", "SupportEmail", "SupportUrl"); err != nil {
		return nil, err
	}
	if kind := scString(q.input, "ProductType"); kind != "CLOUD_FORMATION_TEMPLATE" {
		return nil, Failure("InvalidParametersException", "Only products of ProductType CLOUD_FORMATION_TEMPLATE are supported.")
	}
	if _, sent := q.input["SourceConnection"]; sent {
		return nil, Failure("InvalidParametersException", "SourceConnection is not supported: no external repository is reachable.")
	}
	params, ok := q.input["ProvisioningArtifactParameters"].(map[string]any)
	if !ok {
		return nil, Failure("InvalidParametersException", "ProvisioningArtifactParameters is required for a CLOUD_FORMATION_TEMPLATE product.")
	}
	artifact, err := q.scArtifactInput(params)
	if err != nil {
		return nil, err
	}
	tags, err := scInputTags(q.input, "Tags")
	if err != nil {
		return nil, err
	}
	productID, viewID, artifactID := scID("prod-"), scID("prodview-"), scID("pa-")
	if err := q.authorize(q.scProductARN(productID)); err != nil {
		return nil, err
	}
	fp := fingerprint(q.input, "IdempotencyToken")
	now := q.now().UnixMilli()
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		product, replayArtifact, replay, err := q.scReplay(tx, fp)
		if err != nil {
			return err
		}
		if !replay {
			if err := q.scInsertProduct(tx, productID, viewID, artifactID, artifact, tags, now); err != nil {
				return err
			}
			product, replayArtifact = productID, artifactID
		}
		// The answer is read in the same transaction, so a committed write is never reported as failed.
		p, err := q.scProductByID(tx, product)
		if err != nil {
			return err
		}
		detail, err := q.scViewDetail(tx, p)
		if err != nil {
			return err
		}
		out = map[string]any{"ProductViewDetail": detail, "Tags": scTagList(p.Tags)}
		if first, err := q.scArtifactOf(tx, product, replayArtifact, ""); err == nil {
			out["ProvisioningArtifactDetail"] = first.detail()
		} else if f := (*fault)(nil); !errors.As(err, &f) {
			return err
		}
		return nil
	})
	return out, err
}

func (q *request) scInsertProduct(tx *sql.Tx, productID, viewID, artifactID string, artifact scArtifactInput, tags []scTag, now int64) error {
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sc_products WHERE region=?", q.region).Scan(&n); err != nil {
		return err
	}
	if n >= scProductsPerRegion {
		return Failure("LimitExceededException", "At most 350 products exist per Region.")
	}
	body, err := q.scLoadTemplate(tx, artifact)
	if err != nil {
		return err
	}
	p := scProduct{ID: productID, ViewID: viewID, Name: scString(q.input, "Name"), Owner: scString(q.input, "Owner"), Description: scString(q.input, "Description"),
		Distributor: scString(q.input, "Distributor"), SupportDescription: scString(q.input, "SupportDescription"), SupportEmail: scString(q.input, "SupportEmail"), URL: scString(q.input, "SupportUrl"), Tags: tags}
	document, encodedTags, err := p.document()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_sc_products(region,id,view_id,name,document,tags,created_ms) VALUES(?,?,?,?,?,?,?)", q.region, p.ID, p.ViewID, p.Name, document, encodedTags, now); err != nil {
		return err
	}
	if err := q.scInsertArtifact(tx, productID, artifactID, artifact, body, now); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_sc_tokens VALUES(?,?,?,?,?,?)", q.region, q.op.Name, scString(q.input, "IdempotencyToken"), q.scFingerprint(), productID, artifactID)
	return err
}

func (q *request) scFingerprint() string { return fingerprint(q.input, "IdempotencyToken") }

func (q *request) scDescribeProduct() (map[string]any, error) {
	if _, sent := q.input["SourcePortfolioId"]; sent {
		return nil, Failure("InvalidParametersException", "SourcePortfolioId is not supported: portfolio sharing is not implemented.")
	}
	if err := scOneOf(q.input, "Id", "Name", true); err != nil {
		return nil, err
	}
	p, err := q.scResolveProduct("Id", "Name", q.authorize)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	artifacts, err := q.scArtifacts(db, p.ID)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "DescribeProduct" {
		paths, err := q.scPaths(db, p.ID)
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			return nil, scNotFound("The product " + p.ID)
		}
		summary, err := q.scViewSummary(db, p)
		if err != nil {
			return nil, err
		}
		visible, launch := []any{}, []any{}
		for _, a := range artifacts {
			if a.Active {
				item := map[string]any{"Id": a.ID, "CreatedTime": scMillis(a.Created), "Guidance": a.Guidance}
				if a.Name != "" {
					item["Name"] = a.Name
				}
				if a.Description != "" {
					item["Description"] = a.Description
				}
				visible = append(visible, item)
			}
		}
		for _, path := range paths {
			launch = append(launch, map[string]any{"Id": path.ID, "Name": path.Name})
		}
		return map[string]any{"ProductViewSummary": summary, "ProvisioningArtifacts": visible, "Budgets": []any{}, "LaunchPaths": launch}, nil
	}
	detail, err := q.scViewDetail(db, p)
	if err != nil {
		return nil, err
	}
	summaries := []any{}
	for _, a := range artifacts {
		item := map[string]any{"Id": a.ID, "CreatedTime": scMillis(a.Created)}
		if a.Name != "" {
			item["Name"] = a.Name
		}
		if a.Description != "" {
			item["Description"] = a.Description
		}
		summaries = append(summaries, item)
	}
	return map[string]any{"ProductViewDetail": detail, "ProvisioningArtifactSummaries": summaries, "Tags": scTagList(p.Tags), "TagOptions": []any{}, "Budgets": []any{}}, nil
}

func (q *request) scUpdateProduct() (map[string]any, error) {
	if err := scPlainText(q.input, "Name", "Owner", "Description", "Distributor", "SupportDescription", "SupportEmail", "SupportUrl"); err != nil {
		return nil, err
	}
	if _, sent := q.input["SourceConnection"]; sent {
		return nil, Failure("InvalidParametersException", "SourceConnection is not supported: no external repository is reachable.")
	}
	id := scString(q.input, "Id")
	if err := q.authorize(q.scProductARN(id)); err != nil {
		return nil, err
	}
	add, err := scInputTags(q.input, "AddTags")
	if err != nil {
		return nil, err
	}
	remove, _ := q.input["RemoveTags"].([]any)
	var p scProduct
	err = q.commit(func(tx *sql.Tx) error {
		var err error
		if p, err = q.scProductByID(tx, id); err != nil {
			return err
		}
		for member, field := range map[string]*string{"Name": &p.Name, "Owner": &p.Owner, "Description": &p.Description, "Distributor": &p.Distributor, "SupportDescription": &p.SupportDescription, "SupportEmail": &p.SupportEmail, "SupportUrl": &p.URL} {
			if value, sent := q.input[member].(string); sent {
				*field = value
			}
		}
		p.Tags = slices.DeleteFunc(p.Tags, func(tag scTag) bool { return slices.Contains(remove, any(tag.Key)) })
		for _, tag := range add {
			if i := slices.IndexFunc(p.Tags, func(old scTag) bool { return old.Key == tag.Key }); i >= 0 {
				p.Tags[i] = tag
			} else {
				p.Tags = append(p.Tags, tag)
			}
		}
		if len(p.Tags) > scTagsPerProduct {
			return Failure("InvalidParametersException", "A product holds at most 20 tags.")
		}
		document, tags, err := p.document()
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_sc_products SET name=?,document=?,tags=? WHERE seq=?", p.Name, document, tags, p.Seq))
	})
	if err != nil {
		return nil, err
	}
	detail, err := q.scViewDetail(q.e.store.db, p)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProductViewDetail": detail, "Tags": scTagList(p.Tags)}, nil
}

func (q *request) scDeleteProduct() (map[string]any, error) {
	id := scString(q.input, "Id")
	if err := q.authorize(q.scProductARN(id)); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		p, err := q.scProductByID(tx, id)
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sc_portfolio_products WHERE region=? AND product=?", q.region, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return &fault{kind: "dependents", code: "ResourceInUseException", message: "The product is associated with a portfolio; disassociate it first."}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_sc_products WHERE seq=?", p.Seq))
	})
}

func (q *request) scSearchProducts() (map[string]any, error) {
	for _, member := range []string{"Filters", "SortBy", "SortOrder"} {
		if _, sent := q.input[member]; sent {
			return nil, Failure("InvalidParametersException", member+" is not supported; products are listed in creation order.")
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	portfolio := scString(q.input, "PortfolioId")
	size, after, err := q.scPage(portfolio)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	query, args := "SELECT "+scProductColumns+" FROM aws_sc_products WHERE region=? AND seq>? ORDER BY seq LIMIT ?", []any{q.region, after, size + 1}
	if portfolio != "" {
		if _, err := q.scPortfolio(db, portfolio); err != nil {
			return nil, err
		}
		query = "SELECT " + scProductColumns + " FROM aws_sc_products p WHERE region=? AND seq>? AND EXISTS(SELECT 1 FROM aws_sc_portfolio_products a WHERE a.portfolio=? AND a.product=p.id) ORDER BY seq LIMIT ?"
		args = []any{q.region, after, q.scPortfolioARN(portfolio), size + 1}
	}
	products, err := scQueryProducts(db, query, args...)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	details := []any{}
	for i, p := range products {
		if i == size {
			q.scNextToken(out, portfolio, true, products[i-1].Seq)
			break
		}
		detail, err := q.scViewDetail(db, p)
		if err != nil {
			return nil, err
		}
		details = append(details, detail)
	}
	out["ProductViewDetails"] = details
	return out, nil
}

func scQueryProducts(db querier, query string, args ...any) ([]scProduct, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scProduct
	for rows.Next() {
		p, err := scScanProduct(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- provisioning artifacts ----

type scArtifact struct {
	Seq                                       int64
	Product, ID, Name, Description, URL, Body string
	Active                                    bool
	Guidance                                  string
	Created                                   int64
}

const scArtifactColumns = "seq,product,id,name,description,template_url,template,active,guidance,created_ms"

func scScanArtifact(s scanner) (scArtifact, error) {
	var a scArtifact
	err := s.Scan(&a.Seq, &a.Product, &a.ID, &a.Name, &a.Description, &a.URL, &a.Body, &a.Active, &a.Guidance, &a.Created)
	if err == nil && a.Guidance != "DEFAULT" && a.Guidance != "DEPRECATED" {
		err = errors.New("invalid stored provisioning artifact guidance")
	}
	return a, err
}

func (a scArtifact) detail() map[string]any {
	out := map[string]any{"Id": a.ID, "Type": "CLOUD_FORMATION_TEMPLATE", "CreatedTime": scMillis(a.Created), "Active": a.Active, "Guidance": a.Guidance}
	if a.Name != "" {
		out["Name"] = a.Name
	}
	if a.Description != "" {
		out["Description"] = a.Description
	}
	return out
}

func (q *request) scInsertArtifact(tx *sql.Tx, product, id string, in scArtifactInput, body string, now int64) error {
	var n int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sc_artifacts WHERE region=? AND product=?", q.region, product).Scan(&n); err != nil {
		return err
	}
	if n >= scVersionsPerProduct {
		return Failure("LimitExceededException", "At most 100 provisioning artifacts exist per product.")
	}
	_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_sc_artifacts(region,product,id,name,description,template_url,template,active,guidance,created_ms) VALUES(?,?,?,?,?,?,?,1,'DEFAULT',?)",
		q.region, product, id, in.name, in.description, in.url, body, now)
	return err
}

func (q *request) scArtifacts(db querier, product string) ([]scArtifact, error) {
	rows, err := db.Query("SELECT "+scArtifactColumns+" FROM aws_sc_artifacts WHERE region=? AND product=? ORDER BY seq", q.region, product)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scArtifact
	for rows.Next() {
		a, err := scScanArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// scArtifactOf resolves an artifact of a product by ID or by a unique name.
func (q *request) scArtifactOf(db querier, product, id, name string) (scArtifact, error) {
	all, err := q.scArtifacts(db, product)
	if err != nil {
		return scArtifact{}, err
	}
	var found []scArtifact
	for _, a := range all {
		if id != "" && a.ID == id || id == "" && a.Name == name {
			found = append(found, a)
		}
	}
	switch len(found) {
	case 0:
		return scArtifact{}, scNotFound("The provisioning artifact")
	case 1:
		return found[0], nil
	}
	return scArtifact{}, Failure("InvalidParametersException", "Several provisioning artifacts are named "+name+"; use the ID.")
}

func (q *request) scCreateArtifact() (map[string]any, error) {
	params, _ := q.input["Parameters"].(map[string]any)
	in, err := q.scArtifactInput(params)
	if err != nil {
		return nil, err
	}
	product := scString(q.input, "ProductId")
	if err := q.authorize(q.scProductARN(product)); err != nil {
		return nil, err
	}
	id := scID("pa-")
	fp := fingerprint(q.input, "IdempotencyToken")
	var a scArtifact
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.scProductByID(tx, product); err != nil {
			return err
		}
		replayProduct, replayArtifact, replay, err := q.scReplay(tx, fp)
		if err != nil {
			return err
		}
		if replay && replayProduct != product {
			return Failure("InvalidParametersException", "The idempotency token was used with a different request.")
		}
		if replay {
			id = replayArtifact
		} else {
			body, err := q.scLoadTemplate(tx, in)
			if err != nil {
				return err
			}
			if err := q.scInsertArtifact(tx, product, id, in, body, q.now().UnixMilli()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_sc_tokens VALUES(?,?,?,?,?,?)", q.region, q.op.Name, scString(q.input, "IdempotencyToken"), fp, product, id); err != nil {
				return err
			}
		}
		a, err = q.scArtifactOf(tx, product, id, "")
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProvisioningArtifactDetail": a.detail(), "Info": map[string]any{"TemplateUrl": a.URL}, "Status": "AVAILABLE"}, nil
}

func (q *request) scDescribeArtifact() (map[string]any, error) {
	if include, _ := q.input["IncludeProvisioningArtifactParameters"].(bool); include {
		return nil, Failure("InvalidParametersException", "IncludeProvisioningArtifactParameters is not supported.")
	}
	if err := scOneOf(q.input, "ProductId", "ProductName", true); err != nil {
		return nil, err
	}
	if err := scOneOf(q.input, "ProvisioningArtifactId", "ProvisioningArtifactName", true); err != nil {
		return nil, err
	}
	p, err := q.scResolveProduct("ProductId", "ProductName", q.authorize)
	if err != nil {
		return nil, err
	}
	a, err := q.scArtifactOf(q.e.store.db, p.ID, scString(q.input, "ProvisioningArtifactId"), scString(q.input, "ProvisioningArtifactName"))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ProvisioningArtifactDetail": a.detail(), "Status": "AVAILABLE"}
	if verbose, _ := q.input["Verbose"].(bool); verbose {
		out["Info"] = map[string]any{"TemplateUrl": a.URL}
	}
	return out, nil
}

func (q *request) scListArtifacts() (map[string]any, error) {
	product := scString(q.input, "ProductId")
	if err := q.authorize(q.scProductARN(product)); err != nil {
		return nil, err
	}
	db := q.e.store.db
	if _, err := q.scProductByID(db, product); err != nil {
		return nil, err
	}
	artifacts, err := q.scArtifacts(db, product)
	if err != nil {
		return nil, err
	}
	details := []any{}
	for _, a := range artifacts {
		details = append(details, a.detail())
	}
	return map[string]any{"ProvisioningArtifactDetails": details}, nil
}

func (q *request) scUpdateArtifact() (map[string]any, error) {
	product, id := scString(q.input, "ProductId"), scString(q.input, "ProvisioningArtifactId")
	if err := scPlainText(q.input, "Name", "Description"); err != nil {
		return nil, err
	}
	if name := scString(q.input, "Name"); scArtifactSpace.MatchString(name) {
		return nil, Failure("InvalidParametersException", "Provisioning artifact names contain no spaces.")
	}
	if err := q.authorize(q.scProductARN(product)); err != nil {
		return nil, err
	}
	var a scArtifact
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := q.scProductByID(tx, product); err != nil {
			return err
		}
		var err error
		if a, err = q.scArtifactOf(tx, product, id, ""); err != nil {
			return err
		}
		if name, sent := q.input["Name"].(string); sent {
			a.Name = name
		}
		if description, sent := q.input["Description"].(string); sent {
			a.Description = description
		}
		if active, sent := q.input["Active"].(bool); sent {
			a.Active = active
		}
		if guidance, sent := q.input["Guidance"].(string); sent {
			a.Guidance = guidance
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_sc_artifacts SET name=?,description=?,active=?,guidance=? WHERE seq=?", a.Name, a.Description, a.Active, a.Guidance, a.Seq))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ProvisioningArtifactDetail": a.detail(), "Info": map[string]any{"TemplateUrl": a.URL}, "Status": "AVAILABLE"}, nil
}

func (q *request) scDeleteArtifact() (map[string]any, error) {
	product, id := scString(q.input, "ProductId"), scString(q.input, "ProvisioningArtifactId")
	if err := q.authorize(q.scProductARN(product)); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if _, err := q.scProductByID(tx, product); err != nil {
			return err
		}
		a, err := q.scArtifactOf(tx, product, id, "")
		if err != nil {
			return err
		}
		var n int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_sc_artifacts WHERE region=? AND product=?", q.region, product).Scan(&n); err != nil {
			return err
		}
		if n <= 1 {
			return Failure("InvalidParametersException", "A product keeps at least one provisioning artifact; the last one cannot be deleted.")
		}
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_sc_tokens WHERE region=? AND product=? AND artifact=?", q.region, product, a.ID); err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_sc_artifacts WHERE seq=?", a.Seq))
	})
}
