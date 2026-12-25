package files

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math/bits"
)

// The bounds of the account, which are the simulator's own.
const (
	maxShares      = 100
	maxEntries     = 10000 // files and directories
	maxFile        = 1 << 30
	maxStoredBytes = 64 << 20
	maxRange       = 4 << 20 // is the limit of Azure
	entryBytes     = 512     // counts for every file and directory besides its texts
)

// The content of a file is in blocks. Each knows which of its pages of 512 bytes
// were written, because Azure lists ranges in these pages. A block that was
// never written, or was cleared, has no row and reads as zeros.
const (
	pageBytes  = 512
	blockPages = 8
	blockBytes = pageBytes * blockPages
	allPages   = 1<<blockPages - 1
	blockCost  = blockBytes + 64
)

// The scope binds the content to one account and its owner. Its tick is the
// time of the last change: every change gets a later one, so that an entity tag
// is never used twice, also when the clock goes back. The root directory of a
// share is an entry without a parent. The foreign key on the parent makes it
// impossible to delete a directory that is not empty.
const schema = `CREATE TABLE IF NOT EXISTS azure_files_scope(
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), account TEXT NOT NULL, environment TEXT NOT NULL, owner TEXT NOT NULL, tick INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS azure_files_shares(
 id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE, tick INTEGER NOT NULL, modified INTEGER NOT NULL,
 quota INTEGER NOT NULL CHECK(quota>0), tier TEXT NOT NULL, tiered INTEGER NOT NULL, metadata TEXT NOT NULL CHECK(json_valid(metadata)));
CREATE TABLE IF NOT EXISTS azure_files_entries(
 id INTEGER PRIMARY KEY AUTOINCREMENT, share INTEGER NOT NULL REFERENCES azure_files_shares(id) ON DELETE CASCADE, parent INTEGER REFERENCES azure_files_entries(id),
 name TEXT NOT NULL, folded TEXT NOT NULL, directory INTEGER NOT NULL CHECK(directory IN(0,1)), size INTEGER NOT NULL CHECK(size>=0 AND (size=0 OR directory=0)),
 tick INTEGER NOT NULL, modified INTEGER NOT NULL, created INTEGER NOT NULL, written INTEGER NOT NULL, changed INTEGER NOT NULL, attributes INTEGER NOT NULL,
 metadata TEXT NOT NULL CHECK(json_valid(metadata)), content TEXT NOT NULL CHECK(json_valid(content)), copy TEXT NOT NULL CHECK(json_valid(copy)),
 lease TEXT NOT NULL, broken INTEGER NOT NULL CHECK(broken IN(0,1) AND (broken=0 OR lease<>'')), cost INTEGER NOT NULL, UNIQUE(parent,folded), CHECK((parent IS NULL)=(name='')));
CREATE UNIQUE INDEX IF NOT EXISTS azure_files_roots ON azure_files_entries(share) WHERE parent IS NULL;
CREATE INDEX IF NOT EXISTS azure_files_sizes ON azure_files_entries(share,size);
CREATE INDEX IF NOT EXISTS azure_files_costs ON azure_files_entries(cost);
CREATE TABLE IF NOT EXISTS azure_files_blocks(
 file INTEGER NOT NULL REFERENCES azure_files_entries(id) ON DELETE CASCADE, block INTEGER NOT NULL, pages INTEGER NOT NULL CHECK(pages BETWEEN 1 AND 255), data BLOB NOT NULL,
 UNIQUE(file,block));`

func initialize(db *sql.DB, cfg Config) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(schema); err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO azure_files_scope VALUES(1,?,?,?,0) ON CONFLICT DO NOTHING", cfg.Account, cfg.Environment, cfg.Owner); err != nil {
		return err
	}
	var account, environment, owner string
	if err := tx.QueryRow("SELECT account,environment,owner FROM azure_files_scope").Scan(&account, &environment, &owner); err != nil {
		return err
	}
	if account != cfg.Account || environment != cfg.Environment || owner != cfg.Owner {
		return errors.New("the shares in the state file belong to another account, environment or owner of Azure Files")
	}
	return tx.Commit()
}

// next is the tick of a change.
func (c *call) next() (tick int64, err error) {
	return tick, c.tx.QueryRow("UPDATE azure_files_scope SET tick=max(tick+1,?) RETURNING tick", c.now).Scan(&tick)
}

