package cosmos

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type response struct {
	status int
	header http.Header
	body   []byte
	// after makes the body when the transaction has ended: the one connection to
	// the state file does not wait for a query.
	after func(*response) error
}

// problem is a refusal with a code of the protocol.
type problem struct {
	code, text string
	substatus  int
}

func (p *problem) Error() string { return p.code + ": " + p.text }

var statuses = map[string]int{
	"BadRequest":            http.StatusBadRequest,
	"Conflict":              http.StatusConflict,
	"Forbidden":             http.StatusForbidden,
	"InternalServerError":   http.StatusInternalServerError,
	"MethodNotAllowed":      http.StatusMethodNotAllowed,
	"NotFound":              http.StatusNotFound,
	"NotImplemented":        http.StatusNotImplemented,
	"PreconditionFailed":    http.StatusPreconditionFailed,
	"RequestEntityTooLarge": http.StatusRequestEntityTooLarge,
	"RequestTimeout":        http.StatusRequestTimeout,
	"TooManyRequests":       http.StatusTooManyRequests,
	"Unauthorized":          http.StatusUnauthorized,
}

// The substatus codes that the official clients read.
const (
	partitionMismatch = 1001 // the header names another partition key value than the document
	ridMismatch       = 1024 // the container was created again
)

func because(code, text string) error { return &problem{code: code, text: text} }

func bad(format string, values ...any) error {
	return because("BadRequest", fmt.Sprintf(format, values...))
}

// refusal is the answer to an error. A failure of the storage shows no detail,
// and is never the answer that something does not exist.
func refusal(err error) *response {
	var p *problem
	if !errors.As(err, &p) {
		p = &problem{code: "InternalServerError", text: "The state of the simulator could not be read or written."}
	}
	body, _ := json.Marshal(map[string]string{"code": p.code, "message": p.text})
	out := &response{status: statuses[p.code], body: body, header: http.Header{"Content-Type": {"application/json"}}}
	if p.substatus > 0 {
		out.header.Set("x-ms-substatus", strconv.Itoa(p.substatus))
	}
	if p.code == "TooManyRequests" {
		out.header.Set("x-ms-retry-after-ms", "1000")
	}
	return out
}

// answer is a response with a JSON body and the entity tag in it.
func answer(status int, tag string, v any) (*response, error) {
	body, err := json.Marshal(v)
	out := &response{status: status, body: body, header: http.Header{}}
	if tag != "" {
		out.header.Set("etag", tag)
	}
	return out, err
}

// list is a page of a list, whose items are JSON already.
func list(rid, kind string, items [][]byte, next *position) *response {
	var b strings.Builder
	fmt.Fprintf(&b, `{"_rid":%q,%q:[`, rid, kind)
	for i, item := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(item)
	}
	fmt.Fprintf(&b, `],"_count":%d}`, len(items))
	out := &response{status: http.StatusOK, body: []byte(b.String()), header: http.Header{}}
	out.header.Set("x-ms-item-count", strconv.Itoa(len(items)))
	if next != nil {
		token, _ := json.Marshal(next)
		out.header.Set("x-ms-continuation", base64.RawURLEncoding.EncodeToString(token))
	}
	return out
}

// position is where the next page begins. The first rows of a list are done
// up to and with the document Done. Skip results of the document In, or of the
// whole answer to a query that has no such position, were sent.
type position struct {
	Request string `json:"r"` // the request that the token belongs to
	Done    int64  `json:"d,omitempty"`
	In      int64  `json:"i,omitempty"`
	Skip    int    `json:"s,omitempty"`
}

const maxToken = 1024

// position reads the continuation token of a request, or the start. A token is
// good only for the same container, partition key value and query.
func (c *call) position(partition string) (position, error) {
	sum := sha256.Sum256(slices.Concat([]byte(c.container.text("_rid")+"\n"+partition+"\n"), c.body))
	request, at := hex.EncodeToString(sum[:12]), position{}
	text := c.header.Get("x-ms-continuation")
	if text == "" {
		return position{Request: request}, nil
	}
	refused := bad("The header x-ms-continuation is not a token of this request.")
	if len(text) > maxToken {
		return at, refused
	}
	data, err := base64.RawURLEncoding.DecodeString(text)
	if err == nil {
		err = json.Unmarshal(data, &at)
	}
	if err != nil || at.Request != request || at.Done < 0 || at.In < 0 || at.Skip < 0 {
		return at, refused
	}
	return at, nil
}

