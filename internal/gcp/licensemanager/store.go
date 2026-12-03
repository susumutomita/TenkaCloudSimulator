package licensemanager

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Config is supplied by the trusted host. Product IDs are local catalogue enrollments.
type Config struct {
	Project, Number, Owner string
	Enable                 bool
	Products               []string
	Subject                func(context.Context) (string, bool)
	Now                    func() time.Time
}
type Engine struct {
	db       *sql.DB
	cfg      Config
	key      []byte
	products []string
	enabled  bool
}

const schema = `
CREATE TABLE IF NOT EXISTS gcp_lm_projects(project TEXT PRIMARY KEY, number TEXT NOT NULL, owner TEXT NOT NULL, page_key BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS gcp_lm_products(project TEXT NOT NULL REFERENCES gcp_lm_projects(project), product TEXT NOT NULL, PRIMARY KEY(project,product));
CREATE TABLE IF NOT EXISTS gcp_lm_configurations(name TEXT PRIMARY KEY, scope TEXT NOT NULL, product TEXT NOT NULL, month TEXT NOT NULL, doc BLOB NOT NULL, UNIQUE(scope,product));
CREATE TABLE IF NOT EXISTS gcp_lm_operations(name TEXT PRIMARY KEY, scope TEXT NOT NULL, target TEXT NOT NULL, verb TEXT NOT NULL, created TEXT NOT NULL, ended TEXT NOT NULL DEFAULT '', result BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS gcp_lm_hidden_operations(name TEXT PRIMARY KEY REFERENCES gcp_lm_operations(name) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS gcp_lm_scoped_operations ON gcp_lm_operations(scope,name);
CREATE TABLE IF NOT EXISTS gcp_lm_requests(scope TEXT NOT NULL, request_id TEXT NOT NULL, fingerprint TEXT NOT NULL, op TEXT NOT NULL, retain_until INTEGER NOT NULL, PRIMARY KEY(scope,request_id));
CREATE INDEX IF NOT EXISTS gcp_lm_request_operation ON gcp_lm_requests(op,retain_until);
CREATE INDEX IF NOT EXISTS gcp_lm_request_expiration ON gcp_lm_requests(scope,retain_until);`

