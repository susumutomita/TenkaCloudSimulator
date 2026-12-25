package firestore

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Limits of transactions. The times are those of Firestore, the rest are local.
const (
	transactionTime = 270 * time.Second
	transactionIdle = 60 * time.Second
	maxTransactions = 50
	maxReadSet      = 256 << 10 // bytes that a transaction holds to know what it read
	maxScopes       = 50        // different collections that it reads with queries
	readBytes       = 64        // what an entry takes besides its path
	transactionID   = 16        // bytes
)

// transaction is what one of the open transactions has read. It locks nothing.
// Each request in it, its commit included, first checks that all it read before
// is still the same, and otherwise aborts it. So all that a transaction reads
// belongs to one moment, and its writes take effect as if nothing else had
// happened since its first read. Transactions end with the process.
type transaction struct {
	sync.Mutex
	database, uid string // the uid of the database, once a request has seen it
	readOnly      bool
	began, used   time.Time
	stamp         int64            // of the database when the reads were last known to be the same
	documents     map[string]int64 // the update times by path, 0 for none
	scopes        []version
	bytes         int
}

type transactionOptions struct {
	ReadOnly  *struct{} `json:"readOnly"`
	ReadWrite *struct {
		RetryTransaction rest.Bytes      `json:"retryTransaction"`
		ConcurrencyMode  json.RawMessage `json:"concurrencyMode"`
	} `json:"readWrite"`
}

// begin opens a transaction. byDefault says whether one without options only reads.
func (e *Engine) begin(q *rest.Request, o transactionOptions, byDefault bool) (rest.Bytes, *transaction, error) {
	t := &transaction{database: q.IDs[0], began: q.Now, used: q.Now, readOnly: o.ReadOnly != nil || byDefault && o.ReadWrite == nil, documents: map[string]int64{}}
	if o.ReadOnly != nil && o.ReadWrite != nil {
		return nil, nil, rest.Invalid("The options of a transaction must hold either readOnly or readWrite.")
	}
	if o.ReadWrite != nil {
		mode, err := rest.Enum(o.ReadWrite.ConcurrencyMode, "concurrencyMode", []string{"CONCURRENCY_MODE_UNSPECIFIED", "OPTIMISTIC", "PESSIMISTIC"})
		if err != nil {
			return nil, nil, err
		}
		if mode == "PESSIMISTIC" {
			return nil, nil, rest.Invalid("The simulator does not lock documents. Leave concurrencyMode out or use OPTIMISTIC: a commit is ABORTED when a document that the transaction read has changed.")
		}
	}
	e.transactions.Lock()
	defer e.transactions.Unlock()
	for id, other := range e.open {
		if other.ended(q.Now) {
			delete(e.open, id)
		}
	}
	if len(e.open) >= maxTransactions {
		return nil, nil, rest.Exhausted("The simulator keeps at most %d transactions open. Commit or roll back one, or wait until one has been idle for a minute.", maxTransactions)
	}
	id := make(rest.Bytes, transactionID)
	_, _ = rand.Read(id)
	e.open[string(id)] = t
	return id, t, nil
}

func (t *transaction) ended(now time.Time) bool {
	return now.Sub(t.began) > transactionTime || now.Sub(t.used) > transactionIdle
}

// use finds an open transaction. With last the request is its last one.
func (e *Engine) use(q *rest.Request, id rest.Bytes, last bool) (*transaction, error) {
	if len(id) != transactionID {
		return nil, rest.Invalid("The transaction is not one of this API.")
	}
	e.transactions.Lock()
	defer e.transactions.Unlock()
	t := e.open[string(id)]
	if t == nil || t.ended(q.Now) {
		delete(e.open, string(id))
		// A client runs the whole transaction again after this answer.
		return nil, aborted("The referenced transaction has expired or is no longer valid.")
	}
	if t.database != q.IDs[0] {
		return nil, rest.Invalid("The transaction belongs to another database.")
	}
	if t.used = q.Now; last {
		delete(e.open, string(id))
	}
	return t, nil
}

func (e *Engine) end(q *rest.Request, id rest.Bytes) (*transaction, error) { return e.use(q, id, true) }

