package firestore

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxNames     = 1000     // documents of one batchGet, a local bound
	defaultPage  = 20       // documents in a page of a list without a page size
	maxPage      = 300      // documents or collection IDs in a page, a local bound
	maxPageToken = 16 << 10 // bytes, half of what the headers of a request can have
	maxReply     = 16 << 20 // bytes of the documents in a reply, a local bound
)

// wantedMask reads the mask of a read method in the query, nil when it is absent.
func wantedMask(q *rest.Request) (mask, error) {
	paths, err := queryMask(q, maskQuery)
	if paths == nil || err != nil {
		return nil, err
	}
	m, err := newMask(paths)
	if err != nil {
		return nil, rest.Invalid("mask: %s", err)
	}
	return m, nil
}

func (e *Engine) get(q *rest.Request) (any, error) {
	path, _ := parsePath(q.IDs[1]) // checked by validID
	m, err := wantedMask(q)
	if err != nil {
		return nil, err
	}
	r, err := queryReading(q)
	if err != nil {
		return nil, err
	}
	var found row
	if _, err = e.readIn(q.Context, q, r, func(s *store, t *transaction) (err error) {
		if found, err = s.find(path); err != nil {
			return err
		}
		return t.saw(found)
	}); err != nil {
		return nil, err
	}
	if found.updated == 0 {
		return nil, rest.NotFound("Document %q not found.", e.documentName(q.IDs[0], path))
	}
	return e.reply(q.IDs[0], found, m)
}

// streamed is one message of a reply that Google streams, as an element of the
// JSON list that its REST mapping returns.
type streamed struct {
	Transaction rest.Bytes `json:"transaction,omitempty"`
	Found       *reply     `json:"found,omitempty"`
	Missing     string     `json:"missing,omitempty"`
	Document    *reply     `json:"document,omitempty"`
	Result      any        `json:"result,omitempty"`
	Skipped     int        `json:"skippedResults,omitempty"`
	ReadTime    string     `json:"readTime,omitempty"`
}

// started begins a streamed reply. A transaction that the request began has a
// message of its own.
func started(began rest.Bytes) []streamed {
	if began == nil {
		return []streamed{}
	}
	return []streamed{{Transaction: began}}
}

func tooLarge() error {
	return rest.Exhausted("The reply would have more than %d MiB. Read fewer documents at a time.", maxReply>>20)
}