// New binds the project and recovers publication of any operation whose resource transaction finished before shutdown.
func New(db *sql.DB, cfg Config) (*Engine, error) {
	if db == nil || !idPattern.MatchString(cfg.Project) || cfg.Number == "" || cfg.Owner == "" || cfg.Subject == nil {
		return nil, errors.New("License Manager requires a configured project and trusted owner")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if len(cfg.Products) > 15 || (!cfg.Enable && len(cfg.Products) > 0) {
		return nil, errors.New("enable License Manager before enrolling up to 15 additional product IDs")
	}
	for _, p := range cfg.Products {
		if !idPattern.MatchString(p) {
			return nil, errors.New("invalid License Manager product ID")
		}
	}
	e := &Engine{db: db, cfg: cfg}
	if !cfg.Enable {
		// The default simulator leaves an unenrolled database untouched.
		var exists int
		if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='gcp_lm_projects'").Scan(&exists); err != nil {
			return nil, err
		}
		if exists == 0 {
			return e, nil
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(schema); err != nil {
		return nil, err
	}
	if cfg.Enable {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("INSERT INTO gcp_lm_projects(project,number,owner,page_key) VALUES(?,?,?,?) ON CONFLICT(project) DO NOTHING", cfg.Project, cfg.Number, cfg.Owner, key); err != nil {
			return nil, err
		}
	}
	var number, owner string
	err = tx.QueryRow("SELECT number,owner,page_key FROM gcp_lm_projects WHERE project=?", cfg.Project).Scan(&number, &owner, &e.key)
	if errors.Is(err, sql.ErrNoRows) {
		return e, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if number != cfg.Number || owner != cfg.Owner || len(e.key) != 32 {
		return nil, errors.New("License Manager project owner or number differs from its stored binding")
	}
	e.enabled = true
	if cfg.Enable {
		for _, p := range append([]string{"office-2021"}, cfg.Products...) {
			if _, err = tx.Exec("INSERT INTO gcp_lm_products VALUES(?,?) ON CONFLICT DO NOTHING", cfg.Project, p); err != nil {
				return nil, err
			}
		}
	}
	rows, err := tx.Query("SELECT product FROM gcp_lm_products WHERE project=? ORDER BY product", cfg.Project)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p string
		if err = rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		e.products = append(e.products, p)
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(e.products) > 16 {
		return nil, errors.New("at most 16 local License Manager products may be enrolled per project")
	}
	if _, err := tx.Exec("UPDATE gcp_lm_operations SET ended=max(created,?) WHERE ended='' AND scope LIKE ?", stamp(cfg.Now()), "projects/"+cfg.Project+"/locations/%"); err != nil {
		return nil, err
	}
	return e, tx.Commit()
}
func (e *Engine) Products() []string { return slices.Clone(e.products) }
func (e *Engine) Enabled() bool      { return e.enabled }
func full(scope, id string) string   { return scope + "/configurations/" + id }

func (e *Engine) read(tx *sql.Tx, name string) (Configuration, error) {
	var c Configuration
	var raw []byte
	var month string
	err := tx.QueryRow("SELECT doc,month FROM gcp_lm_configurations WHERE name=?", name).Scan(&raw, &month)
	if errors.Is(err, sql.ErrNoRows) {
		return c, missing()
	}
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(raw, &c); err != nil {
		return c, err
	}
	if c.Name != name || c.State != "STATE_ACTIVE" || c.LicenseType != perUser || strings.TrimSpace(c.DisplayName) == "" ||
		!strings.HasPrefix(c.Product, strings.Split(name, "/configurations/")[0]+"/products/") || c.Current.UserCountBilling.UserCount < 1 || c.Current.UserCountBilling.UserCount > 5000 || c.Next.UserCountBilling.UserCount < 1 || c.Next.UserCountBilling.UserCount > 5000 {
		return c, errors.New("invalid stored license configuration")
	}
	if _, err = time.Parse("2006-01", month); err != nil {
		return c, err
	}
	if _, err = time.Parse(time.RFC3339Nano, c.CreateTime); err != nil {
		return c, err
	}
	if _, err = time.Parse(time.RFC3339Nano, c.UpdateTime); err != nil {
		return c, err
	}
	if e.cfg.Now().UTC().Format("2006-01") > month {
		c.Current = c.Next
	}
	return c, nil
}
func (e *Engine) creation(scope, name string, v input, now string) (Configuration, error) {
	var c Configuration
	if v.Name != nil && *v.Name != name {
		return c, invalid("The supplied configuration name must match the requested resource.")
	}
	if v.DisplayName == nil || v.Product == nil || v.LicenseType == nil || v.Current == nil || v.Next == nil || *v.Current != *v.Next {
		return c, invalid("Create requires a displayName, product, licenseType and equal initial current and next license counts.")
	}
	prefix := scope + "/products/"
	if !strings.HasPrefix(*v.Product, prefix) || !slices.Contains(e.products, strings.TrimPrefix(*v.Product, prefix)) {
		return c, invalid("The product must be enrolled in this local project and region.")
	}
	return Configuration{Name: name, DisplayName: *v.DisplayName, Product: *v.Product, LicenseType: *v.LicenseType, Current: *v.Current, Next: *v.Next, Labels: v.Labels, CreateTime: now, UpdateTime: now, State: "STATE_ACTIVE"}, nil
}
func apply(c Configuration, v input, mask string) (Configuration, error) {
	if v.Name != nil && *v.Name != c.Name {
		return c, invalid("The resource name must match the request path.")
	}
	if v.Product != nil && *v.Product != c.Product || v.LicenseType != nil && *v.LicenseType != c.LicenseType {
		return c, invalid("The product and license type are immutable.")
	}
	if mask == "" || mask == "*" {
		if v.DisplayName == nil || v.Product == nil || v.LicenseType == nil || v.Current == nil || v.Next == nil {
			return c, invalid("Supply all writable configuration fields for a full update.")
		}
		mask = "displayName,labels,currentBillingInfo,nextBillingInfo"
	}
	seen := map[string]bool{}
	for _, p := range strings.Split(mask, ",") {
		if seen[p] {
			return c, invalid("The update mask repeats a field.")
		}
		seen[p] = true
		switch p {
		case "displayName":
			if v.DisplayName == nil {
				return c, invalid("displayName is required by the mask.")
			}
			c.DisplayName = *v.DisplayName
		case "labels":
			c.Labels = v.Labels
		case "currentBillingInfo", "currentBillingInfo.userCountBilling.userCount":
			if v.Current == nil || v.Current.UserCountBilling.UserCount < c.Current.UserCountBilling.UserCount {
				return c, invalid("Current license counts cannot decrease within a month.")
			}
			c.Current = *v.Current
		case "nextBillingInfo", "nextBillingInfo.userCountBilling.userCount":
			if v.Next == nil {
				return c, invalid("The next count is required by the mask.")
			}
			c.Next = *v.Next
		default:
			return c, invalid("The update mask contains an unsupported or immutable field.")
		}
	}
	if c.Next.UserCountBilling.UserCount > c.Current.UserCountBilling.UserCount {
		c.Current = c.Next
	}
	return c, nil
}

type opRow struct {
	name, scope, target, verb, created, ended string
	result                                    json.RawMessage
}

func readOp(tx *sql.Tx, name string) (opRow, error) {
	var op opRow
	err := tx.QueryRow("SELECT name,scope,target,verb,created,ended,result FROM gcp_lm_operations WHERE name=?", name).Scan(&op.name, &op.scope, &op.target, &op.verb, &op.created, &op.ended, &op.result)
	if errors.Is(err, sql.ErrNoRows) {
		return op, missing()
	}
	if err != nil {
		return op, err
	}
	if !strings.HasPrefix(op.name, op.scope+"/operations/") || !strings.HasPrefix(op.target, op.scope+"/configurations/") {
		return op, errors.New("corrupt operation scope")
	}
	var result struct {
		Type string `json:"@type"`
		Name string `json:"name"`
	}
	if err = json.Unmarshal(op.result, &result); err != nil {
		return op, err
	}
	if op.verb == "delete" {
		if result.Type != "type.googleapis.com/google.protobuf.Empty" || result.Name != "" {
			return op, errors.New("corrupt deletion result")
		}
	} else if (op.verb != "create" && op.verb != "update") || result.Type != protobuf+"Configuration" || result.Name != op.target {
		return op, errors.New("corrupt configuration result")
	}
	return op, nil
}

// requireState checks the committed effect while every participant still belongs to
// the same transaction. SQLite may accept a statement without retaining its row.
func requireState(tx *sql.Tx, query string, args ...any) error {
	var ok bool
	if err := tx.QueryRow(query, args...).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("license manager transaction did not retain its expected state")
	}
	return nil
}

func (o opRow) verify(tx *sql.Tx, hidden bool) error {
	return requireState(tx, `SELECT EXISTS(
		SELECT 1 FROM gcp_lm_operations
		WHERE name=? AND scope=? AND target=? AND verb=? AND created=? AND ended=? AND result=?
		AND EXISTS(SELECT 1 FROM gcp_lm_hidden_operations WHERE name=?)=?
	)`, o.name, o.scope, o.target, o.verb, o.created, o.ended, o.result, o.name, hidden)
}

type retryReceipt struct {
	scope, id, fingerprint string
	until                  int64
}

func retainedRequests(tx *sql.Tx, name string, now int64) ([]retryReceipt, error) {
	rows, err := tx.Query(`SELECT scope,request_id,fingerprint,retain_until
		FROM gcp_lm_requests WHERE op=? AND retain_until>? ORDER BY scope,request_id`, name, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var receipts []retryReceipt
	for rows.Next() {
		var r retryReceipt
		if err := rows.Scan(&r.scope, &r.id, &r.fingerprint, &r.until); err != nil {
			return nil, err
		}
		receipts = append(receipts, r)
	}
	return receipts, rows.Err()
}

// A retained request owns the immutable result even after its public handle is hidden.
func forgetOperation(tx *sql.Tx, op opRow, now int64, receipts []retryReceipt) error {
	if len(receipts) == 0 {
		if _, err := tx.Exec("DELETE FROM gcp_lm_operations WHERE name=?", op.name); err != nil {
			return err
		}
		return requireState(tx, "SELECT NOT EXISTS(SELECT 1 FROM gcp_lm_operations WHERE name=?)", op.name)
	}
	if _, err := tx.Exec("INSERT INTO gcp_lm_hidden_operations(name) VALUES(?)", op.name); err != nil {
		return err
	}
	if err := op.verify(tx, true); err != nil {
		return err
	}
	actual, err := retainedRequests(tx, op.name, now)
	if err != nil {
		return err
	}
	if !slices.Equal(receipts, actual) {
		return errors.New("retained license manager request changed when forgetting operation")
	}
	return nil
}

func (o opRow) wire() map[string]any {
	meta := map[string]any{"@type": protobuf + "OperationMetadata", "createTime": o.created, "target": o.target, "verb": o.verb, "apiVersion": "v1"}
	out := map[string]any{"name": o.name, "metadata": meta, "done": o.ended != ""}
	if o.ended != "" {
		meta["endTime"] = o.ended
		out["response"] = o.result
	}
	return out
}
func (e *Engine) mutate(tx *sql.Tx, scope, id, verb, mask, requestID string, v input) (opRow, error) {
	var empty opRow
	target := full(scope, id)
	now := e.cfg.Now().UTC()
	fingerprintInput, err := json.Marshal([]any{target, verb, mask, v})
	if err != nil {
		return empty, err
	}
	fingerprint := sha256.Sum256(fingerprintInput)
	sum := hex.EncodeToString(fingerprint[:])
	if _, err := tx.Exec("DELETE FROM gcp_lm_requests WHERE scope=? AND retain_until<=?", scope, now.Unix()); err != nil {
		return empty, err
	}
	if _, err := tx.Exec("DELETE FROM gcp_lm_operations WHERE scope=? AND name IN (SELECT name FROM gcp_lm_hidden_operations) AND NOT EXISTS (SELECT 1 FROM gcp_lm_requests r WHERE r.op=gcp_lm_operations.name)", scope); err != nil {
		return empty, err
	}
	if requestID != "" {
		if !reqID.MatchString(requestID) {
			return empty, invalid("requestId must be a nonzero UUIDv4.")
		}
		requestID = strings.ToLower(requestID)
		var old, op string
		err = tx.QueryRow("SELECT fingerprint,op FROM gcp_lm_requests WHERE scope=? AND request_id=?", scope, requestID).Scan(&old, &op)
		if err == nil {
			if old != sum {
				return empty, invalid("requestId was already used for different input.")
			}
			return readOp(tx, op)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return empty, err
		}
		var recent int
		if err := tx.QueryRow("SELECT count(*) FROM gcp_lm_requests WHERE scope=?", scope).Scan(&recent); err != nil {
			return empty, err
		}
		if recent >= 1024 {
			return empty, &fault{429, "RESOURCE_EXHAUSTED", "The local hourly request receipt limit was reached."}
		}
	}
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM gcp_lm_operations WHERE scope=? AND name NOT IN (SELECT name FROM gcp_lm_hidden_operations)", scope).Scan(&count); err != nil {
		return empty, err
	}
	if count >= 256 {
		return empty, &fault{429, "RESOURCE_EXHAUSTED", "Remove completed regional operations before submitting another mutation."}
	}
	var c Configuration
	if verb == "create" {
		c, err = e.creation(scope, target, v, stamp(now))
	} else {
		c, err = e.read(tx, target)
	}
	if err != nil {
		return empty, err
	}
	if verb == "update" {
		c, err = apply(c, v, mask)
		if err != nil {
			return empty, err
		}
		c.UpdateTime = stamp(now)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return empty, err
	}
	switch verb {
	case "create":
		var n int
		if err = tx.QueryRow("SELECT count(*) FROM gcp_lm_configurations WHERE name=? OR (scope=? AND product=?)", target, scope, c.Product).Scan(&n); err != nil {
			return empty, err
		}
		if n != 0 {
			return empty, exists()
		}
		_, err = tx.Exec("INSERT INTO gcp_lm_configurations VALUES(?,?,?,?,?)", target, scope, c.Product, now.Format("2006-01"), raw)
	case "update":
		_, err = tx.Exec("UPDATE gcp_lm_configurations SET doc=?,month=? WHERE name=?", raw, now.Format("2006-01"), target)
	case "delete":
		_, err = tx.Exec("DELETE FROM gcp_lm_configurations WHERE name=?", target)
	}
	if err != nil {
		return empty, err
	}
	response := map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}
	if verb != "delete" {
		if err = json.Unmarshal(raw, &response); err != nil {
			return empty, err
		}
		response["@type"] = protobuf + "Configuration"
	}
	result, err := json.Marshal(response)
	if err != nil {
		return empty, err
	}
	random := make([]byte, 16)
	if _, err = rand.Read(random); err != nil {
		return empty, err
	}
	op := opRow{name: scope + "/operations/op-" + hex.EncodeToString(random), scope: scope, target: target, verb: verb, created: stamp(now), result: result}
	if _, err = tx.Exec("INSERT INTO gcp_lm_operations(name,scope,target,verb,created,result) VALUES(?,?,?,?,?,?)", op.name, scope, target, verb, op.created, op.result); err != nil {
		return empty, err
	}
	if requestID != "" {
		if _, err = tx.Exec("INSERT INTO gcp_lm_requests VALUES(?,?,?,?,?)", scope, requestID, sum, op.name, now.Add(time.Hour).Unix()); err != nil {
			return empty, err
		}
	}
	// Check after the final receipt write so a late failure rolls back all three effects.
	if err := op.verify(tx, false); err != nil {
		return empty, err
	}
	if verb == "delete" {
		err = requireState(tx, "SELECT NOT EXISTS(SELECT 1 FROM gcp_lm_configurations WHERE name=?)", target)
	} else {
		err = requireState(tx, `SELECT EXISTS(SELECT 1 FROM gcp_lm_configurations
			WHERE name=? AND scope=? AND product=? AND month=? AND doc=?)`, target, scope, c.Product, now.Format("2006-01"), raw)
	}
	if err != nil {
		return empty, err
	}
	if requestID != "" {
		err = requireState(tx, `SELECT EXISTS(SELECT 1 FROM gcp_lm_requests
			WHERE scope=? AND request_id=? AND fingerprint=? AND op=? AND retain_until=?)`, scope, requestID, sum, op.name, now.Add(time.Hour).Unix())
	}
	return op, err
}
