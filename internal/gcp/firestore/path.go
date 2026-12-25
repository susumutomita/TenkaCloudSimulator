package firestore

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Limits of Firestore for names.
const (
	maxID       = 1500    // bytes of the ID of a collection or a document
	maxNameSize = 6 << 10 // bytes of the name of a document
	maxSegments = 200     // of a path: 100 collections, each with a document
)

// A stored path is the part of a name after "documents/" with separator in the
// place of every slash. No ID holds it, and it is less than all other bytes, so
// the order of the bytes of stored paths is the order of names in Firestore: by
// one ID after the other, and what lies below a document follows it.
const (
	separator     = "\x00"
	nameEnd       = "\x00\x00" // ends a name in a key, before every longer name
	documentsPart = "/documents/"
)

// appendName appends a stored path to a key.
func appendName(out []byte, path string) []byte { return append(out, path...) }

// nameKey is the key of a document for its name, like the one of a reference.
func nameKey(path string) []byte {
	return append(appendName([]byte{referenceLabel}, path), nameEnd...)
}

// parsePath returns the stored path of a relative one, whose IDs are divided by
// slashes. A path of an even number of IDs names a document.
func parsePath(relative string) (string, bool) {
	if len(relative) > maxNameSize || !utf8.ValidString(relative) || strings.Contains(relative, separator) {
		return "", false
	}
	ids := strings.Split(relative, "/")
	if len(ids) > maxSegments || slices.ContainsFunc(ids, func(id string) bool {
		return id == "" || id == "." || id == ".." || len(id) > maxID || reserved(id)
	}) {
		return "", false
	}
	return strings.Join(ids, separator), true
}

func isDocumentPath(path string) bool { return strings.Count(path, separator)%2 == 1 }

// isDocumentName reports the full name of a document of any database.
func isDocumentName(name string) bool {
	if len(name) > maxNameSize {
		return false
	}
	parts := strings.SplitN(name, "/", 6)
	if len(parts) != 6 || parts[0] != "projects" || parts[1] == "" || parts[2] != "databases" || parts[3] == "" || parts[4] != "documents" {
		return false
	}
	path, ok := parsePath(parts[5])
	return ok && isDocumentPath(path)
}

// lowestID is an ID that no document has and that is before all others. The
// client libraries delete a collection with all that lies below it by a query
// on the names from this ID in the collection to this ID in a collection whose
// name ends with a zero byte, which stands for the end of the first one.
const lowestID = "/__id-9223372036854775808__"

// edgeOf returns a value of the kind edge for such a name. Its text is the full
// name of the collection, with the zero byte or without.
func edgeOf(name string) (value, bool) {
	collection, ok := strings.CutSuffix(name, lowestID)
	return value{kind: edge, s: collection}, ok && isDocumentName(strings.TrimSuffix(collection, separator)+"/a")
}

// edgeKey is the key of an edge of a collection with this stored path. Like
// every ID it follows a separator, and no ID begins with one of these bytes.
func edgeKey(path string, end bool) []byte {
	mark := "\x00\x00"
	if end {
		mark = "\xff"
	}
	return append(appendName([]byte{referenceLabel}, path), separator+mark...)
}

// nameSize is the storage size of the name of a document with this path, given
// with slashes or as it is stored.
func nameSize(path string) int { return len(path) + 1 + 16 }

// above returns the collection of a document, or the document above a
// collection, "" at the root.
func above(path string) string {
	if i := strings.LastIndex(path, separator); i >= 0 {
		return path[:i]
	}
	return ""
}

// lastID returns the last ID of a path.
func lastID(path string) string { return path[strings.LastIndex(path, separator)+1:] }

// below returns a path one ID longer.
func below(path, id string) string {
	if path == "" {
		return id
	}
	return path + separator + id
}

