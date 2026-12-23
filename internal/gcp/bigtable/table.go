package bigtable

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	maxFamilies = 100     // in a table; Bigtable recommends no more
	maxRule     = 4 << 10 // bytes of the JSON text of a garbage collection rule
)

var familyID = regexp.MustCompile(`^[-_.a-zA-Z0-9]{1,64}$`)

// table is a Table. Its rows are in gcp_bigtable_cells.
type table struct {
	Name               string             `json:"name,omitempty"`
	ColumnFamilies     byID[columnFamily] `json:"columnFamilies,omitempty"`
	Granularity        string             `json:"granularity,omitempty"`
	DeletionProtection bool               `json:"deletionProtection,omitempty"`
}

type columnFamily struct {
	GCRule *gcRule `json:"gcRule,omitempty"`
}

func (t table) named(name string) any { t.Name = name; return t }

// deletable refuses what deletionProtection prohibits.
func (t *table) deletable(name string) error {
	if t.DeletionProtection {
		return failedPrecondition(name + " has deletionProtection. The table, its column families and its instance cannot be deleted until an update turns that off.")
	}
	return nil
}

// family refuses a column family that the table does not have.
func (t *table) family(id string) error {
	if _, ok := t.ColumnFamilies[id]; !ok {
		return notFound(fmt.Sprintf("Column family %.64q", id))
	}
	return nil
}

func (t *table) addFamily(id string, f columnFamily) error {
	if !familyID.MatchString(id) {
		return invalid("A column family ID must have 1 to 64 letters, digits, hyphens, underscores and dots.")
	}
	if _, exists := t.ColumnFamilies[id]; exists {
		return alreadyExists("Column family " + id)
	}
	if len(t.ColumnFamilies) >= maxFamilies {
		return exhausted("The simulator stores at most " + strconv.Itoa(maxFamilies) + " column families in a table.")
	}
	t.ColumnFamilies[id] = f
	return nil
}

// live returns the cells of a row that no garbage collection rule selects.
// Bigtable collects them within about a week; here they are never read.
func (t *table) live(cells []cell, now int64) []cell {
	kept := make([]cell, 0, len(cells))
	newer := 0 // versions of the same column before this one
	for i, c := range cells {
		if newer++; i == 0 || !c.sameColumn(cells[i-1]) {
			newer = 0
		}
		if rule := t.ColumnFamilies[c.family].GCRule; rule == nil || !rule.selects(newer, c.stamp, now) {
			kept = append(kept, c)
		}
	}
	return kept
}

// gcRule is a GcRule. One without members selects nothing.
type gcRule struct {
	MaxNumVersions *int32   `json:"maxNumVersions,omitempty"`
	MaxAge         *age     `json:"maxAge,omitempty"`
	Intersection   *gcRules `json:"intersection,omitempty"`
	Union          *gcRules `json:"union,omitempty"`
}

type gcRules struct {
	Rules []gcRule `json:"rules"`
}

func (g *gcRule) UnmarshalJSON(raw []byte) error {
	if len(raw) > maxRule || string(raw) == "null" {
		return jsonwire.Refusal("A gcRule must be an object of at most " + strconv.Itoa(maxRule>>10) + " KiB.")
	}
	type plain gcRule
	if err := jsonwire.ShapeOf(reflect.TypeFor[plain]()).Decode(raw, "gcRule", unread, (*plain)(g)); err != nil {
		return err
	}
	if g.MaxNumVersions != nil && *g.MaxNumVersions < 1 {
		return jsonwire.Refusal("maxNumVersions must be at least 1.")
	}
	nested := []gcRule{}
	for _, list := range []*gcRules{g.Intersection, g.Union} {
		if list == nil {
			continue
		}
		if nested = list.Rules; len(nested) == 0 {
			return jsonwire.Refusal("An intersection or a union must have rules.")
		}
	}
	if members(*g) > 1 || slices.ContainsFunc(nested, func(r gcRule) bool { return members(r) == 0 }) {
		return jsonwire.Refusal("A gcRule must have one of maxNumVersions, maxAge, intersection and union.")
	}
	return nil
}