func (e *Engine) batchGet(q *rest.Request) (any, error) {
	var body struct {
		Documents      []string            `json:"documents"`
		Mask           *documentMask       `json:"mask"`
		Transaction    rest.Bytes          `json:"transaction"`
		NewTransaction *transactionOptions `json:"newTransaction"`
	}
	var err error
	if err = q.Decode("BatchGetDocumentsRequest", unread, &body); err != nil {
		return nil, err
	}
	if len(body.Documents) == 0 || len(body.Documents) > maxNames {
		return nil, rest.Invalid("documents must name 1 to %d documents.", maxNames)
	}
	var m mask
	if body.Mask != nil {
		if m, err = newMask(body.Mask.FieldPaths); err != nil {
			return nil, rest.Invalid("mask: %s", err)
		}
	}
	paths, seen := []string{}, map[string]bool{}
	for _, name := range body.Documents {
		path, err := e.pathOf(q.IDs[0], "documents", name)
		if err != nil {
			return nil, err
		}
		if !seen[path] {
			paths = append(paths, path)
		}
		seen[path] = true
	}
	found, at, size := []row{}, "", 0
	began, err := e.readIn(q.Context, q, reading{body.Transaction, body.NewTransaction}, func(s *store, t *transaction) error {
		at = stamped(s.now(q.Now))
		for _, path := range paths {
			r, err := s.find(path)
			if err != nil {
				return err
			}
			if size += r.cost(); size > maxReply {
				return tooLarge()
			}
			if err := t.saw(r); err != nil {
				return err
			}
			found = append(found, r)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := started(began)
	for _, r := range found {
		message := streamed{ReadTime: at}
		if r.updated == 0 {
			message.Missing = e.documentName(q.IDs[0], r.path)
		} else if message.Found, err = e.reply(q.IDs[0], r, m); err != nil {
			return nil, err
		}
		out = append(out, message)
	}
	return out, nil
}

// pageSize reads the size of a page.
func pageSize(text string, normal int) (int, error) {
	if text == "" {
		return normal, nil
	}
	n, err := strconv.ParseInt(text, 10, 32)
	if err != nil || n < 0 {
		return 0, rest.Invalid("pageSize must be a whole number that is not negative.")
	}
	if n == 0 {
		return normal, nil
	}
	return min(int(n), maxPage), nil
}

// A page token holds the key of the last item after the sum of what the list
// depends on. The reader is the owner, so a changed key shows nothing new.
type pages struct{ list [sha256.Size]byte }

func listOf(parts ...string) pages { return pages{sha256.Sum256([]byte(strings.Join(parts, "\n")))} }

func (p pages) token(last []byte) (string, error) {
	token := base64.RawURLEncoding.EncodeToString(append(p.list[:8:8], last...))
	if len(token) > maxPageToken {
		return "", rest.Exhausted("The values by which this list is ordered are too long for a page token. Use runQuery with cursors.")
	}
	return token, nil
}

func (p pages) last(token string) ([]byte, error) {
	if token == "" {
		return nil, nil
	}
	if len(token) <= maxPageToken {
		if raw, err := base64.RawURLEncoding.DecodeString(token); err == nil && len(raw) > 8 && bytes.Equal(raw[:8], p.list[:8]) {
			return raw[8:], nil
		}
	}
	return nil, rest.Invalid("The page token is not one of this list.")
}

func (e *Engine) list(q *rest.Request) (any, error) {
	path, _ := parsePath(q.IDs[1]) // checked by validID
	size, err := pageSize(q.Query.Get("pageSize"), defaultPage)
	if err != nil {
		return nil, err
	}
	m, err := wantedMask(q)
	if err != nil {
		return nil, err
	}
	r, err := queryReading(q)
	if err != nil {
		return nil, err
	}
	missing, err := queryBool(q, "showMissing")
	if err != nil {
		return nil, err
	}
	recursive, err := queryBool(q, "recursive")
	if err != nil {
		return nil, err
	}
	orderBy := q.Query.Get("orderBy")
	if missing && (orderBy != "" || recursive) {
		return nil, rest.Invalid("showMissing cannot be used with orderBy or recursive.")
	}
	p := listOf(q.IDs[0], path, orderBy, strconv.FormatBool(missing), strconv.FormatBool(recursive))
	after, err := p.last(q.Query.Get("pageToken"))
	if err != nil {
		return nil, err
	}
	look := &query{scope: scope{above(path), lastID(path), recursive}, limit: size + 1, after: after, missing: missing}
	if look.orders, err = parseOrderBy(orderBy); err != nil {
		return nil, err
	}
	if err := look.complete(); err != nil {
		return nil, err
	}
	found, done, err := e.run(q, r, look)
	if err != nil {
		return nil, err
	}
	defer done()
	var out struct {
		Documents     []*reply `json:"documents,omitempty"`
		NextPageToken string   `json:"nextPageToken,omitempty"`
	}
	if len(found.hits) > size {
		found.hits = found.hits[:size]
		if out.NextPageToken, err = p.token(found.hits[size-1].key); err != nil {
			return nil, err
		}
	}
	out.Documents, err = found.replies(e, q.IDs[0], m)
	return out, err
}

func (e *Engine) listCollectionIDs(q *rest.Request) (any, error) {
	var body struct {
		PageSize  int32  `json:"pageSize"`
		PageToken string `json:"pageToken"`
	}
	if err := q.Decode("ListCollectionIdsRequest", unread, &body); err != nil {
		return nil, err
	}
	size, err := pageSize(strconv.Itoa(int(body.PageSize)), maxPage)
	if err != nil {
		return nil, err
	}
	from := parentOf(q)
	if from != "" {
		from += separator
	}
	p := listOf(q.IDs[0], from)
	last, err := p.last(body.PageToken)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = e.inside(q.Context, q.IDs[0], func(s *store) (err error) {
		ids, err = s.ids(q.Context, from, string(last), size+1)
		return err
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		CollectionIDs []string `json:"collectionIds,omitempty"`
		NextPageToken string   `json:"nextPageToken,omitempty"`
	}
	if out.CollectionIDs = ids; len(ids) > size {
		out.CollectionIDs = ids[:size]
		out.NextPageToken, err = p.token([]byte(ids[size-1]))
	}
	return out, err
}
