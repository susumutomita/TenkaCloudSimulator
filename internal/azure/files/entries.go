package files

import (
	"encoding/xml"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// answer is what every operation tells about a file or directory.
func (e *entry) answer(status int) *response {
	return answer(status).with("ETag", tag(e.tick)).with("Last-Modified", http1(e.modified)).with("x-ms-request-server-encrypted", "false")
}

// system adds the properties of the file system.
func (e *entry) system(r *response) *response {
	return r.with("x-ms-file-attributes", showAttributes(e.attributes)).with("x-ms-file-creation-time", iso(e.created)).with("x-ms-file-last-write-time", iso(e.written)).
		with("x-ms-file-change-time", iso(e.changed)).with("x-ms-file-id", strconv.FormatInt(e.id, 10)).with("x-ms-file-parent-id", strconv.FormatInt(e.parent, 10))
}

// all adds everything that a read tells.
func (e *entry) all(r *response) *response {
	e.system(r).with("x-ms-server-encrypted", "false").header.Del("x-ms-request-server-encrypted")
	for name, value := range e.metadata {
		r.with("x-ms-meta-"+name, value)
	}
	if e.directory {
		return r
	}
	r.with("x-ms-type", "File").with("Accept-Ranges", "bytes").with("Content-Type", "application/octet-stream")
	for name, value := range e.content {
		r.with(name, value)
	}
	for name, value := range e.copy {
		r.with("x-ms-copy-"+name, value)
	}
	switch {
	case e.lease == "":
		r.with("x-ms-lease-status", "unlocked").with("x-ms-lease-state", "available")
	case e.broken:
		r.with("x-ms-lease-status", "unlocked").with("x-ms-lease-state", "broken")
	default:
		r.with("x-ms-lease-status", "locked").with("x-ms-lease-state", "leased").with("x-ms-lease-duration", "infinite")
	}
	return r
}

// holds checks the lease ID in the header for a read, which needs none.
func (c *call) holds(e *entry, header string) error {
	text := c.Header.Get(header)
	if text == "" {
		return nil
	}
	id, err := identifier(text)
	switch {
	case err != nil:
		return err
	case e == nil || e.lease == "":
		return refuse("LeaseNotPresentWithFileOperation")
	case e.broken:
		return refuse("LeaseLostWithFileOperation")
	case e.lease != id:
		return refuse("LeaseIdMismatchWithFileOperation")
	}
	return nil
}

// writable checks the lease ID in the header for a change. A lease that is
// broken ends with the change.
func (c *call) writable(e *entry, header string) error {
	if err := c.holds(e, header); err != nil || e == nil {
		return err
	}
	if e.broken {
		e.lease, e.broken = "", false
	}
	if e.lease != "" && c.Header.Get(header) == "" {
		return refuse("LeaseIdMissingWithFileOperation")
	}
	return nil
}

// setFacts sets the facts that the request gives. unset are those of a request
// that is silent about them, and meant is what the word means in their place.
func (c *call) setFacts(e *entry, unset facts, word string, meant facts) (err error) {
	for _, t := range []struct {
		header       string
		to           *int64
		unset, meant int64
	}{
		{"x-ms-file-creation-time", &e.created, unset.created, meant.created},
		{"x-ms-file-last-write-time", &e.written, unset.written, meant.written},
		{"x-ms-file-change-time", &e.changed, unset.changed, meant.changed},
	} {
		if *t.to, err = c.when(t.header, word, t.unset, t.meant); err != nil {
			return err
		}
	}
	e.attributes, err = c.flags(word, unset.attributes, meant.attributes, e.directory)
	return err
}

// newFacts sets the facts of a new entry.
func (c *call) newFacts(e *entry) error {
	if err := c.permission("inherit"); err != nil {
		return err
	}
	return c.setFacts(e, facts{c.now, c.now, c.now, 0}, "", facts{})
}

// changeFacts sets the facts of an entry that is there. What the request leaves
// out stays, except for the time of the change.
func (c *call) changeFacts(e *entry) error {
	if err := c.permission("preserve"); err != nil {
		return err
	}
	unset := e.facts
	unset.changed = c.now
	return c.setFacts(e, unset, "preserve", e.facts)
}

// semantics checks x-ms-file-property-semantics, which only differ for security
// descriptors and for the attribute Archive of a new file.
func (c *call) semantics() (restore bool, err error) {
	text := c.Header.Get("x-ms-file-property-semantics")
	if text != "" && !strings.EqualFold(text, "New") && !strings.EqualFold(text, "Restore") {
		return false, because("InvalidHeaderValue", "x-ms-file-property-semantics must be New or Restore.")
	}
	return strings.EqualFold(text, "Restore"), nil
}

func (c *call) createDirectory() (*response, error) {
	p, err := c.locate(c.names)
	if err != nil {
		return nil, err
	}
	if p.entry != nil {
		if !p.entry.directory {
			return nil, refuse("ResourceTypeMismatch")
		}
		return nil, refuse("ResourceAlreadyExists")
	}
	e := &entry{parent: p.parent.id, name: p.name, directory: true}
	if e.metadata, err = c.metadata(); err != nil {
		return nil, err
	}
	if _, err := c.semantics(); err != nil {
		return nil, err
	}
	if err := c.newFacts(e); err != nil {
		return nil, err
	}
	if err := c.save(p.share, e); err != nil {
		return nil, err
	}
	return e.system(e.answer(http.StatusCreated)), nil
}

func (c *call) getProperties() (*response, error) {
	p, err := c.find()
	if err != nil {
		return nil, err
	}
	if err := c.holds(p.entry, "x-ms-lease-id"); err != nil {
		return nil, err
	}
	out := p.entry.all(p.entry.answer(http.StatusOK))
	if !p.entry.directory {
		out.with("Content-Length", strconv.FormatInt(p.entry.size, 10))
	}
	return out, nil
}

// found is the entry of the path, for a change.
func (c *call) found() (*place, error) {
	p, err := c.find()
	if err == nil {
		err = c.writable(p.entry, "x-ms-lease-id")
	}
	return p, err
}

func (c *call) deleteEntry() (*response, error) {
	p, err := c.found()
	if err != nil {
		return nil, err
	}
	if p.parent == nil {
		return nil, because("InvalidInput", "The root directory exists as long as its share.")
	}
	if p.entry.attributes&readOnly != 0 {
		return nil, refuse("ReadOnlyAttribute")
	}
	var children int
	if err := c.tx.QueryRow("SELECT count(*) FROM azure_files_entries WHERE parent=?", p.entry.id).Scan(&children); err != nil {
		return nil, err
	}
	if children > 0 {
		return nil, refuse("DirectoryNotEmpty")
	}
	_, err = c.tx.Exec("DELETE FROM azure_files_entries WHERE id=?", p.entry.id)
	return answer(http.StatusAccepted), err
}

func (c *call) setMetadata() (*response, error) {
	p, err := c.found()
	if err != nil {
		return nil, err
	}
	if p.entry.metadata, err = c.metadata(); err != nil {
		return nil, err
	}
	p.entry.changed = c.now
	if err := c.save(p.share, p.entry); err != nil {
		return nil, err
	}
	return p.entry.answer(http.StatusOK), nil
}

func (c *call) setProperties() (*response, error) {
	p, err := c.found()
	if err != nil {
		return nil, err
	}
	e := p.entry
	size := e.size
	if text := c.Header.Get("x-ms-content-length"); text != "" {
		if size, err = number("OutOfRangeInput", "x-ms-content-length", text, 0, maxFile); err != nil {
			return nil, err
		}
	}
	if size != e.size {
		if e.attributes&readOnly != 0 {
			return nil, refuse("ReadOnlyAttribute")
		}
		if err := c.room(p.share, e.id, e.size, size); err != nil {
			return nil, err
		}
		if err := c.resize(e, size); err != nil {
			return nil, err
		}
		e.written = c.now
	}
	content, sent, err := c.describe(false)
	if err != nil {
		return nil, err
	}
	if sent {
		e.content = content
	}
	e.copy = nil
	if err := c.changeFacts(e); err != nil {
		return nil, err
	}
	if err := c.save(p.share, e); err != nil {
		return nil, err
	}
	return e.system(e.answer(http.StatusOK)), nil
}

// source finds the file or directory that a header names with its URL. It must
// be in this account: the simulator calls no other address.
func (c *call) source(header string) (*place, string, error) {
	text := c.Header.Get(header)
	if text == "" {
		return nil, "", because("MissingRequiredHeader", "The header %s is required.", header)
	}
	elsewhere := because("InvalidHeaderValue", "%s must be the URL of a file or directory in this account. The simulator reads nothing from other addresses.", header)
	u, err := url.Parse(text)
	if err != nil || len(text) > 4*maxPath || u.Host != c.base.Host || u.User != nil || u.Scheme != "http" && u.Scheme != "https" {
		return nil, "", elsewhere
	}
	path, below := strings.CutPrefix(u.Path, c.base.Path+"/")
	if !below {
		return nil, "", elsewhere
	}
	if u.Query().Has("sharesnapshot") {
		return nil, "", because("NotImplemented", "The simulator has no snapshots.")
	}
	dots, err := c.flag("x-ms-source-allow-trailing-dot")
	if err != nil {
		return nil, "", err
	}
	share, path, _ := strings.Cut(path, "/")
	names, err := components(path, dots)
	if err != nil {
		return nil, "", err
	}
	from := *c
	from.share, from.names = share, names
	p, err := from.locate(names)
	if err == nil && p.entry == nil {
		err = refuse("ResourceNotFound")
	}
	u.RawQuery = "" // a signature is no part of the name of a file
	return p, u.String(), err
}

// vacate prepares the place where a file is renamed or copied to, or created. A
// file that is there must be free for a change.
func (c *call) vacate(p *place, header string, ignore bool) error {
	if p.entry != nil && p.entry.directory {
		return refuse("ResourceTypeMismatch")
	}
	if err := c.writable(p.entry, header); err != nil {
		return err
	}
	if p.entry != nil && p.entry.attributes&readOnly != 0 && !ignore {
		return refuse("ReadOnlyAttribute")
	}
	return nil
}

func (c *call) rename() (*response, error) {
	from, _, err := c.source("x-ms-file-rename-source")
	if err != nil {
		return nil, err
	}
	e := from.entry
	if from.share.name != c.share {
		return nil, refuse("RenameAcrossAccountsAndSharesNotSupported")
	}
	if e.directory != c.directory {
		return nil, refuse("ResourceTypeMismatch")
	}
	to, err := c.locate(c.names)
	if err != nil {
		return nil, err
	}
	if from.parent == nil || to.parent == nil {
		return nil, because("InvalidInput", "The root directory of a share has no name.")
	}
	replace, err := c.flag("x-ms-file-rename-replace-if-exists")
	if err != nil {
		return nil, err
	}
	ignore, err := c.flag("x-ms-file-rename-ignore-readonly")
	if err != nil {
		return nil, err
	}
	if ignore && !replace {
		return nil, because("InvalidHeaderValue", "x-ms-file-rename-ignore-readonly needs x-ms-file-rename-replace-if-exists.")
	}
	if err := c.writable(e, "x-ms-source-lease-id"); err != nil {
		return nil, err
	}
	if to.entry != nil && to.entry.id == e.id {
		to.entry = nil // only the letter case of the name changes
	}
	switch {
	case to.entry == nil:
		if err := c.holds(nil, "x-ms-destination-lease-id"); err != nil {
			return nil, err
		}
	case !replace:
		return nil, refuse("ResourceAlreadyExists")
	case e.directory:
		return nil, refuse("RenameDirectoryOperationNotSupported")
	default:
		if err := c.vacate(to, "x-ms-destination-lease-id", ignore); err != nil {
			return nil, err
		}
		if _, err := c.tx.Exec("DELETE FROM azure_files_entries WHERE id=?", to.entry.id); err != nil {
			return nil, err
		}
	}
	if e.directory {
		if err := c.movable(e, to); err != nil {
			return nil, err
		}
	}
	e.parent, e.name = to.parent.id, to.name
	metadata, err := c.metadata()
	if err != nil {
		return nil, err
	}
	if len(metadata) > 0 {
		e.metadata = metadata
	}
	if text := c.Header.Get("x-ms-content-type"); text != "" {
		content, _, err := c.describe(false)
		if err != nil {
			return nil, err
		}
		if e.content == nil {
			e.content = map[string]string{}
		}
		e.content["content-type"] = content["content-type"]
	}
	if err := c.changeFacts(e); err != nil {
		return nil, err
	}
	if err := c.save(to.share, e); err != nil {
		return nil, err
	}
	return e.system(e.answer(http.StatusOK)), nil
}

// movable refuses to move a directory below itself, or so deep that Azure would
// not accept the paths in it.
func (c *call) movable(e *entry, to *place) error {
	var inside bool
	var height int
	if err := c.tx.QueryRow(`WITH RECURSIVE below(id,depth) AS (SELECT ?,0 UNION ALL SELECT e.id,below.depth+1 FROM below JOIN azure_files_entries e ON e.parent=below.id)
 SELECT coalesce(max(id=?),0),max(depth) FROM below`, e.id, to.parent.id).Scan(&inside, &height); err != nil {
		return err
	}
	if inside {
		return refuse("RenameCycle")
	}
	if to.depth+height > maxDepth {
		return refuse("InvalidFileOrDirectoryPathName")
	}
	return nil
}

// The items of a list. Azure writes the same elements in another order for
// files and for directories.
type listed struct {
	XMLName    xml.Name
	FileId     int64
	Name       string
	Properties struct {
		Size          *int64 `xml:"Content-Length"`
		CreationTime  string `xml:",omitempty"`
		LastWriteTime string `xml:",omitempty"`
		ChangeTime    string `xml:",omitempty"`
		LastModified  string `xml:"Last-Modified,omitempty"`
		Etag          string `xml:",omitempty"`
	}
	Attributes string `xml:",omitempty"`
}

func (c *call) list() (*response, error) {
	limit, after, datasets, err := c.page("Timestamps", "ETag", "Attributes", "PermissionKey")
	if err != nil {
		return nil, err
	}
	if slices.Contains(datasets, "PermissionKey") {
		return nil, refuse("FileInvalidPermission")
	}
	if _, err := c.flag("x-ms-file-extended-info"); err != nil {
		return nil, err
	}
	p, err := c.find()
	if err != nil {
		return nil, err
	}
	list := struct {
		XMLName         xml.Name `xml:"EnumerationResults"`
		ServiceEndpoint string   `xml:",attr"`
		ShareName       string   `xml:",attr"`
		DirectoryPath   string   `xml:",attr"`
		frame
		DirectoryId int64
		Entries     struct{ Items []listed }
		NextMarker  string
	}{ServiceEndpoint: c.base.String() + "/", ShareName: p.share.name, DirectoryPath: strings.Join(c.names, "/"), frame: c.frame(), DirectoryId: p.entry.id}
	prefix, last := fold(c.query.Get("prefix")), ""
	rows, err := c.tx.Query(entryColumns+"parent=? AND folded>? AND folded>=? ORDER BY folded LIMIT ?", p.entry.id, after, prefix, limit+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var e entry
		if err := e.scan(rows.Scan); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(fold(e.name), prefix) {
			break // the names with the prefix are next to one another
		}
		if len(list.Entries.Items) == limit {
			list.NextMarker = marker(last)
			break
		}
		last = fold(e.name)
		item := listed{XMLName: xml.Name{Local: "Directory"}, FileId: e.id, Name: e.name}
		if !e.directory {
			item.XMLName.Local, item.Properties.Size = "File", &e.size
		}
		if slices.Contains(datasets, "Timestamps") {
			item.Properties.CreationTime, item.Properties.LastWriteTime, item.Properties.ChangeTime = iso(e.created), iso(e.written), iso(e.changed)
			item.Properties.LastModified = http1(e.modified)
		}
		if slices.Contains(datasets, "ETag") {
			item.Properties.Etag = tag(e.tick)
		}
		if slices.Contains(datasets, "Attributes") {
			item.Attributes = showAttributes(e.attributes)
		}
		list.Entries.Items = append(list.Entries.Items, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return document(list)
}