// members counts the set members of a message whose members are pointers,
// that is of a oneof.
func members(message any) (set int) {
	for _, member := range reflect.ValueOf(message).Fields() {
		if !member.IsNil() {
			set++
		}
	}
	return set
}

// selects reports if a cell is garbage; newer is the number of later versions.
func (g *gcRule) selects(newer int, stamp, now int64) bool {
	one := func(r gcRule) bool { return r.selects(newer, stamp, now) }
	switch {
	case g.MaxNumVersions != nil:
		return newer >= int(*g.MaxNumVersions)
	case g.MaxAge != nil:
		return stamp < now-int64(*g.MaxAge)
	case g.Intersection != nil:
		return !slices.ContainsFunc(g.Intersection.Rules, func(r gcRule) bool { return !one(r) })
	case g.Union != nil:
		return slices.ContainsFunc(g.Union.Rules, one)
	}
	return false
}

// age is a Duration in microseconds.
type age int64

var duration = regexp.MustCompile(`^"([0-9]{1,12})(?:\.([0-9]{1,9}))?s"$`)

func (a *age) UnmarshalJSON(raw []byte) error {
	parts := duration.FindSubmatch(raw)
	if parts == nil {
		return jsonwire.Refusal(`maxAge must be a duration such as "86400s".`)
	}
	micros, err := strconv.ParseInt(string(parts[1])+(string(parts[2]) + "000000")[:6], 10, 64)
	if err != nil || micros < 1000 || micros > 315_576_000_000*1_000_000 {
		return jsonwire.Refusal("maxAge must be from one millisecond to 315,576,000,000 seconds.")
	}
	*a = age(micros)
	return nil
}

func (a age) MarshalJSON() ([]byte, error) {
	fraction := strings.TrimSuffix(fmt.Sprintf(".%06d", a%1_000_000), "000")
	return json.Marshal(fmt.Sprintf("%d%ss", a/1_000_000, strings.TrimSuffix(fraction, ".000")))
}

type createTable struct {
	Parent  string `json:"parent,omitempty"`
	TableID string `json:"tableId"`
	Table   table  `json:"table"`
}

func (e *Engine) createTable(q *request, m createTable) (any, error) {
	if err := same("parent", m.Parent, e.full(q.name)); err != nil {
		return nil, err
	}
	name := q.name + "/tables/" + m.TableID
	if !shortID.MatchString(m.TableID) {
		return nil, invalid("tableId must have 1 to 50 letters, digits, underscores, hyphens and dots and begin with a letter, digit or underscore.")
	}
	if err := same("table.name", m.Table.Name, e.full(name)); err != nil {
		return nil, err
	}
	created := table{ColumnFamilies: byID[columnFamily]{}, DeletionProtection: m.Table.DeletionProtection}
	var err error
	if created.Granularity, err = choose("table.granularity", m.Table.Granularity, "MILLIS"); err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(m.Table.ColumnFamilies)) {
		if err := created.addFamily(id, m.Table.ColumnFamilies[id]); err != nil {
			return nil, err
		}
	}
	err = e.transact(q.ctx, func(tx *sql.Tx) error {
		parent, err := find[instance](e, tx, q.name)
		if err != nil {
			return err
		}
		_, err = insert(e, tx, parent.seq, name, created)
		return err
	})
	return created.named(e.full(name)), err
}

// nameOnly is a table in the view NAME_ONLY.
type nameOnly struct{ table }

func (nameOnly) named(name string) any { return map[string]any{"name": name} }

func (e *Engine) listTables(q *request) (any, error) {
	if _, err := choose("view", q.query.Get("view"), "NAME_ONLY"); err != nil {
		return nil, err
	}
	p, err := q.page("tables")
	if err != nil {
		return nil, err
	}
	return listPage[nameOnly](e, q, "tables", p)
}

func (e *Engine) getTable(q *request) (any, error) {
	view, err := choose("view", q.query.Get("view"), "SCHEMA_VIEW", "NAME_ONLY")
	if err != nil {
		return nil, err
	}
	if view == "NAME_ONLY" {
		return get[nameOnly](e, q)
	}
	return get[table](e, q)
}

func (e *Engine) patchTable(q *request, m table) (any, error) {
	return patch(e, q, "Table", "UpdateTableMetadata", func(_ *sql.Tx, stored *table) error {
		return change(q.query.Get("updateMask"), map[string]func(){
			"deletionProtection": func() { stored.DeletionProtection = m.DeletionProtection },
		})
	})
}