type share struct {
	id             int64
	name           string
	tick, modified int64
	quota          int64 // GiB
	tier           string
	tiered         int64 // when the tier was set, or 0
	metadata       map[string]string
}

const shareColumns = "SELECT id,name,tick,modified,quota,tier,tiered,metadata FROM azure_files_shares WHERE "

func (s *share) scan(scan func(...any) error) error {
	var metadata string
	if err := scan(&s.id, &s.name, &s.tick, &s.modified, &s.quota, &s.tier, &s.tiered, &metadata); err != nil {
		return err
	}
	return json.Unmarshal([]byte(metadata), &s.metadata)
}

func absent(err error, code string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return refuse(code)
	}
	return err
}

func (c *call) findShare() (*share, error) {
	var s share
	err := s.scan(c.tx.QueryRow(shareColumns+"name=?", c.share).Scan)
	return &s, absent(err, "ShareNotFound")
}

func pack(value map[string]string) string {
	if value == nil {
		return "{}"
	}
	data, _ := json.Marshal(value) // a map of texts has a form in JSON
	return string(data)
}

// saveShare stores the changes of a share.
func (c *call) saveShare(s *share) (err error) {
	if s.tick, err = c.next(); err != nil {
		return err
	}
	s.modified = c.now
	_, err = c.tx.Exec("UPDATE azure_files_shares SET tick=?,modified=?,quota=?,tier=?,tiered=?,metadata=? WHERE id=?", s.tick, s.modified, s.quota, s.tier, s.tiered, pack(s.metadata), s.id)
	return err
}

// facts are the times and the attributes of the file system.
type facts struct {
	created, written, changed int64
	attributes                int
}

// entry is a file or a directory.
type entry struct {
	id, share, parent int64
	name              string
	directory         bool
	size              int64
	tick, modified    int64
	facts
	metadata, content, copy map[string]string
	lease                   string
	broken                  bool
}

const entryColumns = `SELECT id,share,coalesce(parent,0),name,directory,size,tick,modified,created,written,changed,attributes,metadata,content,copy,lease,broken FROM azure_files_entries WHERE `

func (e *entry) scan(scan func(...any) error) error {
	var metadata, content, copied string
	if err := scan(&e.id, &e.share, &e.parent, &e.name, &e.directory, &e.size, &e.tick, &e.modified, &e.created, &e.written, &e.changed, &e.attributes, &metadata, &content, &copied, &e.lease, &e.broken); err != nil {
		return err
	}
	return errors.Join(json.Unmarshal([]byte(metadata), &e.metadata), json.Unmarshal([]byte(content), &e.content), json.Unmarshal([]byte(copied), &e.copy))
}

