package claudeplatform

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// MaxWorkspaces is the documented limit. Archived workspaces and the default
	// workspace do not count.
	MaxWorkspaces = 1000
	// MaxWorkspaceRecords is a local limit: an archived workspace is never deleted.
	MaxWorkspaceRecords = 5000
	MaxTags             = 50 // A local limit, like the lengths of keys and values.
	maxTagKey           = 128
	maxTagValue         = 256
	maxTagBytes         = 8 << 10 // All tags of a workspace: a page can hold 1,000 workspaces.
	defaultColor        = "#6C5BB9"
)

var (
	workspaceID  = regexp.MustCompile(`^wrkspc_[A-Za-z0-9]{1,64}$`)
	displayColor = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
)

func ValidWorkspaceID(id string) bool { return workspaceID.MatchString(id) }

// ARN names a workspace in the IAM policies of its Region.
func ARN(region, id string) string {
	return "arn:aws:" + Service + ":" + region + ":000000000000:workspace/" + id
}

type DataResidency struct {
	AllowedInferenceGeos string `json:"allowed_inference_geos"`
	DefaultInferenceGeo  string `json:"default_inference_geo"`
	WorkspaceGeo         string `json:"workspace_geo"`
}

type Workspace struct {
	Type          string            `json:"type"`
	ID            string            `json:"id"`
	ArchivedAt    *time.Time        `json:"archived_at"`
	CompartmentID string            `json:"compartment_id"`
	CreatedAt     time.Time         `json:"created_at"`
	DataResidency DataResidency     `json:"data_residency"`
	DisplayColor  string            `json:"display_color"`
	ExternalKeyID *string           `json:"external_key_id"` // Always null: customer-managed keys are not available.
	Name          string            `json:"name"`
	Tags          map[string]string `json:"tags"`
	UserProfileID *string           `json:"user_profile_id"` // Always null: user profiles are not available.
}

// Change holds the members that a request sets. A tag without a value is removed.
type Change struct {
	Name, Color *string
	Tags        map[string]*string
}

type WorkspaceList struct {
	After, Before     string
	Limit             int
	IDs               []string
	Archived, Default bool
}

type WorkspacePage struct {
	Data    []Workspace `json:"data"`
	FirstID *string     `json:"first_id"`
	HasMore bool        `json:"has_more"`
	LastID  *string     `json:"last_id"`
}

func workspace(id, name, color, compartment string, created time.Time) Workspace {
	return Workspace{Type: "workspace", ID: id, Name: name, DisplayColor: color, CompartmentID: compartment, CreatedAt: created.UTC(),
		DataResidency: DataResidency{"unrestricted", "global", "us"}, Tags: map[string]string{}}
}

// DefaultID is the ID of the default workspace of a Region. The simulator has no
// sign-up that could create this workspace, so its ID is computed.
func DefaultID(region string) string {
	return "wrkspc_01" + fixedText("default workspace " + region)[:22]
}

// read returns sql.ErrNoRows for an ID that this Region does not have. The
// default workspace has no row until a request changes it.
func read(ctx context.Context, tx *sql.Tx, region, id string) (Workspace, error) {
	var name, color, compartment, tags string
	var created int64
	var archived sql.NullInt64
	err := tx.QueryRowContext(ctx, "SELECT name,color,compartment,tags,created_ms,archived_ms FROM aws_claude_workspaces WHERE id=? AND region=?", id, region).
		Scan(&name, &color, &compartment, &tags, &created, &archived)
	if errors.Is(err, sql.ErrNoRows) && id == DefaultID(region) {
		return workspace(id, "Default", defaultColor, uuid(fixedText("default compartment "+region)), time.UnixMilli(0)), nil
	}
	if err != nil {
		return Workspace{}, err
	}
	w := workspace(id, name, color, compartment, time.UnixMilli(created))
	if archived.Valid {
		w.ArchivedAt = moment(archived.Int64)
	}
	err = json.Unmarshal([]byte(tags), &w.Tags)
	return w, err
}

func moment(milliseconds int64) *time.Time {
	at := time.UnixMilli(milliseconds).UTC()
	return &at
}

func uuid(random string) string {
	id := fmt.Sprintf("%x", random[:16])
	return id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
}