// parseField splits a field path into the names of its fields. A name is given
// as it is or, if it holds more than letters, digits and underscores, between
// backticks.
func parseField(path string) ([]string, error) {
	wrong := func() ([]string, error) {
		return nil, jsonwire.Refusal(fmt.Sprintf("%.64q is not a field path: names divided by dots, those with other characters than letters, digits and underscores between backticks.", path))
	}
	if path == "" || len(path) > maxFieldName {
		return nil, jsonwire.Refusal(fmt.Sprintf("A field path must have 1 to %d bytes.", maxFieldName))
	}
	names, rest := []string{}, path
	for {
		var name string
		if rest != "" && rest[0] == '`' {
			var unquoted strings.Builder
			i := 1
			for ; i < len(rest) && rest[i] != '`'; i++ {
				if rest[i] == '\\' {
					if i++; i == len(rest) {
						return wrong()
					}
				}
				unquoted.WriteByte(rest[i])
			}
			if i == len(rest) {
				return wrong()
			}
			name, rest = unquoted.String(), rest[i+1:]
		} else {
			end := strings.IndexFunc(rest, func(r rune) bool { return !simple(r) })
			if end < 0 {
				end = len(rest)
			}
			if name, rest = rest[:end], rest[end:]; name != "" && name[0] >= '0' && name[0] <= '9' {
				return wrong()
			}
		}
		if name == "" {
			return wrong()
		}
		if err := checkFieldName(name); err != nil {
			return nil, err
		}
		if names = append(names, name); len(names) > maxNesting+1 {
			return nil, jsonwire.Refusal(fmt.Sprintf("A field path can go at most %d levels deep.", maxNesting))
		}
		if rest == "" {
			return names, nil
		}
		if rest[0] != '.' {
			return wrong()
		}
		rest = rest[1:]
	}
}

func simple(r rune) bool {
	return r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// formatField writes the field path of names in one way.
func formatField(names []string) string {
	parts := []string{}
	for _, name := range names {
		if strings.ContainsFunc(name, func(r rune) bool { return !simple(r) }) || name[0] >= '0' && name[0] <= '9' {
			name = "`" + strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(name) + "`"
		}
		parts = append(parts, name)
	}
	return strings.Join(parts, ".")
}

// at returns the value of a field path.
func (f fields) at(names []string) (value, bool) {
	v, found := f[names[0]]
	for _, name := range names[1:] {
		if !found || v.kind != object || v.fields.vector() {
			return value{}, false
		}
		v, found = v.fields[name]
	}
	return v, found
}

// set stores a value under a field path. Whatever is in the way becomes a map.
func (f fields) set(names []string, v value) {
	for _, name := range names[:len(names)-1] {
		inner := f[name]
		if inner.kind != object || inner.fields.vector() {
			inner = value{kind: object, fields: fields{}}
			f[name] = inner
		}
		f = inner.fields
	}
	f[names[len(names)-1]] = v
}

func (f fields) remove(names []string) {
	for _, name := range names[:len(names)-1] {
		inner := f[name]
		if inner.kind != object || inner.fields.vector() {
			return
		}
		f = inner.fields
	}
	delete(f, names[len(names)-1])
}

// mask is a set of field paths: the wanted fields, each with the mask of its
// parts, or nil when all of it is wanted.
type mask map[string]mask

// newMask reads a DocumentMask. The name of a document is always returned.
func newMask(paths []string) (mask, error) {
	m := mask{}
	for _, path := range paths {
		if path == nameField {
			continue
		}
		names, err := parseField(path)
		if err != nil {
			return nil, err
		}
		at := m
		for i, name := range names {
			inner, known := at[name]
			if known && inner == nil {
				break // all of it is wanted already
			}
			if i == len(names)-1 {
				at[name] = nil
				break
			}
			if !known {
				inner = mask{}
				at[name] = inner
			}
			at = inner
		}
	}
	return m, nil
}

// pick returns the wanted fields.
func (m mask) pick(f fields) fields {
	picked := fields{}
	for name := range maps.Keys(m) {
		v, found := f[name]
		if inner := m[name]; found && inner != nil {
			if v.kind != object || v.fields.vector() {
				continue
			}
			v = value{kind: object, fields: inner.pick(v.fields)}
			found = len(v.fields) > 0
		}
		if found {
			picked[name] = v
		}
	}
	return picked
}