// child finds an entry of a directory. It is nil when there is none.
func (c *call) child(parent int64, name string) (*entry, error) {
	var e entry
	err := e.scan(c.tx.QueryRow(entryColumns+"parent=? AND folded=?", parent, fold(name)).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &e, err
}

// place is where a path leads: the directory, and what it has there. The path
// of the root directory has no parent.
type place struct {
	share  *share
	parent *entry
	name   string
	entry  *entry
	depth  int
}

func (c *call) locate(names []string) (*place, error) {
	s, err := c.findShare()
	if err != nil {
		return nil, err
	}
	var root entry
	if err := root.scan(c.tx.QueryRow(entryColumns+"share=? AND parent IS NULL", s.id).Scan); err != nil {
		return nil, err
	}
	p := &place{share: s, entry: &root, depth: len(names)}
	for _, name := range names {
		if p.entry == nil || !p.entry.directory {
			return nil, refuse("ParentNotFound")
		}
		p.parent, p.name = p.entry, name
		if p.entry, err = c.child(p.parent.id, name); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// find locates the file or directory in the path of the request.
func (c *call) find() (*place, error) {
	p, err := c.locate(c.names)
	switch {
	case err != nil:
		return nil, err
	case p.entry == nil:
		return nil, refuse("ResourceNotFound")
	case p.entry.directory != c.directory:
		return nil, refuse("ResourceTypeMismatch")
	}
	return p, nil
}

// save stores a changed entry, or a new one, whose id is 0. It checks the bounds.
func (c *call) save(s *share, e *entry) (err error) {
	if e.tick, err = c.next(); err != nil {
		return err
	}
	e.modified = c.now
	metadata, content, copied := pack(e.metadata), pack(e.content), pack(e.copy)
	cost := entryBytes + 2*len(e.name) + len(metadata) + len(content) + len(copied)
	if e.id == 0 {
		var n int
		if err := c.tx.QueryRow("SELECT count(*) FROM azure_files_entries").Scan(&n); err != nil {
			return err
		}
		if n >= maxEntries {
			return because("QuotaExceeded", "The simulator stores at most %d files and directories.", maxEntries)
		}
		result, err := c.tx.Exec("INSERT INTO azure_files_entries(share,parent,name,folded,directory,size,tick,modified,created,written,changed,attributes,metadata,content,copy,lease,broken,cost) VALUES(?,nullif(?,0),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			s.id, e.parent, e.name, fold(e.name), e.directory, e.size, e.tick, e.modified, e.created, e.written, e.changed, e.attributes, metadata, content, copied, e.lease, e.broken, cost)
		if err == nil {
			e.id, err = result.LastInsertId()
		}
		if err != nil {
			return err
		}
	} else if _, err := c.tx.Exec("UPDATE azure_files_entries SET parent=nullif(?,0),name=?,folded=?,size=?,tick=?,modified=?,created=?,written=?,changed=?,attributes=?,metadata=?,content=?,copy=?,lease=?,broken=?,cost=? WHERE id=?",
		e.parent, e.name, fold(e.name), e.size, e.tick, e.modified, e.created, e.written, e.changed, e.attributes, metadata, content, copied, e.lease, e.broken, cost, e.id); err != nil {
		return err
	}
	return c.bound()
}

// bound checks the bytes of the account after a change, whose transaction a
// refusal takes back.
func (c *call) bound() error {
	var n int64
	if err := c.tx.QueryRow("SELECT (SELECT coalesce(sum(cost),0) FROM azure_files_entries)+?*(SELECT count(*) FROM azure_files_blocks)", blockCost).Scan(&n); err != nil {
		return err
	}
	if n > maxStoredBytes {
		return because("QuotaExceeded", "The simulator stores at most %d MiB in all shares.", maxStoredBytes>>20)
	}
	return nil
}

// room refuses a file that makes the share larger than its quota.
func (c *call) room(s *share, id, old, size int64) error {
	if size > maxFile {
		return because("OutOfRangeInput", "A file of the simulator has at most %d MiB.", maxFile>>20)
	}
	if size <= old {
		return nil
	}
	var used int64
	if err := c.tx.QueryRow("SELECT coalesce(sum(size),0) FROM azure_files_entries WHERE share=? AND id<>?", s.id, id).Scan(&used); err != nil {
		return err
	}
	if used+size > s.quota<<30 {
		return refuse("ShareSizeLimitReached")
	}
	return nil
}

func (c *call) block(file, block int64) (pages int, data []byte, err error) {
	err = c.tx.QueryRow("SELECT pages,data FROM azure_files_blocks WHERE file=? AND block=?", file, block).Scan(&pages, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, make([]byte, blockBytes), nil
	}
	return pages, data, err
}

// put writes data into a file.
func (c *call) put(file, at int64, data []byte) error {
	statement, err := c.tx.Prepare("INSERT INTO azure_files_blocks VALUES(?,?,?,?) ON CONFLICT(file,block) DO UPDATE SET pages=excluded.pages,data=excluded.data")
	if err != nil {
		return err
	}
	defer func() { _ = statement.Close() }()
	for len(data) > 0 {
		block, start := at/blockBytes, int(at%blockBytes)
		n := min(blockBytes-start, len(data))
		pages, whole := allPages, data[:n]
		if n < blockBytes {
			old, stored, err := c.block(file, block)
			if err != nil {
				return err
			}
			copy(stored[start:], data[:n])
			pages, whole = old|written(start, start+n), stored
		}
		if _, err := statement.Exec(file, block, pages, whole); err != nil {
			return err
		}
		at, data = at+int64(n), data[n:]
	}
	return nil
}

// written are the pages of a block with the bytes from start to end.
func written(start, end int) int {
	return (1<<((end+pageBytes-1)/pageBytes) - 1) &^ (1<<(start/pageBytes) - 1)
}

// clear frees the pages from the byte at to the byte before end. Both are borders
// of pages, and at is not behind end.
func (c *call) clear(file, at, end int64) error {
	for _, edge := range []int64{at, end} {
		block := edge / blockBytes
		if edge%blockBytes == 0 {
			continue
		}
		pages, data, err := c.block(file, block)
		if err != nil {
			return err
		}
		start, stop := int(max(at-block*blockBytes, 0)), int(min(end-block*blockBytes, blockBytes))
		clear(data[start:stop])
		if pages &^= written(start, stop); pages == 0 {
			_, err = c.tx.Exec("DELETE FROM azure_files_blocks WHERE file=? AND block=?", file, block)
		} else {
			_, err = c.tx.Exec("UPDATE azure_files_blocks SET pages=?,data=? WHERE file=? AND block=?", pages, data, file, block)
		}
		if err != nil {
			return err
		}
	}
	_, err := c.tx.Exec("DELETE FROM azure_files_blocks WHERE file=? AND block>=? AND block<?", file, (at+blockBytes-1)/blockBytes, end/blockBytes)
	return err
}

// resize cuts the content behind the end of the file.
func (c *call) resize(e *entry, size int64) error {
	if size < e.size {
		border := (size + pageBytes - 1) / pageBytes * pageBytes
		if err := c.clear(e.id, border, (e.size+blockBytes-1)/blockBytes*blockBytes); err != nil {
			return err
		}
		if border > size { // the end is inside a page, whose rest must read as zeros
			_, data, err := c.block(e.id, size/blockBytes)
			if err != nil {
				return err
			}
			start := size % blockBytes
			clear(data[start : start+border-size])
			if _, err := c.tx.Exec("UPDATE azure_files_blocks SET data=? WHERE file=? AND block=?", data, e.id, size/blockBytes); err != nil {
				return err
			}
		}
	}
	e.size = size
	return nil
}

// extent is a part of a file with content.
type extent struct{ first, last int64 }

// extents are the parts of a file with content, between two bytes.
func (c *call) extents(e *entry, first, last int64) ([]extent, error) {
	rows, err := c.tx.Query("SELECT block,pages FROM azure_files_blocks WHERE file=? AND block BETWEEN ? AND ? ORDER BY block", e.id, first/blockBytes, last/blockBytes)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	list := []extent{}
	for rows.Next() {
		var block int64
		var pages uint
		if err := rows.Scan(&block, &pages); err != nil {
			return nil, err
		}
		for pages != 0 {
			page := bits.TrailingZeros(pages)
			pages &= pages - 1
			at := block*blockBytes + int64(page)*pageBytes
			part := extent{max(at, first), min(at+pageBytes-1, last, e.size-1)}
			if n := len(list); part.last < part.first {
				continue
			} else if n > 0 && list[n-1].last+1 == part.first {
				list[n-1].last = part.last
			} else {
				list = append(list, part)
			}
		}
	}
	return list, rows.Err()
}

// content is a part of a file, which had the tick when the answer began.
type content struct{ file, tick, at, end int64 }

const sendBytes = 1 << 20

// send reads the part piece by piece, so that a slow client does not hold the
// state file. A change of the file ends the answer before its length.
func (h *Handler) send(ctx context.Context, w io.Writer, c *content) error {
	for c.at < c.end {
		n := min(c.end-c.at, sendBytes-c.at%sendBytes)
		piece, err := h.read(ctx, c, c.at, n)
		if err != nil {
			return err
		}
		if _, err := w.Write(piece); err != nil {
			return err
		}
		c.at += n
	}
	return nil
}

func (h *Handler) read(ctx context.Context, c *content, at, n int64) ([]byte, error) {
	out := make([]byte, n)
	rows, err := h.db.QueryContext(ctx, "SELECT block,data FROM azure_files_blocks WHERE file=? AND block BETWEEN ? AND ?", c.file, at/blockBytes, (at+n-1)/blockBytes)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var block int64
		var data []byte
		if err := rows.Scan(&block, &data); err != nil {
			return nil, err
		}
		if start := block*blockBytes - at; start < 0 {
			copy(out, data[-start:])
		} else {
			copy(out[start:], data)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var tick int64
	if err := h.db.QueryRowContext(ctx, "SELECT tick FROM azure_files_entries WHERE id=?", c.file).Scan(&tick); err != nil {
		return nil, err
	}
	if tick != c.tick {
		return nil, errChanged
	}
	return out, nil
}

var errChanged = errors.New("the file changed while it was read")
