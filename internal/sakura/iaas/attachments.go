package iaas

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// labels are the tags and the icon of a server or a disk, whose own tables stay as they were.
// A nil member was not in the request.
type labels struct {
	tags *[]string
	icon *int64
}

// holder names the label table of a server or a disk.
type holder string

const (
	onServer holder = "sakura_server_labels"
	onDisk   holder = "sakura_disk_labels"
)

func parseLabels(fields map[string]any) (l labels, e error) {
	if v, ok := fields["Tags"]; ok {
		tags, e := parseTags(v)
		if e != nil {
			return l, e
		}
		l.tags = &tags
	}
	if v, ok := fields["Icon"]; ok {
		icon, e := reference("Icon", v)
		if e != nil {
			return l, e
		}
		l.icon = &icon
	}
	return l, nil
}

// label stores the requested labels and tells whether they differ from the stored ones.
func (u unit) label(h holder, id int64, l labels) (bool, error) {
	oldTags, old, e := u.labelsOf(h, id)
	if e != nil {
		return false, e
	}
	tags, icon := oldTags, old.ID
	if l.tags != nil {
		tags = *l.tags
	}
	if l.icon != nil {
		icon = *l.icon
	}
	if slices.Equal(tags, oldTags) && icon == old.ID {
		return false, nil
	}
	b, e := json.Marshal(append([]string{}, tags...))
	if e != nil {
		return false, e
	}
	if e = u.unlabel(h, id); e != nil {
		return false, e
	}
	return true, ack(u.exec(invalid("Icon %d does not exist", icon), nil,
		"INSERT INTO "+string(h)+"(id,tags,icon) VALUES(?,?,NULLIF(?,0))", id, string(b), icon))
}
func (u unit) unlabel(h holder, id int64) error {
	_, e := u.exec(nil, nil, "DELETE FROM "+string(h)+" WHERE id=?", id)
	return e
}
func (u unit) labelsOf(h holder, id int64) (tags []string, icon link, e error) {
	var b []byte
	e = u.tx.QueryRowContext(u.ctx, "SELECT l.tags,COALESCE(l.icon,0),COALESCE(r.name,'') FROM "+string(h)+" l LEFT JOIN sakura_resources r ON r.id=l.icon WHERE l.id=?", id).Scan(&b, &icon.ID, &icon.Name)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, icon, nil
	}
	if e == nil && json.Unmarshal(b, &tags) != nil {
		e = ErrCorrupt
	}
	return tags, icon, e
}
func (u unit) labelView(h holder, id int64) ([]string, *iconRef, error) {
	tags, icon, e := u.labelsOf(h, id)
	return tags, icon.icon(), e
}

// The answers for a server and a disk leave out what is not attached, so they stay as the
// API reference describes them until something is.
type (
	serverRow struct {
		ID, Name, Description string
		ServerPlan            struct {
			// The reference documents a search for the ID of a plan, but not the ID of this
			// plan, so no server has one and none matches.
			ID            *int64 `json:",omitempty"`
			CPU, MemoryMB int
		}
		Tags                  []string   `json:",omitempty"`
		Icon                  *iconRef   `json:",omitempty"`
		Interfaces            []nic      `json:",omitempty"`
		Disks                 []heldDisk `json:",omitempty"`
		CreatedAt, ModifiedAt string
	}
	heldDisk struct {
		ID, Name, Connection string
		ConnectionOrder      int
		SizeMB               int64
	}
	diskRow struct {
		ID, Name, Description string
		SizeMB                int
		Plan                  struct{ ID int }
		Connection            string
		Tags                  []string `json:",omitempty"`
		Icon                  *iconRef `json:",omitempty"`
		Server                *ref     `json:",omitempty"`
		CreatedAt, ModifiedAt string
	}
)

