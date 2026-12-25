// Package objectkey holds the key of an object. It is a package of its own so
// that a key comes only from Parse or from a saved row, which Parse let in.
package objectkey

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MaxBytes is the documented length of a key.
const MaxBytes = 1024

// Key is the zero value where a request names no object.
type Key struct{ text string }

// Parse takes the key as it is written; no segment of it is a path to clean.
// A listing is XML 1.0, so a key that XML cannot carry is not let in.
func Parse(text string) (Key, bool) {
	if text == "" || len(text) > MaxBytes || !utf8.ValidString(text) || strings.ContainsFunc(text, unlisted) {
		return Key{}, false
	}
	return Key{text}, true
}

func unlisted(r rune) bool {
	return r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == 0xFFFE || r == 0xFFFF
}

func (k Key) String() string { return k.text }

func (k Key) Value() (driver.Value, error) { return k.text, nil }

func (k *Key) Scan(saved any) error {
	text, ok := saved.(string)
	if !ok {
		return fmt.Errorf("a saved key is a %T", saved)
	}
	k.text = text
	return nil
}
