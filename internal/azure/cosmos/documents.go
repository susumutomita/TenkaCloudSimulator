package cosmos

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"net/http"
	"slices"
	"strings"
)

const (
	maxRequest   = 2 << 20 // of a request and of a document, the limit of Azure
	maxID        = 1023    // bytes, the limit of Azure
	maxPartition = 2048    // bytes of a partition key value, the limit of Azure
	maxPageItems = 1000    // the limit of Azure
	maxPageBytes = 4 << 20 // the limit of Azure
	maxTTL       = math.MaxInt32
)

// document is one document. body is its JSON without the system properties.
type document struct {
	row             int64
	partition, name string
	tag             string
	changed         int64  // the time in seconds
	ttl             *int64 // its own lifetime
	body            []byte
	content         *object // of a document that came with the request
}

var systemProperties = []string{"_rid", "_self", "_etag", "_ts", "_attachments"}

// readDocument reads the document in the body of a request.
func (c *call) readDocument() error {
	v, err := decode(c.body)
	if err != nil {
		return err
	}
	o, ok := v.(*object)
	if !ok {
		return bad("A document must be a JSON object.")
	}
	content := &object{}
	for i, name := range o.names {
		// A client sends back what it has read. The service sets these.
		if !slices.Contains(systemProperties, name) {
			content.add(name, o.values[i])
		}
	}
	d := &document{content: content}
	d.name, _ = content.get("id").(string)
	switch {
	case d.name == "":
		return bad("The document needs the property id, a text that is not empty.")
	case len(d.name) > maxID || strings.ContainsAny(d.name, `/\`):
		return bad("The id of a document must have at most 1023 bytes and no / or \\.")
	}
	if ttl := content.get("ttl"); ttl != any(undefined{}) {
		n, _ := ttl.(float64)
		if n != math.Trunc(n) || n != -1 && (n < 1 || n > maxTTL) {
			return bad("The ttl of a document must be -1 or a number of seconds from 1 to 2147483647.")
		}
		seconds := int64(n)
		d.ttl = &seconds
	}
	e := encoder{limit: maxRequest}
	e.value(content)
	if e.over() {
		return because("RequestEntityTooLarge", "The document is larger than 2 MiB.")
	}
	d.body = e.data
	c.document = d
	return nil
}

// partitionText is the text that stands for a partition key value. Two equal
// values have one text. A document without the property has the value {}, as in
// the header of the protocol.
func partitionText(v any) (string, error) {
	switch v := v.(type) {
	case undefined:
		return "{}", nil
	case []any, *object:
		return "", bad("A partition key value must be a text, a number, true, false or null.")
	case string:
		if len(v) > maxPartition {
			return "", bad("A partition key value must have at most 2048 bytes.")
		}
	}
	e := encoder{limit: 8 * maxPartition}
	e.value(v)
	return string(e.data), nil
}

// partitionOf is the partition key value of a new document. The path has the
// form that the resource catalog checked.
func (c *call) partitionOf(d *document) (string, error) {
	definition, _ := c.container.members["partitionKey"].(map[string]any)
	paths, _ := definition["paths"].([]any)
	var v any = d.content
	for _, path := range paths {
		path, _ := path.(string)
		for _, name := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
			o, ok := v.(*object)
			if !ok {
				return "{}", nil
			}
			v = o.get(strings.Trim(name, `"`))
		}
	}
	return partitionText(v)
}

// partition reads the partition key value in the header. It is false when there
// is none.
func (c *call) partition() (string, bool, error) {
	text := c.header.Get("x-ms-documentdb-partitionkey")
	if text == "" {
		return "", false, nil
	}
	refused := bad("The header x-ms-documentdb-partitionkey must be a JSON array of one value.")
	if len(text) > 8*maxPartition {
		return "", false, refused
	}
	v, err := decode([]byte(text))
	list, _ := v.([]any)
	if err != nil || len(list) != 1 {
		return "", false, refused
	}
	if o, ok := list[0].(*object); ok && len(o.names) == 0 {
		return "{}", true, nil
	}
	partition, err := partitionText(list[0])
	return partition, err == nil, err
}

// addressed is the partition key value of an operation on one document.
func (c *call) addressed() (string, error) {
	partition, given, err := c.partition()
	if err == nil && !given {
		err = bad("The operation needs the header x-ms-documentdb-partitionkey with the partition key value of the document.")
	}
	return partition, err
}

// place checks that the document in the body belongs to the partition key value
// in the header.
func (c *call) place() error {
	partition, err := c.addressed()
	if err != nil {
		return err
	}
	if c.document.partition, err = c.partitionOf(c.document); err != nil {
		return err
	}
	if c.document.partition != partition {
		return &problem{code: "BadRequest", text: "The partition key value of the document is not the one in the header x-ms-documentdb-partitionkey.", substatus: partitionMismatch}
	}
	return nil
}

// matching checks If-Match for a change of a document that exists.
func (c *call) matching(d *document) error {
	if tag := c.header.Get("If-Match"); tag != "" && tag != "*" && tag != d.tag {
		return because("PreconditionFailed", "The document has another entity tag than the one in If-Match.")
	}
	return nil
}