// pageSize is the greatest number of items on the page.
func (c *call) pageSize() (int, error) {
	text := c.header.Get("x-ms-max-item-count")
	if text == "" {
		return 100, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil || n < -1 || n == 0 {
		return 0, bad("The header x-ms-max-item-count must be -1 or a number from 1 to 1000.")
	}
	if n == -1 || n > maxPageItems {
		n = maxPageItems // a page may always have fewer items than asked for
	}
	return n, nil
}

// flag reads a header that is true or false.
func flag(header http.Header, name string) (bool, error) {
	switch strings.ToLower(header.Get(name)) {
	case "true":
		return true, nil
	case "", "false":
		return false, nil
	}
	return false, bad("The header %s must be True or False.", name)
}

// The headers whose effect the simulator does not have. A client that sends one
// must not believe that it worked.
var unsupported = []struct{ name, text string }{
	{"x-ms-cosmos-is-query-plan-request", "The simulator makes no query plans. It answers a query across partitions in full, without one."},
	{"x-ms-cosmos-is-batch-request", "Transactional batches are not simulated."},
	{"x-ms-documentdb-pre-trigger-include", "Triggers are not simulated."},
	{"x-ms-documentdb-post-trigger-include", "Triggers are not simulated."},
	{"x-ms-start-epk", "Feed ranges and prefixes of hierarchical partition keys are not simulated."},
	{"x-ms-end-epk", "Feed ranges and prefixes of hierarchical partition keys are not simulated."},
	{"If-Modified-Since", "The change feed and conditions with a time are not simulated."},
}

var versions = []string{"", "2018-12-31", "2020-07-15", "2020-11-05"}

// checkHeaders refuses what a request asks for and the simulator does not do.
func (c *call) checkHeaders() error {
	if len(c.header.Values("Authorization")) > 0 {
		return because("Unauthorized", "The simulator cannot check a key, a resource token or a Microsoft Entra token of Azure Cosmos DB. Send X-Simulator-Token and no Authorization header.")
	}
	known := false
	for _, version := range versions {
		known = known || c.header.Get("x-ms-version") == version
	}
	if !known {
		return bad("The header x-ms-version must be 2018-12-31, 2020-07-15 or 2020-11-05.")
	}
	for _, header := range unsupported {
		if value := c.header.Get(header.name); value != "" && !strings.EqualFold(value, "false") {
			return because("NotImplemented", header.text)
		}
	}
	if c.header.Get("A-IM") != "" && c.kind != pathRanges {
		return because("NotImplemented", "The change feed is not simulated.")
	}
	if directive := c.header.Get("x-ms-indexing-directive"); strings.EqualFold(directive, "Exclude") {
		return because("NotImplemented", "The simulator has no index, so it cannot leave a document out of it.")
	}
	if id := c.header.Get("x-ms-documentdb-partitionkeyrangeid"); id != "" && id != "0" {
		return bad("The container has only the partition key range 0.")
	}
	return nil
}

// levels are the consistency levels, the strongest first.
var levels = map[string]int{"strong": 0, "bounded": 1, "boundedstaleness": 1, "session": 2, "consistentprefix": 3, "eventual": 4}

// checkConsistency allows a level that is not stronger than that of the
// account. Every read here is strongly consistent, which each level allows.
func (c *call) checkConsistency() error {
	text := c.header.Get("x-ms-consistency-level")
	if text == "" {
		return nil
	}
	own, found := levels[strings.ToLower(c.consistency())]
	if !found {
		own = levels["session"]
	}
	if asked, known := levels[strings.ToLower(text)]; !known || asked < own {
		return bad("The consistency level of the request must be a known one that is not stronger than the level of the account.")
	}
	return nil
}

// outside is the URL of the account as the caller sees it. path is the part of
// the request below the account.
func outside(r *http.Request, path string) string {
	sent, err := url.ParseRequestURI(r.RequestURI) // a proxy gets the whole URL here
	if err != nil {
		sent = r.URL
	}
	base := url.URL{Scheme: "http", Host: r.Host, Path: strings.TrimSuffix(strings.TrimSuffix(sent.EscapedPath(), path), "/")}
	if r.TLS != nil {
		base.Scheme = "https"
	}
	return base.String()
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
