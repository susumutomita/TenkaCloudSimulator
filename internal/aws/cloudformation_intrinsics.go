package aws

// This file owns pure, bounded value intrinsics. It does not create resources,
// inspect real AWS topology, grant IAM permissions, or execute UserData.
import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const stackIntrinsicStringBytes = 51200

const (
	// stackValuesBytes bounds all values of one stack together, and
	// stackDocumentBytes the saved document that holds them. A new stack takes at
	// most half of the document, so what its functions answer still fits.
	stackValuesBytes   = 4 << 20
	stackDocumentBytes = 16 << 20
)

var errStackValues = errors.New("the parameters and resolved values of the stack exceed 4 MiB")

// stackBudget is what the values of a stack may still add to its document. A
// short template can repeat a long value thousands of times, so a value is
// counted before the next one is built, in the bytes that JSON needs for it.
type stackBudget int

func (b *stackBudget) take(bytes int) error {
	if bytes > int(*b) {
		return errStackValues
	}
	*b -= stackBudget(bytes)
	return nil
}

func (b *stackBudget) text(values ...string) error {
	for _, value := range values {
		// With the comma or colon that follows it.
		if err := b.take(stackTextBytes(value) + 1); err != nil {
			return err
		}
	}
	return nil
}

// stackTextBytes is the length of a string in JSON, where encoding/json writes
// one byte such as "<" as six.
func stackTextBytes(value string) int {
	size := len(`""`)
	for _, c := range value {
		switch {
		case strings.ContainsRune("\"\\\b\f\n\r\t", c):
			size += 2
		case c < ' ', c == '<', c == '>', c == '&', c == '\u2028', c == '\u2029', c == utf8.RuneError:
			size += len(`\u0000`)
		default:
			size += utf8.RuneLen(c)
		}
	}
	return size
}

// stackValues resolves the values of a template. Nothing else does, so nothing
// gets into a stack uncounted.
type stackValues struct {
	refs, attrs map[string]string
	budget      *stackBudget
}

func newStackValues(refs, attrs map[string]string) stackValues {
	budget := stackBudget(stackValuesBytes)
	return stackValues{refs, attrs, &budget}
}

// localAvailabilityZones is the provider's deliberately synthetic availability
// contract: three local zones per supported region, the ones that a subnet can
// have. No real account, default subnet or EC2 availability is inferred.
func localAvailabilityZones(region string) ([]any, error) {
	for _, supported := range Regions {
		if region == supported {
			return []any{region + "a", region + "b", region + "c"}, nil
		}
	}
	return nil, fmt.Errorf("GetAZs requires a supported local region")
}

func stackSelectIndex(value any) (int, error) {
	text, ok := stackScalarText(value)
	if !ok || text == "" || len(text) > 10 || len(text) > 1 && text[0] == '0' {
		return 0, fmt.Errorf("Select index requires a nonnegative decimal integer")
	}
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("Select index requires a nonnegative decimal integer")
		}
	}
	// The node budget bounds every literal/computed list. This also avoids an
	// architecture-dependent int overflow before indexing on 32-bit platforms.
	index, err := strconv.ParseUint(text, 10, 32)
	if err != nil || index >= stackConditionalNodes {
		return 0, fmt.Errorf("Select index exceeds local list bound")
	}
	return int(index), nil
}

