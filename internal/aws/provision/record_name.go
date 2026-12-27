package provision

import (
	"encoding/json"
	"hash/fnv"
	"regexp"
	"slices"
	"strings"
)

const recordType = "AWS::Route53::RecordSet"

// recordKinds are the types of a record. The index of a type tells which of the
// first letters of a name are capitals. A CNAME stands alone, so it shares the index of A.
var recordKinds = []string{"A", "AAAA", "TXT", "MX", "CAA", "HTTPS", "SRV", "NS", "SPF", "NAPTR", "PTR", "SVCB", "DS", "SSHFP", "TLSA", "SOA"}

// spelledText matches a letter, or a part of a text that is no part of the name.
var spelledText = regexp.MustCompile(`\{\{[^{}]*\}\}|\$\{[^{}]*\}|[A-Za-z]`)

// spellRecord gives a record set a name that no other record set with the same name
// has. The CloudFormation of the AWS Emulator takes the name alone for the identity
// of a record set, so a stack could not have an A and an AAAA record of one name.
// Amazon Route 53 ignores the case of letters, so the caller's own does not count. The
// spelling depends only on the record set itself, because the emulator replaces one
// whose spelling changes.
func spellRecord(properties map[string]any) (changed bool) {
	kind, _ := properties["Type"].(string)
	letters := uint32(max(slices.Index(recordKinds, kind), 0))
	if identifier := properties["SetIdentifier"]; identifier != nil {
		text, err := json.Marshal(identifier)
		if err != nil {
			return false
		}
		sum := fnv.New32a()
		_, _ = sum.Write(text)
		letters |= sum.Sum32() << 4
	}
	properties["Name"] = results(properties["Name"], func(name any) any {
		left := letters // Each branch of a condition is a whole name.
		return spell(name, &left, &changed)
	})
	return changed
}

// spell makes capitals of the letters whose bits are set in left, and of no other.
func spell(value any, left *uint32, changed *bool) any {
	if text, ok := value.(string); ok {
		return spelledText.ReplaceAllStringFunc(text, func(part string) string {
			if len(part) != 1 {
				return part
			}
			letter := strings.ToLower(part)
			if *left&1 != 0 {
				letter = strings.ToUpper(part)
			}
			*left >>= 1
			*changed = *changed || letter != part
			return letter
		})
	}
	call := fields(value)
	if join, _ := call["Fn::Join"].([]any); len(join) == 2 {
		parts, _ := join[1].([]any)
		for i := range parts {
			parts[i] = spell(parts[i], left, changed)
		}
	}
	switch text := call["Fn::Sub"].(type) {
	case string:
		call["Fn::Sub"] = spell(text, left, changed)
	case []any:
		if len(text) == 2 {
			text[0] = spell(text[0], left, changed)
		}
	}
	return value
}
