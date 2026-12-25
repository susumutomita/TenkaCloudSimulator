package files

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// newID is a random GUID.
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&15|64, b[8]&63|128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func checksum(data []byte) string {
	sum := md5.Sum(data)
	return base64.StdEncoding.EncodeToString(sum[:])
}

// intact compares the body with Content-MD5.
func (c *call) intact() error {
	if text := c.Header.Get("Content-MD5"); text != "" && text != checksum(c.body) {
		return refuse("Md5Mismatch")
	}
	return nil
}

func (c *call) createFile() (*response, error) {
	if !strings.EqualFold(c.Header.Get("x-ms-type"), "file") {
		return nil, because("InvalidHeaderValue", "x-ms-type must be file. The simulator has no links.")
	}
	if c.Header.Get("x-ms-content-length") == "" {
		return nil, because("MissingRequiredHeader", "The header x-ms-content-length is required.")
	}
	size, err := number("OutOfRangeInput", "x-ms-content-length", c.Header.Get("x-ms-content-length"), 0, maxFile)
	if err != nil {
		return nil, err
	}
	if len(c.body) > 0 && c.version < createWithContent {
		return nil, because("InvalidHeaderValue", "Create File takes content from the version %s on. Send it with Put Range.", createWithContent)
	}
	if int64(len(c.body)) > size {
		return nil, because("InvalidHeaderValue", "The content is larger than x-ms-content-length.")
	}
	if err := c.intact(); err != nil {
		return nil, err
	}
	p, err := c.locate(c.names)
	if err != nil {
		return nil, err
	}
	if p.parent == nil {
		return nil, refuse("ResourceTypeMismatch")
	}
	e, err := c.replace(p, false)
	if err != nil {
		return nil, err
	}
	e.size = size
	if e.metadata, err = c.metadata(); err != nil {
		return nil, err
	}
	if e.content, _, err = c.describe(true); err != nil {
		return nil, err
	}
	restore, err := c.semantics()
	if err != nil {
		return nil, err
	}
	if err := c.newFacts(e); err != nil {
		return nil, err
	}
	if c.version >= createWithContent && !restore {
		e.attributes |= archive
	}
	if err := c.fill(p.share, e); err != nil {
		return nil, err
	}
	if err := c.put(e.id, 0, c.body); err != nil {
		return nil, err
	}
	if err := c.bound(); err != nil {
		return nil, err
	}
	out := e.system(e.answer(http.StatusCreated))
	if len(c.body) > 0 {
		out.with("Content-MD5", checksum(c.body))
	}
	return out, nil
}