// Validate immediate carrier shapes; the caller walks every nested operand with
// its existing depth/node budget and validates symbols even in inactive If arms.
func stackValueIntrinsicShape(key string, value any) error {
	call := func(v any, allowed ...string) bool {
		m, ok := v.(map[string]any)
		if !ok || len(m) != 1 {
			return false
		}
		for _, name := range allowed {
			if _, ok := m[name]; ok {
				return true
			}
		}
		return false
	}
	switch key {
	case "Fn::GetAZs":
		if _, ok := value.(string); !ok && !call(value, "Ref") {
			return fmt.Errorf("GetAZs requires a region string or Ref")
		}
	case "Fn::Base64":
		if _, ok := value.(string); !ok && !call(value, "Ref", "Fn::GetAtt", "Fn::Sub", "Fn::Base64", "Fn::Select", "Fn::Join", "Fn::If") {
			return fmt.Errorf("Base64 requires a string or supported string intrinsic")
		}
	case "Fn::Select":
		args, ok := value.([]any)
		if !ok || len(args) != 2 {
			return fmt.Errorf("Select requires exactly two arguments")
		}
		if !call(args[0], "Ref") {
			if _, err := stackSelectIndex(args[0]); err != nil {
				return err
			}
		}
		if list, ok := args[1].([]any); ok {
			if len(list) == 0 || len(list) > stackConditionalNodes {
				return fmt.Errorf("Select requires a nonempty bounded list")
			}
			for _, item := range list {
				if item == nil {
					return fmt.Errorf("Select list cannot contain null")
				}
			}
		} else if !call(args[1], "Ref", "Fn::GetAtt", "Fn::GetAZs", "Fn::Split", "Fn::If") {
			return fmt.Errorf("Select requires a list or supported list intrinsic")
		}
	case "Fn::Join", "Fn::Split":
		args, ok := value.([]any)
		if !ok || len(args) != 2 {
			return fmt.Errorf("%s requires a delimiter and one value", key)
		}
		// As in AWS, the delimiter is a text of the template and no function.
		delimiter, ok := args[0].(string)
		if !ok || delimiter == "" && key == "Fn::Split" {
			return fmt.Errorf("%s requires a string as its delimiter", key)
		}
		if key == "Fn::Split" {
			if _, ok := args[1].(string); !ok && !call(args[1], "Ref", "Fn::GetAtt", "Fn::Sub", "Fn::Base64", "Fn::Select", "Fn::Join", "Fn::If") {
				return fmt.Errorf("Split requires a string or supported string intrinsic")
			}
		} else if _, ok := args[1].([]any); !ok && !call(args[1], "Fn::GetAZs", "Fn::Split", "Fn::If") {
			return fmt.Errorf("Join requires a list or supported list intrinsic")
		}
	}
	return nil
}

// stackGivesList tells whether a value is a list, whatever its parts resolve to.
func stackGivesList(value any) bool {
	if _, list := value.([]any); list {
		return true
	}
	function := object(value)
	return len(function) == 1 && (function["Fn::Split"] != nil || function["Fn::GetAZs"] != nil)
}

func stackJoin(delimiter string, value any) (string, error) {
	list, ok := value.([]any)
	if !ok {
		return "", fmt.Errorf("Join requires a list")
	}
	var out strings.Builder
	for i, item := range list {
		text, ok := item.(string)
		if !ok {
			return "", fmt.Errorf("Join requires a list of strings")
		}
		if i > 0 {
			text = delimiter + text
		}
		if len(text) > stackIntrinsicStringBytes-out.Len() {
			return "", fmt.Errorf("Join result exceeds local byte bound")
		}
		out.WriteString(text)
	}
	return out.String(), nil
}

func stackSplit(delimiter string, value any) ([]any, error) {
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("Split requires a string")
	}
	if strings.Count(text, delimiter) >= stackConditionalNodes {
		return nil, fmt.Errorf("Split result exceeds local list bound")
	}
	parts := []any{}
	for part := range strings.SplitSeq(text, delimiter) {
		parts = append(parts, part)
	}
	return parts, nil
}

type stackSubPart struct {
	text, name string
	escaped    bool
}

// Tokenize once using the same grammar in resolution, linking and dependency
// ordering. Escapes are literal output, never new variables or graph edges.
func stackSubParts(source string) ([]stackSubPart, error) {
	if len(source) > stackIntrinsicStringBytes {
		return nil, fmt.Errorf("Sub exceeds local byte bound")
	}
	parts := []stackSubPart{}
	for {
		start := strings.Index(source, "${")
		if start < 0 {
			return append(parts, stackSubPart{text: source}), nil
		}
		parts = append(parts, stackSubPart{text: source[:start]})
		source = source[start+2:]
		end := strings.IndexByte(source, '}')
		if end < 0 {
			return nil, fmt.Errorf("unterminated substitution")
		}
		name := source[:end]
		escaped := strings.HasPrefix(name, "!")
		if escaped {
			name = name[1:]
		}
		if name == "" || strings.ContainsAny(name, "{}\r\n") {
			return nil, fmt.Errorf("invalid substitution")
		}
		if !escaped {
			for _, c := range name {
				if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':') {
					return nil, fmt.Errorf("invalid substitution name")
				}
			}
		}
		parts = append(parts, stackSubPart{name: name, escaped: escaped})
		source = source[end+1:]
	}
}

func (v stackValues) sub(source string) (string, error) {
	parts, err := stackSubParts(source)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, part := range parts {
		value := part.text
		if part.escaped {
			value = "${" + part.name + "}"
		} else if part.name != "" {
			var ok bool
			value, ok = v.refs[part.name]
			if !ok {
				value, ok = v.attrs[part.name]
			}
			if !ok {
				return "", fmt.Errorf("unknown substitution %s", part.name)
			}
		}
		if len(value) > stackIntrinsicStringBytes-out.Len() {
			return "", fmt.Errorf("Sub result exceeds local byte bound")
		}
		out.WriteString(value)
	}
	return out.String(), nil
}
