// Package s3tags holds the native bucket tag contract used by S3 and its readers.
package s3tags

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type Tag struct{ Key, Value string }

func validText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, c := range value {
		if !unicode.IsLetter(c) && !unicode.IsNumber(c) && !unicode.Is(unicode.Z, c) && !strings.ContainsRune("_.:/=+-@", c) {
			return false
		}
	}
	return true
}

// Validate checks the native S3 constraints on a user-supplied bucket tag set.
func Validate(tags []Tag) error {
	if len(tags) > 50 {
		return core.Fail("InvalidTag", "A bucket supports at most 50 user tags.")
	}
	seen := map[string]bool{}
	for _, tag := range tags {
		if seen[tag.Key] || utf8.RuneCountInString(tag.Key) < 1 || utf8.RuneCountInString(tag.Key) > 128 || utf8.RuneCountInString(tag.Value) > 256 || !validText(tag.Key) || !validText(tag.Value) || strings.HasPrefix(strings.ToLower(tag.Key), "aws:") {
			return core.Fail("InvalidTag", "Tag keys must be unique, 1–128 Unicode characters; values up to 256. Use letters, numbers, spaces or _.:/=+-@; aws: is reserved.")
		}
		seen[tag.Key] = true
	}
	return nil
}

// DecodeStored reads a persisted tag set. An untagged bucket has no stored row.
func DecodeStored(document string) ([]Tag, error) {
	var tags []Tag
	if json.Unmarshal([]byte(document), &tags) != nil || len(tags) == 0 || Validate(tags) != nil {
		return nil, core.Fail("InternalError", "Bucket tag state could not be read.")
	}
	return tags, nil
}