// replace is an empty file at the place. It keeps the identity and the lease of
// a file that is there.
func (c *call) replace(p *place, ignore bool) (*entry, error) {
	if err := c.vacate(p, "x-ms-lease-id", ignore); err != nil {
		return nil, err
	}
	e := &entry{parent: p.parent.id, name: p.name}
	if p.entry != nil {
		e.id, e.name, e.lease = p.entry.id, p.entry.name, p.entry.lease
		if _, err := c.tx.Exec("DELETE FROM azure_files_blocks WHERE file=?", e.id); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// fill stores the new or replaced file, if the share has room for its size.
func (c *call) fill(s *share, e *entry) error {
	if err := c.room(s, e.id, 0, e.size); err != nil {
		return err
	}
	return c.save(s, e)
}

func (c *call) copyFile() (*response, error) {
	from, name, err := c.source("x-ms-copy-source")
	if err != nil {
		return nil, err
	}
	if from.entry.directory {
		return nil, refuse("ResourceTypeMismatch")
	}
	if text := c.Header.Get("x-ms-file-permission-copy-mode"); text != "" && !strings.EqualFold(text, "source") {
		return nil, refuse("FileInvalidPermission")
	}
	ignore, err := c.flag("x-ms-file-copy-ignore-readonly")
	if err != nil {
		return nil, err
	}
	archived, err := c.flag("x-ms-file-copy-set-archive")
	if err != nil {
		return nil, err
	}
	p, err := c.locate(c.names)
	if err != nil {
		return nil, err
	}
	if p.parent == nil {
		return nil, refuse("ResourceTypeMismatch")
	}
	source, e := *from.entry, p.entry
	if e != nil && e.id == source.id {
		err = c.vacate(p, "x-ms-lease-id", ignore) // the content stays
	} else {
		e, err = c.replace(p, ignore)
	}
	if err != nil {
		return nil, err
	}
	if e.metadata, err = c.metadata(); err != nil {
		return nil, err
	}
	if len(e.metadata) == 0 {
		e.metadata = source.metadata
	}
	e.size, e.content = source.size, source.content
	if err := c.permission(); err != nil {
		return nil, err
	}
	if err := c.setFacts(e, facts{c.now, c.now, c.now, 0}, "source", source.facts); err != nil {
		return nil, err
	}
	if archived {
		e.attributes |= archive
	}
	id := newID()
	e.copy = map[string]string{"id": id, "source": name, "status": "success", "completion-time": http1(c.now), "progress": fmt.Sprintf("%d/%d", e.size, e.size)}
	if err := c.fill(p.share, e); err != nil {
		return nil, err
	}
	if e.id != source.id {
		if _, err := c.tx.Exec("INSERT INTO azure_files_blocks SELECT ?,block,pages,data FROM azure_files_blocks WHERE file=?", e.id, source.id); err != nil {
			return nil, err
		}
		if err := c.bound(); err != nil {
			return nil, err
		}
	}
	return e.answer(http.StatusAccepted).with("x-ms-copy-id", id).with("x-ms-copy-status", "success"), nil
}

func (c *call) putRange() (*response, error) {
	update := strings.EqualFold(c.Header.Get("x-ms-write"), "update")
	if !update && !strings.EqualFold(c.Header.Get("x-ms-write"), "clear") {
		return nil, because("InvalidHeaderValue", "x-ms-write must be update or clear.")
	}
	keep := c.Header.Get("x-ms-file-last-write-time")
	if keep != "" && !strings.EqualFold(keep, "now") && !strings.EqualFold(keep, "preserve") {
		return nil, because("InvalidHeaderValue", "x-ms-file-last-write-time must be now or preserve.")
	}
	if !update && (len(c.body) > 0 || c.Header.Get("Content-MD5") != "") {
		return nil, because("InvalidHeaderValue", "To clear a range, send no content and no Content-MD5.")
	}
	if err := c.intact(); err != nil {
		return nil, err
	}
	p, err := c.found()
	if err != nil {
		return nil, err
	}
	e := p.entry
	if e.attributes&readOnly != 0 {
		return nil, refuse("ReadOnlyAttribute")
	}
	first, last, sent, err := c.span(e.size)
	switch {
	case err != nil:
		return nil, err
	case !sent:
		return nil, because("MissingRequiredHeader", "The header Range or x-ms-range is required.")
	case last >= e.size:
		return nil, refuse("InvalidRange")
	case update && last-first+1 != int64(len(c.body)):
		return nil, because("InvalidHeaderValue", "The range must have the length of the content.")
	case update:
		err = c.put(e.id, first, c.body)
	default:
		err = c.erase(e.id, first, last+1)
	}
	if err != nil {
		return nil, err
	}
	if e.changed = c.now; !strings.EqualFold(keep, "preserve") {
		e.written = c.now
	}
	if err := c.save(p.share, e); err != nil {
		return nil, err
	}
	out := e.answer(http.StatusCreated).with("x-ms-file-last-write-time", iso(e.written))
	if update {
		out.with("Content-MD5", checksum(c.body))
	}
	return out, nil
}

// erase clears the bytes from first to the byte before end. As in Azure, it
// writes zeros where the range has only a part of a page.
func (c *call) erase(file, first, end int64) error {
	from, to := (first+pageBytes-1)/pageBytes*pageBytes, end/pageBytes*pageBytes
	if from >= to {
		return c.put(file, first, make([]byte, end-first))
	}
	if err := c.put(file, first, make([]byte, from-first)); err != nil {
		return err
	}
	if err := c.put(file, to, make([]byte, end-to)); err != nil {
		return err
	}
	return c.clear(file, from, to)
}

func (c *call) listRanges() (*response, error) {
	p, err := c.find()
	if err != nil {
		return nil, err
	}
	e := p.entry
	if err := c.holds(e, "x-ms-lease-id"); err != nil {
		return nil, err
	}
	text, limited := c.query["maxresults"]
	after, continued := c.query["marker"]
	if (limited || continued) && c.version < pagedRanges {
		return nil, because("UnsupportedQueryParameter", "List Ranges has pages from the version %s on.", pagedRanges)
	}
	limit := int64(10000) // is the limit of Azure
	if limited {
		if limit, err = number("OutOfRangeQueryParameterValue", "maxresults", text[0], 1, 1<<31); err != nil {
			return nil, err
		}
		limit = min(limit, 10000)
	}
	first, last := int64(0), e.size-1
	if e.size > 0 {
		if first, last, _, err = c.span(e.size); err != nil {
			return nil, err
		}
	}
	if continued && after[0] != "" {
		at, err := number("InvalidQueryParameterValue", "marker", after[0], 0, max(e.size-1, 0))
		if err != nil {
			return nil, err
		}
		first = max(first, at)
	}
	type wire struct{ Start, End int64 }
	list := struct {
		XMLName    xml.Name `xml:"Ranges"`
		Range      []wire
		NextMarker string `xml:",omitempty"`
	}{}
	extents := []extent{}
	if first <= last {
		if extents, err = c.extents(e, first, last); err != nil {
			return nil, err
		}
	}
	for i, part := range extents {
		if limited && int64(i) == limit {
			list.NextMarker = strconv.FormatInt(part.first, 10)
			break
		}
		list.Range = append(list.Range, wire{part.first, part.last})
	}
	out, err := document(list)
	return out.with("ETag", tag(e.tick)).with("Last-Modified", http1(e.modified)).with("x-ms-content-length", strconv.FormatInt(e.size, 10)), err
}

func (c *call) download() (*response, error) {
	p, err := c.find()
	if err != nil {
		return nil, err
	}
	e := p.entry
	if err := c.holds(e, "x-ms-lease-id"); err != nil {
		return nil, err
	}
	first, last, ranged, err := c.span(e.size)
	if err != nil {
		return nil, err
	}
	last = min(last, e.size-1)
	sum, err := c.flag("x-ms-range-get-content-md5")
	if err != nil {
		return nil, err
	}
	if sum && (!ranged || last-first >= maxRange) {
		return nil, because("InvalidHeaderValue", "x-ms-range-get-content-md5 needs a range of at most %d MiB.", maxRange>>20)
	}
	out := e.all(e.answer(http.StatusOK))
	// A page that is stored as a file does not act for its reader here.
	out.with("Content-Security-Policy", "sandbox; default-src 'none'").with("Content-Length", strconv.FormatInt(last-first+1, 10))
	out.content = &content{e.id, e.tick, first, last + 1}
	if ranged {
		out.status = http.StatusPartialContent
		out.with("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, e.size))
		out.header.Del("content-md5")
		if whole := e.content["content-md5"]; whole != "" {
			out.with("x-ms-content-md5", whole)
		}
	}
	out.sum = sum
	return out, nil
}

// finish does the work that needs no transaction.
func (c *call) finish(out *response) (*response, error) {
	if out.sum {
		data, err := c.h.read(context.WithoutCancel(c.Context()), out.content, out.content.at, out.content.end-out.content.at)
		if err != nil {
			return nil, err
		}
		out.with("Content-MD5", checksum(data))
	}
	return out, nil
}

func (c *call) lease() (*response, error) {
	p, err := c.find()
	if err != nil {
		return nil, err
	}
	e := p.entry
	ids := map[string]string{}
	for _, header := range []string{"x-ms-lease-id", "x-ms-proposed-lease-id"} {
		if text := c.Header.Get(header); text != "" {
			if ids[header], err = identifier(text); err != nil {
				return nil, err
			}
		}
	}
	id, proposed := ids["x-ms-lease-id"], ids["x-ms-proposed-lease-id"]
	leased := e.lease != "" && !e.broken
	status := http.StatusOK
	action := strings.ToLower(c.Header.Get("x-ms-lease-action"))
	if action != "acquire" && c.Header.Get("x-ms-lease-duration") != "" {
		return nil, because("InvalidHeaderValue", "x-ms-lease-duration belongs to acquire.")
	}
	switch action {
	case "acquire":
		if c.Header.Get("x-ms-lease-duration") != "-1" {
			return nil, because("InvalidHeaderValue", "x-ms-lease-duration must be -1: the lease of a file does not expire.")
		}
		if leased && proposed != e.lease {
			return nil, refuse("LeaseAlreadyPresent")
		}
		if proposed == "" {
			proposed = newID()
		}
		e.lease, e.broken, status = proposed, false, http.StatusCreated
	case "change":
		switch {
		case id == "" || proposed == "":
			return nil, because("MissingRequiredHeader", "change needs x-ms-lease-id and x-ms-proposed-lease-id.")
		case !leased:
			return nil, refuse("LeaseNotPresentWithFileLeaseOperation")
		case e.lease != id && e.lease != proposed:
			return nil, refuse("LeaseIdMismatchWithFileLeaseOperation")
		}
		e.lease = proposed
	case "release":
		switch {
		case id == "":
			return nil, because("MissingRequiredHeader", "release needs x-ms-lease-id.")
		case e.lease == "":
			return nil, refuse("LeaseNotPresentWithFileLeaseOperation")
		case e.lease != id:
			return nil, refuse("LeaseIdMismatchWithFileLeaseOperation")
		}
		e.lease, e.broken = "", false
	case "break":
		switch {
		case e.lease == "":
			return nil, refuse("LeaseNotPresentWithFileLeaseOperation")
		case id != "" && e.lease != id:
			return nil, refuse("LeaseIdMismatchWithFileLeaseOperation")
		}
		e.broken, status = true, http.StatusAccepted
	default:
		return nil, because("InvalidHeaderValue", "x-ms-lease-action must be acquire, change, release or break.")
	}
	// A lease does not change the entity tag or the time of the last change.
	if _, err := c.tx.Exec("UPDATE azure_files_entries SET lease=?,broken=? WHERE id=?", e.lease, e.broken, e.id); err != nil {
		return nil, err
	}
	out := answer(status).with("ETag", tag(e.tick)).with("Last-Modified", http1(e.modified))
	switch action {
	case "acquire", "change":
		out.with("x-ms-lease-id", e.lease)
	case "break":
		out.with("x-ms-lease-time", "0")
	}
	return out, nil
}