func (u unit) serverView(s Server) (row serverRow, e error) {
	row = serverRow{ID: idText(s.ID), Name: s.Name, Description: s.Description,
		CreatedAt: s.Created.Format(time.RFC3339Nano), ModifiedAt: s.Modified.Format(time.RFC3339Nano)}
	row.ServerPlan.CPU, row.ServerPlan.MemoryMB = s.CPU, s.MemoryMB
	if row.Tags, row.Icon, e = u.labelView(onServer, s.ID); e != nil {
		return row, e
	}
	held, e := u.resources("interface", " AND r.server=?", s.ID)
	if e != nil {
		return row, e
	}
	row.Interfaces = make([]nic, len(held))
	for i, r := range held {
		row.Interfaces[i] = r.nic()
	}
	connected, e := u.disksOf(s.ID)
	if e != nil {
		return row, e
	}
	row.Disks = make([]heldDisk, len(connected))
	for i, id := range connected {
		d := heldDisk{ID: idText(id), ConnectionOrder: i + 1}
		if e = u.tx.QueryRowContext(u.ctx, "SELECT name,connection,size_mb FROM sakura_disks WHERE id=?", id).Scan(&d.Name, &d.Connection, &d.SizeMB); e != nil {
			return row, e
		}
		row.Disks[i] = d
	}
	return row, nil
}
func (u unit) diskView(d Disk) (row diskRow, e error) {
	row = diskRow{ID: idText(d.ID), Name: d.Name, Description: d.Description, SizeMB: d.SizeMB, Connection: d.Connection,
		CreatedAt: d.Created.Format(time.RFC3339Nano), ModifiedAt: d.Modified.Format(time.RFC3339Nano)}
	row.Plan.ID = d.PlanID
	if row.Tags, row.Icon, e = u.labelView(onDisk, d.ID); e != nil {
		return row, e
	}
	server, e := u.number("SELECT COALESCE(MAX(server),0) FROM sakura_attachments WHERE disk=?", d.ID)
	if e != nil || server == 0 {
		return row, e
	}
	row.Server = &ref{ID: idText(server)}
	return row, u.tx.QueryRowContext(u.ctx, "SELECT name FROM sakura_servers WHERE id=?", server).Scan(&row.Server.Name)
}

// disksOf answers the disks of a server in the order in which they were connected.
func (u unit) disksOf(server int64) ([]int64, error) {
	rows, e := u.tx.QueryContext(u.ctx, "SELECT disk FROM sakura_attachments WHERE server=? ORDER BY position", server)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var disks []int64
	for rows.Next() {
		var id int64
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		disks = append(disks, id)
	}
	return disks, rows.Err()
}

// attach connects a disk to a server; the table admits one server for each disk.
func (u unit) attach(disk, server int64) error {
	connected, e := u.disksOf(server)
	if e != nil {
		return e
	}
	if len(connected) >= maxServerDisks {
		return overQuota("A server holds at most %d disks", maxServerDisks)
	}
	return ack(u.exec(missing("Server %d not found", server), conflict("Disk %d is already connected to a server", disk),
		"INSERT INTO sakura_attachments(disk,server) VALUES(?,?)", disk, server))
}
func (u unit) detach(disk int64) error {
	done, e := u.exec(nil, nil, "DELETE FROM sakura_attachments WHERE disk=?", disk)
	if e != nil {
		return e
	}
	if n, e := done.RowsAffected(); e != nil || n == 1 {
		return e
	}
	return conflict("Disk %d is not connected to a server", disk)
}

// releaseServer removes what belongs to a server: its interfaces, its labels and its disk
// connections. The disks themselves stay.
func (u unit) releaseServer(id int64) error {
	disks, e := u.disksOf(id)
	if e != nil {
		return e
	}
	for _, disk := range disks {
		if e = u.detach(disk); e != nil {
			return e
		}
	}
	for _, query := range []string{
		"DELETE FROM sakura_links WHERE id IN (SELECT id FROM sakura_resources WHERE server=?)",
		"DELETE FROM sakura_resources WHERE server=?",
		"DELETE FROM sakura_server_labels WHERE id=?",
	} {
		if _, e = u.exec(nil, nil, query, id); e != nil {
			return e
		}
	}
	return nil
}