func (e *Engine) deleteTable(q *request) (any, error) {
	return map[string]any{}, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := find[table](e, tx, q.name)
		if err != nil {
			return err
		}
		if err := r.spec.deletable(e.full(q.name)); err != nil {
			return err
		}
		return remove(tx, r)
	})
}

type modifyColumnFamilies struct {
	Name           string `json:"name,omitempty"`
	IgnoreWarnings bool   `json:"ignoreWarnings,omitempty"` // There are no safety checks to ignore.
	Modifications  []struct {
		ID         string        `json:"id"`
		UpdateMask string        `json:"updateMask,omitempty"`
		Create     *columnFamily `json:"create,omitempty"`
		Update     *columnFamily `json:"update,omitempty"`
		Drop       *bool         `json:"drop,omitempty"`
	} `json:"modifications"`
}

func (e *Engine) modifyColumnFamilies(q *request, m modifyColumnFamilies) (any, error) {
	if err := same("name", m.Name, e.full(q.name)); err != nil {
		return nil, err
	}
	if len(m.Modifications) == 0 || len(m.Modifications) > 2*maxFamilies {
		return nil, invalid("modifications must hold 1 to " + strconv.Itoa(2*maxFamilies) + " modifications.")
	}
	var changed resource[table]
	err := e.transact(q.ctx, func(tx *sql.Tx) (err error) {
		if changed, err = find[table](e, tx, q.name); err != nil {
			return err
		}
		t := &changed.spec
		if t.ColumnFamilies == nil {
			t.ColumnFamilies = byID[columnFamily]{}
		}
		dropped := []string{}
		for _, one := range m.Modifications {
			if members(struct {
				create, update *columnFamily
				drop           *bool
			}{one.Create, one.Update, one.Drop}) != 1 || one.Drop != nil && !*one.Drop {
				return invalid("Each modification must have one of create, update and drop, and drop must be true.")
			}
			if one.Create != nil {
				if err := t.addFamily(one.ID, *one.Create); err != nil {
					return err
				}
				continue
			}
			if err := t.family(one.ID); err != nil {
				return err
			}
			if one.Update != nil {
				if one.UpdateMask != "" {
					if err := change(one.UpdateMask, map[string]func(){"gcRule": func() {}}); err != nil {
						return err
					}
				}
				t.ColumnFamilies[one.ID] = *one.Update
				continue
			}
			if err := t.deletable(e.full(q.name)); err != nil {
				return err
			}
			delete(t.ColumnFamilies, one.ID)
			dropped = append(dropped, one.ID)
		}
		if len(dropped) > 0 {
			ids, _ := json.Marshal(dropped)
			if err := dropCells(tx, changed.seq, "family IN (SELECT value FROM json_each(?))", string(ids)); err != nil {
				return err
			}
		}
		return update(tx, changed)
	})
	return changed.spec.named(e.full(q.name)), err
}

type dropRowRange struct {
	Name      string `json:"name,omitempty"`
	Prefix    *blob  `json:"rowKeyPrefix,omitempty"`
	DeleteAll *bool  `json:"deleteAllDataFromTable,omitempty"`
}

func (e *Engine) dropRowRange(q *request, m dropRowRange) (any, error) {
	if err := same("name", m.Name, e.full(q.name)); err != nil {
		return nil, err
	}
	if (m.Prefix == nil) == (m.DeleteAll == nil) || m.Prefix != nil && len(*m.Prefix) == 0 {
		return nil, invalid("Set either rowKeyPrefix, which cannot be empty, or deleteAllDataFromTable.")
	}
	return map[string]any{}, e.transact(q.ctx, func(tx *sql.Tx) error {
		r, err := find[table](e, tx, q.name)
		switch {
		case err != nil:
			return err
		case m.Prefix != nil:
			return dropCells(tx, r.seq, "substr(key, 1, ?1)=?2", len(*m.Prefix), []byte(*m.Prefix))
		case *m.DeleteAll:
			return dropCells(tx, r.seq, "1")
		}
		return nil // The reference calls false a no-op.
	})
}