var ridEncoding = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+-")

// documentRID is the _rid of the container and the number of the row.
func documentRID(container string, row int64) string {
	id, _ := ridEncoding.DecodeString(container)
	return ridEncoding.EncodeToString(binary.LittleEndian.AppendUint64(id, uint64(row)))
}

// system are the system properties of a document, in their order.
func (c *call) system(d *document) *object {
	container := c.container.text("_rid")
	rid := documentRID(container, d.row)
	o := &object{}
	o.add("_rid", rid)
	o.add("_self", "dbs/"+c.database.text("_rid")+"/colls/"+container+"/docs/"+rid+"/")
	o.add("_etag", d.tag)
	o.add("_attachments", "attachments/")
	o.add("_ts", float64(d.changed))
	return o
}

// json is the document as a client reads it.
func (c *call) json(d *document) []byte {
	e := encoder{limit: maxPageBytes}
	e.value(c.system(d))
	// The body is an object with at least the id.
	return append(append(slices.Clone(d.body[:len(d.body)-1]), ','), e.data[1:]...)
}

// written answers a change with the new document, unless the client wants none.
func (c *call) written(status int, d *document) *response {
	out := &response{status: status, header: http.Header{"Etag": {d.tag}}}
	if !strings.EqualFold(c.header.Get("Prefer"), "return=minimal") {
		out.body = c.json(d)
	}
	return out
}

// createDocument creates a document, or replaces one that exists if the request
// is an upsert.
func (c *call) createDocument() (*response, error) {
	upsert, err := flag(c.header, "x-ms-documentdb-is-upsert")
	if err == nil {
		err = c.place()
	}
	if err != nil {
		return nil, err
	}
	old, err := c.load(c.document.partition, c.document.name)
	if err != nil {
		return nil, err
	}
	if old == nil {
		return c.store(http.StatusCreated)
	}
	if !upsert {
		return nil, because("Conflict", "A document with this id exists in the partition.")
	}
	return c.replace(old)
}

func (c *call) store(status int) (*response, error) {
	if err := c.save(c.document); err != nil {
		return nil, err
	}
	return c.written(status, c.document), nil
}

func (c *call) replace(old *document) (*response, error) {
	if err := c.matching(old); err != nil {
		return nil, err
	}
	c.document.row = old.row
	return c.store(http.StatusOK)
}

// existing is the document that the path names.
func (c *call) existing() (*document, error) {
	partition, err := c.addressed()
	if err != nil {
		return nil, err
	}
	d, err := c.load(partition, c.names[2])
	if err == nil && d == nil {
		err = because("NotFound", "The document does not exist in this partition.")
	}
	return d, err
}

// replaceDocument can also give the document another id.
func (c *call) replaceDocument() (*response, error) {
	if err := c.place(); err != nil {
		return nil, err
	}
	old, err := c.existing()
	if err != nil {
		return nil, err
	}
	if c.document.name != old.name {
		other, err := c.load(c.document.partition, c.document.name)
		if err == nil && other != nil {
			err = because("Conflict", "Another document has the new id.")
		}
		if err != nil {
			return nil, err
		}
	}
	return c.replace(old)
}

func (c *call) getDocument() (*response, error) {
	d, err := c.existing()
	if err != nil {
		return nil, err
	}
	header := http.Header{"Etag": {d.tag}}
	if tag := c.header.Get("If-None-Match"); tag == d.tag || tag == "*" {
		return &response{status: http.StatusNotModified, header: header}, nil
	}
	return &response{status: http.StatusOK, header: header, body: c.json(d)}, nil
}

func (c *call) deleteDocument() (*response, error) {
	d, err := c.existing()
	if err == nil {
		err = c.matching(d)
	}
	if err == nil {
		err = one(c.tx.Exec("DELETE FROM azure_cosmos_documents WHERE id=?", d.row))
	}
	return &response{status: http.StatusNoContent}, err
}

// listDocuments answers with the documents of a container, or of one partition,
// in the order of their creation.
func (c *call) listDocuments() (*response, error) {
	size, err := c.pageSize()
	if err != nil {
		return nil, err
	}
	s := scan{container: c.container.key}
	if s.partition, s.one, err = c.partition(); err != nil {
		return nil, err
	}
	at, err := c.position(s.partition)
	if err != nil {
		return nil, err
	}
	s.done = at.Done
	found, err := s.read(c.ctx, c.tx, size+1)
	if err != nil {
		return nil, err
	}
	var next *position
	items, bytes := [][]byte{}, 0
	for _, d := range found {
		data := c.json(d)
		if bytes += len(data); len(items) == size || len(items) > 0 && bytes > maxPageBytes {
			next = &position{Request: at.Request, Done: at.Done}
			break
		}
		items, at.Done = append(items, data), d.row
	}
	if next == nil && s.more {
		next = &position{Request: at.Request, Done: at.Done}
	}
	return list(c.container.text("_rid"), "Documents", items, next), nil
}
