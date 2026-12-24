package iaas

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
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
	oldTags, oldIcon, e := u.labelsOf(h, id)
	if e != nil {
		return false, e
	}
	tags, icon := oldTags, oldIcon
	if l.tags != nil {
		tags = *l.tags
	}
	if l.icon != nil {
		icon = *l.icon
	}
	if slices.Equal(tags, oldTags) && icon == oldIcon {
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
func (u unit) labelsOf(h holder, id int64) (tags []string, icon int64, e error) {
	var b []byte
	e = u.tx.QueryRowContext(u.ctx, "SELECT tags,COALESCE(icon,0) FROM "+string(h)+" WHERE id=?", id).Scan(&b, &icon)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if e == nil && json.Unmarshal(b, &tags) != nil {
		e = ErrCorrupt
	}
	return tags, icon, e
}
func (u unit) labelView(h holder, id int64, v map[string]any) error {
	tags, icon, e := u.labelsOf(h, id)
	if e != nil {
		return e
	}
	v["Tags"] = append([]string{}, tags...)
	v["Icon"], e = u.iconView(icon)
	return e
}

// serverView adds the labels, the interfaces and the disks of a server. bare drops the empty ones.
func (u unit) serverView(s Server) (map[string]any, error) {
	v := projectServer(s)
	if e := u.labelView(onServer, s.ID, v); e != nil {
		return nil, e
	}
	held, e := u.resources("interface", " AND r.server=?", s.ID)
	if e != nil {
		return nil, e
	}
	interfaces, e := u.views(held)
	if e != nil {
		return nil, e
	}
	for _, i := range interfaces {
		delete(i, "Server")
	}
	connected, e := u.disksOf(s.ID)
	if e != nil {
		return nil, e
	}
	disks := make([]map[string]any, len(connected))
	for i, id := range connected {
		var name, connection string
		var size int64
		if e = u.tx.QueryRowContext(u.ctx, "SELECT name,connection,size_mb FROM sakura_disks WHERE id=?", id).Scan(&name, &connection, &size); e != nil {
			return nil, e
		}
		disks[i] = map[string]any{"ID": idText(id), "Name": name, "Connection": connection, "ConnectionOrder": i + 1, "SizeMB": size}
	}
	v["Interfaces"], v["Disks"] = interfaces, disks
	return v, nil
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

// diskView adds the labels of a disk and the server that it is connected to.
func (u unit) diskView(d Disk) (map[string]any, error) {
	v := projectDisk(d)
	v["Server"] = nil
	if e := u.labelView(onDisk, d.ID, v); e != nil {
		return nil, e
	}
	id, e := u.number("SELECT COALESCE(MAX(server),0) FROM sakura_attachments WHERE disk=?", d.ID)
	if e == nil && id != 0 {
		v["Server"], e = u.serverRef(id)
	}
	return v, e
}
func (u unit) serverRef(id int64) (any, error) {
	var name string
	e := u.tx.QueryRowContext(u.ctx, "SELECT name FROM sakura_servers WHERE id=?", id).Scan(&name)
	return map[string]any{"ID": idText(id), "Name": name}, e
}

// bare drops the empty members, so a server or a disk that nothing is attached to keeps
// the answer that the API reference describes.
func bare(v map[string]any) map[string]any {
	for _, key := range []string{"Tags", "Icon", "Interfaces", "Disks", "Server"} {
		switch value := v[key].(type) {
		case nil:
			delete(v, key)
		case []string:
			if len(value) == 0 {
				delete(v, key)
			}
		case []any:
			if len(value) == 0 {
				delete(v, key)
			}
		case []map[string]any:
			if len(value) == 0 {
				delete(v, key)
			}
		}
	}
	return v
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