func save(ctx context.Context, tx *sql.Tx, region string, w Workspace) error {
	tags, err := json.Marshal(w.Tags)
	if err != nil {
		return err
	}
	var archived any
	if w.ArchivedAt != nil {
		archived = w.ArchivedAt.UnixMilli()
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO aws_claude_workspaces(id,region,name,color,compartment,tags,created_ms,archived_ms) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET name=excluded.name,color=excluded.color,tags=excluded.tags,archived_ms=excluded.archived_ms`,
		w.ID, region, w.Name, w.DisplayColor, w.CompartmentID, string(tags), w.CreatedAt.UnixMilli(), archived)
	return err
}

// find authorizes an action with the tags that the workspace has in this
// transaction. A caller without the permission cannot tell whether an ID exists.
func find(ctx context.Context, tx *sql.Tx, region, id, action string, allow Authorize) (Workspace, error) {
	w, err := read(ctx, tx, region, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, err
	}
	if denied := allow(action, ARN(region, id), w.Tags); denied != nil {
		return Workspace{}, denied
	}
	if err != nil {
		return Workspace{}, Missing("Workspace %s was not found in %s.", id, region)
	}
	return w, nil
}

// admit is find for a request that uses what a workspace holds.
func admit(ctx context.Context, tx *sql.Tx, region, id, action string, allow Authorize) error {
	w, err := find(ctx, tx, region, id, action, allow)
	if err == nil && w.ArchivedAt != nil {
		err = Invalid("Workspace %s is archived.", id)
	}
	return err
}

// Admit checks that the caller may use a workspace before a request body is read.
func (s *Store) Admit(ctx context.Context, region, id, action string, allow Authorize) error {
	return s.transact(ctx, func(tx *sql.Tx) error { return admit(ctx, tx, region, id, action, allow) })
}

func (w *Workspace) apply(in Change) error {
	if in.Name != nil {
		if n := utf8.RuneCountInString(*in.Name); n < 1 || n > 255 {
			return Invalid("name must contain 1 to 255 characters.")
		}
		w.Name = *in.Name
	}
	if in.Color != nil {
		if !displayColor.MatchString(*in.Color) {
			return Invalid("display_color must be a hex color such as %s.", defaultColor)
		}
		w.DisplayColor = *in.Color
	}
	for key, value := range in.Tags {
		if strings.HasPrefix(key, "anthropic") {
			return Invalid("Tag keys may not begin with anthropic.")
		}
		if value == nil {
			delete(w.Tags, key)
			continue
		}
		if key == "" || utf8.RuneCountInString(key) > maxTagKey || utf8.RuneCountInString(*value) > maxTagValue {
			return Invalid("The simulator accepts tag keys of 1 to %d characters and values of at most %d characters.", maxTagKey, maxTagValue)
		}
		w.Tags[key] = *value
	}
	if len(w.Tags) > MaxTags {
		return Invalid("The simulator accepts at most %d tags on a workspace.", MaxTags)
	}
	size := 0
	for key, value := range w.Tags {
		size += len(key) + len(value)
	}
	if size > maxTagBytes {
		return Invalid("The simulator accepts at most %d KiB of tag keys and values on a workspace.", maxTagBytes>>10)
	}
	for key := range w.Tags {
		for other := range w.Tags {
			// The policy evaluator compares keys like this. No condition would
			// match two such tags, not even one that denies.
			if key != other && strings.EqualFold(key, other) {
				return Invalid("Two tag keys may not differ only in their case.")
			}
		}
	}
	return nil
}

func (s *Store) CreateWorkspace(ctx context.Context, region string, in Change, allow Authorize) (Workspace, error) {
	if err := allow("CreateWorkspace", "*", nil); err != nil {
		return Workspace{}, err
	}
	if in.Name == nil {
		return Workspace{}, Invalid("name is required.")
	}
	w := workspace(newID("wrkspc"), "", defaultColor, uuid(rand.Text()), *moment(time.Now().UnixMilli()))
	if err := w.apply(in); err != nil {
		return Workspace{}, err
	}
	return w, s.transact(ctx, func(tx *sql.Tx) error {
		var active, all int
		// The row of a changed default workspace has no creation time.
		err := tx.QueryRowContext(ctx, "SELECT count(*) FILTER (WHERE archived_ms IS NULL),count(*) FROM aws_claude_workspaces WHERE created_ms>0").Scan(&active, &all)
		if err != nil {
			return err
		}
		if active >= MaxWorkspaces {
			return Invalid("Workspace limit reached")
		}
		if all >= MaxWorkspaceRecords {
			return Invalid("The simulator keeps at most %d workspaces, archived ones included.", MaxWorkspaceRecords)
		}
		return save(ctx, tx, region, w)
	})
}

func (s *Store) GetWorkspace(ctx context.Context, region, id string, allow Authorize) (w Workspace, err error) {
	err = s.transact(ctx, func(tx *sql.Tx) error {
		w, err = find(ctx, tx, region, id, "GetWorkspace", allow)
		return err
	})
	return w, err
}

func (s *Store) UpdateWorkspace(ctx context.Context, region, id string, in Change, allow Authorize) (w Workspace, err error) {
	err = s.transact(ctx, func(tx *sql.Tx) error {
		if w, err = find(ctx, tx, region, id, "UpdateWorkspace", allow); err != nil {
			return err
		}
		if w.ArchivedAt != nil {
			return Invalid("An archived workspace cannot be changed.")
		}
		if id == DefaultID(region) && in.Name != nil && *in.Name != w.Name {
			return Invalid("The default workspace cannot be renamed.")
		}
		if err := w.apply(in); err != nil {
			return err
		}
		return save(ctx, tx, region, w)
	})
	return w, err
}

// ArchiveWorkspace cannot be undone. A second request returns the same time.
// Nobody can reach the files of an archived workspace any more, so they are
// deleted instead of using the storage of the team for ever.
func (s *Store) ArchiveWorkspace(ctx context.Context, region, id string, allow Authorize) (w Workspace, err error) {
	err = s.transact(ctx, func(tx *sql.Tx) error {
		if w, err = find(ctx, tx, region, id, "ArchiveWorkspace", allow); err != nil || w.ArchivedAt != nil {
			return err
		}
		if id == DefaultID(region) {
			return Invalid("The default workspace cannot be archived.")
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM aws_claude_files WHERE workspace=?", id); err != nil {
			return err
		}
		w.ArchivedAt = moment(time.Now().UnixMilli())
		return save(ctx, tx, region, w)
	})
	return w, err
}

// ListWorkspaces lists the workspaces of a Region in the order of their creation.
func (s *Store) ListWorkspaces(ctx context.Context, region string, in WorkspaceList, allow Authorize) (WorkspacePage, error) {
	if err := allow("ListWorkspaces", "*", nil); err != nil {
		return WorkspacePage{}, err
	}
	page := WorkspacePage{Data: []Workspace{}}
	err := s.transact(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT id,archived_ms IS NULL FROM aws_claude_workspaces WHERE region=? AND id<>? ORDER BY seq", region, DefaultID(region))
		if err != nil {
			return err
		}
		defer rows.Close()
		ids, shown := []string{DefaultID(region)}, map[string]bool{DefaultID(region): in.Default}
		for rows.Next() {
			var id string
			var active bool
			if err := rows.Scan(&id, &active); err != nil {
				return err
			}
			ids, shown[id] = append(ids, id), active || in.Archived
		}
		if err := rows.Err(); err != nil {
			return err
		}
		listed := func(id string) bool { return shown[id] && (len(in.IDs) == 0 || slices.Contains(in.IDs, id)) }
		if ids, page.HasMore, err = Window(ids, listed, in.After, in.Before, in.Limit); err != nil {
			return err
		}
		for _, id := range ids {
			w, err := read(ctx, tx, region, id)
			if err != nil {
				return err
			}
			page.Data = append(page.Data, w)
		}
		if len(ids) > 0 {
			page.FirstID, page.LastID = &ids[0], &ids[len(ids)-1]
		}
		return nil
	})
	return page, err
}

// Window returns the page next to a cursor, and whether more IDs follow in that
// direction. A cursor stays valid when its own ID is no longer listed, for
// example because the workspace was archived between two pages.
func Window(ids []string, listed func(string) bool, after, before string, limit int) (page []string, more bool, err error) {
	if after != "" && before != "" {
		return nil, false, Invalid("after_id and before_id cannot be used together.")
	}
	if after != "" || before != "" {
		at := slices.Index(ids, after+before)
		if at < 0 {
			return nil, false, Invalid("%s does not name an object in this list.", after+before)
		}
		if after != "" {
			ids = ids[at+1:]
		} else {
			ids = ids[:at]
		}
	}
	for _, id := range ids {
		if listed(id) {
			page = append(page, id)
		}
	}
	if len(page) <= limit {
		return page, false, nil
	}
	if before != "" {
		return page[len(page)-limit:], true, nil
	}
	return page[:limit], true, nil
}