// verify aborts a transaction when something that it read has changed. The
// caller holds its lock. Without a transaction there is nothing to verify.
func (t *transaction) verify(s *store) error {
	const changed = "Something that this transaction read has changed since. Run the transaction again."
	if t == nil {
		return nil
	}
	if t.uid == "" {
		t.uid = s.uid
	}
	if t.uid != s.uid {
		return aborted("The database of this transaction was deleted.")
	}
	if t.stamp == s.stamp {
		return nil
	}
	for path, updated := range t.documents {
		var now int64
		if err := s.QueryRow("SELECT coalesce(max(updated), 0) FROM gcp_firestore_documents WHERE base=? AND path=?", s.seq, []byte(path)).Scan(&now); err != nil {
			return err
		}
		if now != updated {
			return aborted(changed)
		}
	}
	for _, before := range t.scopes {
		now, err := s.version(before.scope)
		if err != nil {
			return err
		}
		if now != before {
			return aborted(changed)
		}
	}
	t.stamp = s.stamp
	return nil
}

func (t *transaction) hold(bytes int) error {
	if t.bytes += bytes + readBytes; t.bytes > maxReadSet {
		return rest.Exhausted("The transaction has read more documents one by one than the simulator keeps track of. Read them with a query.")
	}
	return nil
}

// saw remembers a document that the transaction read.
func (t *transaction) saw(r row) error {
	if t == nil {
		return nil
	}
	if _, known := t.documents[r.path]; known {
		return nil // it is the same: verify ran in this SQLite transaction
	}
	t.documents[r.path] = r.updated
	return t.hold(len(r.path))
}

// sawAll remembers a scope that the transaction read.
func (t *transaction) sawAll(s *store, c scope) error {
	if t == nil {
		return nil
	}
	v, err := s.version(c)
	if err != nil {
		return err
	}
	for _, known := range t.scopes {
		if known == v {
			return nil
		}
	}
	if len(t.scopes) == maxScopes {
		return rest.Exhausted("A transaction can read at most %d different collections with queries in the simulator.", maxScopes)
	}
	t.scopes = append(t.scopes, v)
	return t.hold(len(c.above) + len(c.collection))
}

// reading is how a request chooses the moment that it reads: now, in an open
// transaction, or in a new one.
type reading struct {
	Transaction    rest.Bytes          `json:"transaction"`
	NewTransaction *transactionOptions `json:"newTransaction"`
}

// queryReading takes the transaction from the query.
func queryReading(q *rest.Request) (reading, error) {
	text := q.Query.Get("transaction")
	if text == "" {
		return reading{}, nil
	}
	var r reading
	if err := json.Unmarshal(quote(nil, text), &r.Transaction); err != nil {
		return r, rest.Invalid("transaction must be a base64 text.")
	}
	return r, nil
}

// readIn runs work inside the database at the moment that a request chose, and
// returns the ID of the transaction that the request began, if it did.
func (e *Engine) readIn(ctx context.Context, q *rest.Request, r reading, work func(*store, *transaction) error) (rest.Bytes, error) {
	var t *transaction
	var began rest.Bytes
	var err error
	switch {
	case len(r.Transaction) > 0 && r.NewTransaction != nil:
		return nil, rest.Invalid("A request must have either transaction or newTransaction.")
	case len(r.Transaction) > 0:
		t, err = e.use(q, r.Transaction, false)
	case r.NewTransaction != nil:
		began, t, err = e.begin(q, *r.NewTransaction, true)
	}
	if err != nil {
		return nil, err
	}
	if t != nil {
		t.Lock()
		defer t.Unlock()
	}
	err = e.inside(ctx, q.IDs[0], func(s *store) error {
		if err := t.verify(s); err != nil {
			return err
		}
		return work(s, t)
	})
	if err != nil && began != nil {
		_, _ = e.end(q, began) // the caller never learns its ID
	}
	return began, err
}

func (e *Engine) beginTransaction(q *rest.Request) (any, error) {
	var body struct {
		Options transactionOptions `json:"options"`
	}
	if err := q.Decode("BeginTransactionRequest", unread, &body); err != nil {
		return nil, err
	}
	// The database must exist.
	if err := e.inside(q.Context, q.IDs[0], func(*store) error { return nil }); err != nil {
		return nil, err
	}
	id, _, err := e.begin(q, body.Options, false)
	return map[string]any{"transaction": base64.StdEncoding.EncodeToString(id)}, err
}

func (e *Engine) rollback(q *rest.Request) (any, error) {
	var body struct {
		Transaction rest.Bytes `json:"transaction"`
	}
	if err := q.Decode("RollbackRequest", unread, &body); err != nil {
		return nil, err
	}
	_, err := e.end(q, body.Transaction)
	return struct{}{}, err
}
