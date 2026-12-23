package provision

import (
	"archive/zip"
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"net/http"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxDeployment bounds the sources and the files of one deployment, which stay
// in memory.
const MaxDeployment = 512 << 20

// maxPart bounds the text in which markers are replaced at once, and so the time
// until the work can end.
const maxPart = 16 << 20

// MaxKey is the limit of Amazon S3 for a key, in bytes. The names in a source
// have the same limit. maxName is the limit of the function's file system for one
// part of a name.
const (
	MaxKey  = 1024
	maxName = 255
)

// Parts of the text of a failure.
const (
	deploys          = "BucketDeployment"
	unsupportedValue = "a value has a character other than printable ASCII, or a space at one of its ends"
)

var errTooLarge = NewFault(deploys, "SourceObjectKeys", "the files exceed 512 MiB")

// Each calls visit for each item until ctx ends. A deployment can have millions
// of files and many thousands of patterns, so every pass over them uses this.
func Each[T any](ctx context.Context, items iter.Seq[T], visit func(item T) error) error {
	for item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(item); err != nil {
			return err
		}
	}
	return nil
}

// BucketDeployment holds the properties of CDK's BucketDeployment construct.
// Its results follow the function that aws-cdk-lib ships for the construct,
// which runs `aws s3 sync` in Lambda.
type BucketDeployment struct {
	SourceBucketNames, SourceObjectKeys               []string
	SourceMarkers                                     []map[string]any
	SourceMarkersConfig                               []markersConfig
	DestinationBucketName, DestinationBucketKeyPrefix string
	DestinationBucketArn                              any
	Extract, RetainOnDelete, Prune                    flag
	OutputObjectKeys, OutputObjectVersionIds          flag
	Exclude, Include                                  []string
	UserMetadata, SystemMetadata                      map[string]string
	DistributionId                                    string
	DistributionPaths                                 []string
	WaitForDistributionInvalidation                   flag

	// TenkaFunction is the function that the template asked to do the work.
	TenkaFunction DeploymentFunction
}

// DeploymentFunction names a function and its logical ID.
type DeploymentFunction struct{ LogicalId, Name string }

type markersConfig struct {
	JSONEscape      flag `json:"jsonEscape"`
	MarkerEncodings map[string]string
}

// flag is a boolean that CloudFormation may send as text. The function reads
// "True" as true for one property and as false for another, so only the text that
// CloudFormation writes for a boolean is one.
type flag bool

func (f *flag) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `true`, `"true"`:
		*f = true
	case `false`, `"false"`:
		*f = false
	default:
		return errors.New("not a boolean")
	}
	return nil
}

// ParseBucketDeployment reads the properties of a custom resource request.
func ParseBucketDeployment(properties []byte) (BucketDeployment, error) {
	d := BucketDeployment{Extract: true, RetainOnDelete: true, Prune: true, OutputObjectKeys: true, WaitForDistributionInvalidation: true}
	var stated map[string]json.RawMessage
	if json.Unmarshal(properties, &stated) != nil {
		return d, NewFault(deploys, "ResourceProperties", "not an object")
	}
	// Each property is read by itself, so that a failure can name it. The names
	// come from the type, not from the request.
	fields := reflect.ValueOf(&d).Elem()
	for i := range fields.NumField() {
		name := fields.Type().Field(i).Name
		value, ok := stated[name]
		if !ok {
			continue
		}
		// A number can have more digits than a float64 keeps.
		decoder := json.NewDecoder(bytes.NewReader(value))
		decoder.UseNumber()
		if decoder.Decode(fields.Field(i).Addr().Interface()) != nil {
			return d, NewFault(deploys, Word(name), "the value has the wrong type")
		}
	}
	switch sources := len(d.SourceBucketNames); {
	case d.DestinationBucketName == "":
		return d, NewFault(deploys, "DestinationBucketName", "missing")
	case sources == 0:
		return d, NewFault(deploys, "SourceBucketNames", "missing")
	case sources != len(d.SourceObjectKeys):
		return d, NewFault(deploys, "SourceObjectKeys", "each source needs one bucket and one key")
	case len(d.SourceMarkers) > sources:
		return d, NewFault(deploys, "SourceMarkers", "more markers than sources")
	}
	for _, key := range d.SourceObjectKeys {
		switch {
		case key == "":
			return d, NewFault(deploys, "SourceObjectKeys", "a key is empty")
		case len(key) > MaxKey:
			return d, NewFault(deploys, "SourceObjectKeys", "a key is longer than 1024 bytes")
		case strings.HasSuffix(key, "/") && (!bool(d.Extract) || bool(d.OutputObjectVersionIds)):
			return d, NewFault(deploys, "SourceObjectKeys", "a key that ends with a slash has no file name, which Extract and OutputObjectVersionIds need")
		}
	}
	// The function reads one slash as no prefix. Any other slash is a part of
	// the keys.
	if d.DestinationBucketKeyPrefix == "/" {
		d.DestinationBucketKeyPrefix = ""
	}
	if _, chosen := stated["DistributionPaths"]; !chosen {
		d.DistributionPaths = []string{"/" + strings.TrimPrefix(d.Prefix(), "/") + "*"}
	}
	if d.DistributionId != "" && len(d.DistributionPaths) == 0 {
		return d, NewFault(deploys, "DistributionPaths", "the list is empty, and an invalidation needs a path")
	}
	return d, nil
}

// ParseOldDestination reads where the files were before an update. No other old
// property matters: in a rollback, they are the ones that failed. The function
// does not read an old slash as no prefix.
func ParseOldDestination(properties []byte) (BucketDeployment, error) {
	var old struct{ DestinationBucketName, DestinationBucketKeyPrefix string }
	if json.Unmarshal(properties, &old) != nil || old.DestinationBucketName == "" {
		return BucketDeployment{}, NewFault(deploys, "OldResourceProperties", "no valid destination")
	}
	return BucketDeployment{DestinationBucketName: old.DestinationBucketName, DestinationBucketKeyPrefix: old.DestinationBucketKeyPrefix}, nil
}

// Prefix ends with a slash unless it is empty.
func (d BucketDeployment) Prefix() string {
	if d.DestinationBucketKeyPrefix == "" || strings.HasSuffix(d.DestinationBucketKeyPrefix, "/") {
		return d.DestinationBucketKeyPrefix
	}
	return d.DestinationBucketKeyPrefix + "/"
}

// Holds reports an object of the destination. Without a destination, there is
// none.
func (d BucketDeployment) Holds(bucket, key string) bool {
	return d.DestinationBucketName == bucket && strings.HasPrefix(key, d.Prefix())
}

// Files returns the files to upload by their name below the prefix. sources
// holds one object for each source. The work fails soon after ctx ends.
func (d BucketDeployment) Files(ctx context.Context, sources [][]byte) (map[string][]byte, error) {
	return d.files(ctx, sources, MaxDeployment)
}

// files does what the function does with one directory for all sources: it
// extracts a source, then replaces the markers in the files of that source.
func (d BucketDeployment) files(ctx context.Context, sources [][]byte, budget int64) (map[string][]byte, error) {
	files, folders := map[string][]byte{}, map[string]bool{}
	for i, source := range sources {
		if !d.Extract {
			name := path.Base(d.SourceObjectKeys[i])
			if !storable(name, maxName) {
				return nil, NewFault(deploys, "SourceObjectKeys", longName)
			}
			files[name] = source
			continue
		}
		reader, err := zip.NewReader(archive{ctx, bytes.NewReader(source)}, int64(len(source)))
		if err != nil {
			return nil, NewFault(deploys, "SourceObjectKeys", "a source is not a zip file")
		}
		markers, err := d.markers(ctx, i)
		if err != nil {
			return nil, err
		}
		longest := maxName
		if len(markers) != 0 {
			longest -= len(replacing)
		}
		var names []string
		if err := Each(ctx, slices.Values(reader.File), func(file *zip.File) error {
			name, folder := entryName(file.Name), strings.HasSuffix(file.Name, "/")
			switch {
			case !exactName(file):
				return NewFault(deploys, "SourceObjectKeys", "a source has a name that is not ASCII and not marked as UTF-8, or that is stated twice")
			case name == "" && folder:
				return nil
			case name == "":
				return NewFault(deploys, "SourceObjectKeys", "a file in a source has no name")
			case !storable(name, longest):
				return NewFault(deploys, "SourceObjectKeys", longName)
			case !claim(files, folders, name, folder):
				return NewFault(deploys, "SourceObjectKeys", "the sources have a file and a folder with the same path")
			case len(markers) != 0 && (path.Clean(file.Name) != name || strings.HasSuffix(file.Name, "/.")):
				// The function looks for the markers under the original name.
				return NewFault(deploys, "SourceObjectKeys", "a source with markers has a path that changes on extraction")
			case folder:
				return nil
			}
			content, err := readEntry(file, budget)
			if err != nil {
				return err
			}
			budget -= int64(len(content))
			files[name], names = content, append(names, name)
			return nil
		}); err != nil {
			return nil, err
		}
		if len(markers) == 0 {
			continue
		}
		if err := Each(ctx, slices.Values(names), func(name string) error {
			if _, taken := files[name+replacing]; taken || folders[name+replacing] {
				return NewFault(deploys, "SourceObjectKeys", "a source with markers has a file whose name with .new exists too")
			}
			budget += int64(len(files[name]))
			replaced, err := replaceMarkers(ctx, files[name], markers, budget)
			if err != nil {
				return err
			}
			files[name] = replaced
			budget -= int64(len(replaced))
			return nil
		}); err != nil {
			return nil, err
		}
	}
	selected, err := d.filter(ctx)
	if err != nil {
		return nil, err
	}
	return files, Each(ctx, maps.Keys(files), func(name string) error {
		wanted, err := selected(name)
		if err == nil && !wanted {
			delete(files, name)
		}
		return err
	})
}

// replacing ends the name of the file to which the function writes a text with
// replaced markers first.
const replacing = ".new"

const longName = "a file has a name that is longer than 255 bytes, 251 in a source with markers, or a path that is longer than 1024 bytes"

// storable reports whether the function could write a file or a folder with this
// name. That matters for the ones that it does not upload, too.
func storable(name string, longest int) bool {
	return len(name) <= MaxKey && !slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool { return len(part) > longest })
}

// archive is a source whose reads fail after ctx ends.
type archive struct {
	ctx context.Context
	*bytes.Reader
}

func (a archive) ReadAt(data []byte, offset int64) (int, error) {
	if err := a.ctx.Err(); err != nil {
		return 0, err
	}
	return a.Reader.ReadAt(data, offset)
}

// exactName reports whether the function reads the name of an entry as this
// package does. Python takes a name without the flag for UTF-8 as code page 437.
// It ends a name before a NUL, and prefers another name in an extra field.
func exactName(file *zip.File) bool {
	const inUTF8, anotherName = 0x800, 0x7075
	for extra := file.Extra; len(extra) >= 4; {
		end := 4 + int(binary.LittleEndian.Uint16(extra[2:]))
		if end > len(extra) || binary.LittleEndian.Uint16(extra) == anotherName {
			return false
		}
		extra = extra[end:]
	}
	ascii := strings.IndexFunc(file.Name, func(char rune) bool { return char >= utf8.RuneSelf }) < 0
	return (ascii || file.Flags&inUTF8 != 0 && utf8.ValidString(file.Name)) && !strings.Contains(file.Name, "\x00")
}

// claim records the folders of an entry. It reports false if a path would be
// both a file and a folder.
func claim(files map[string][]byte, folders map[string]bool, name string, folder bool) bool {
	if !folder {
		if folders[name] {
			return false
		}
		name = path.Dir(name)
	}
	for ; name != "." && !folders[name]; name = path.Dir(name) {
		if _, file := files[name]; file {
			return false
		}
		folders[name] = true
	}
	return true
}

// replaceMarkers replaces the markers of a file part by part. No marker has a
// line break, so a part of whole lines does not depend on the others.
func replaceMarkers(ctx context.Context, content []byte, markers map[string]string, limit int64) ([]byte, error) {
	result := make([]byte, 0, len(content))
	for rest := content; len(rest) != 0; {
		part := rest[:min(len(rest), maxPart)]
		if len(part) < len(rest) {
			part = part[:bytes.LastIndexByte(part, '\n')+1]
		}
		if len(part) == 0 {
			return nil, NewFault(deploys, "SourceObjectKeys", "a source with markers has a line that is longer than 16 MiB")
		}
		rest = rest[len(part):]
		replaced, err := replacePart(ctx, string(part), markers, limit-int64(len(result)))
		if err != nil {
			return nil, err
		}
		result = append(result, replaced...)
	}
	return result, nil
}

// replacePart replaces all markers at once. The function replaces one after the
// other, in an order that CloudFormation does not keep, so a text for which the
// order matters is refused. Markers do not overlap each other.
func replacePart(ctx context.Context, text string, markers map[string]string, limit int64) (string, error) {
	size := int64(len(text))
	found := map[string]int{}
	for marker, value := range markers {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if count := strings.Count(text, marker); count != 0 {
			found[marker] = count
			size += int64(count) * int64(len(value)-len(marker))
		}
	}
	if size > limit {
		return "", errTooLarge
	}
	if len(found) == 0 {
		return text, nil
	}
	replaced := func(except string) string {
		var pairs []string
		for marker := range found {
			if marker != except {
				pairs = append(pairs, marker, markers[marker])
			}
		}
		return strings.NewReplacer(pairs...).Replace(text)
	}
	for marker := range markers {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// The value of another marker can complete this one.
		if others := len(found) > 1 || found[marker] == 0; others && strings.Count(replaced(marker), marker) != found[marker] {
			return "", NewFault(deploys, "SourceMarkers", "the value of a marker completes another marker")
		}
	}
	return replaced(""), nil
}

// entryName drops the parts of a name that would leave the target directory.
func entryName(name string) string {
	parts := strings.Split(name, "/")
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" || part == "." || part == ".." }), "/")
}

func readEntry(file *zip.File, limit int64) ([]byte, error) {
	open, err := file.Open()
	if err == nil {
		defer open.Close()
		var content []byte
		if content, err = io.ReadAll(io.LimitReader(open, limit+1)); err == nil {
			if int64(len(content)) > limit {
				return nil, errTooLarge
			}
			return content, nil
		}
	}
	return nil, NewFault(deploys, "SourceObjectKeys", "a file in a source cannot be read")
}

// markers returns the text for each marker of one source.
func (d BucketDeployment) markers(ctx context.Context, source int) (map[string]string, error) {
	if source >= len(d.SourceMarkers) {
		return nil, nil
	}
	var config markersConfig
	if source < len(d.SourceMarkersConfig) {
		config = d.SourceMarkersConfig[source]
	}
	stated, result := d.SourceMarkers[source], map[string]string{}
	if err := Each(ctx, maps.Keys(stated), func(marker string) error {
		if marker == "" {
			return NewFault(deploys, "SourceMarkers", "a marker is empty")
		}
		text, err := config.encode(marker, stated[marker])
		result[marker] = text
		return err
	}); err != nil {
		return nil, err
	}
	// See replacePart. The function also reads one line at a time.
	return result, Each(ctx, maps.Keys(result), func(marker string) error {
		if strings.Contains(marker, "\n") {
			return NewFault(deploys, "SourceMarkers", "a marker has a line break")
		}
		for other, text := range result {
			if marker != other && (strings.Contains(other, marker) || strings.Contains(text, marker)) {
				return NewFault(deploys, "SourceMarkers", "a marker is a part of another marker or of its value")
			}
			if len(result) > 1 && overlap(marker, other) {
				return NewFault(deploys, "SourceMarkers", "a marker can begin inside a marker")
			}
		}
		return nil
	})
}

// overlap reports whether an end of first is a beginning of second.
func overlap(first, second string) bool {
	for i := 1; i < len(first); i++ {
		if strings.HasPrefix(second, first[i:]) {
			return true
		}
	}
	return false
}

var (
	plainYAML    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]*$`)
	reservedYAML = []string{"y", "n", "yes", "no", "true", "false", "on", "off", "null"}
)

func (c markersConfig) encode(marker string, value any) (string, error) {
	quoted, err := pythonJSON(value)
	if err != nil {
		return "", err
	}
	text, isText := value.(string)
	encoding, stated := c.MarkerEncodings[marker]
	if !stated {
		encoding = "LITERAL"
		if c.JSONEscape {
			encoding = "UNQUOTED_JSON_VALUE"
		}
	}
	switch {
	case encoding == "JSON_VALUE", encoding == "UNQUOTED_JSON_VALUE" && !isText:
		return quoted, nil
	case encoding == "UNQUOTED_JSON_VALUE":
		return quoted[1 : len(quoted)-1], nil
	case encoding != "LITERAL" && encoding != "YAML_STRING":
		return "", NewFault(deploys, "SourceMarkersConfig", "unknown marker encoding")
	case !isText:
		return "", NewFault(deploys, "SourceMarkers", "the encoding of a marker needs a text")
	case encoding == "YAML_STRING" && (!plainYAML.MatchString(text) || slices.Contains(reservedYAML, strings.ToLower(text))):
		return quoted, nil
	}
	return text, nil
}

// pythonJSON writes a value as json.dumps of Python does. That keeps the order
// of the keys, but a prepared template does not, so one key is the limit.
func pythonJSON(value any) (string, error) {
	switch value := value.(type) {
	case string:
		var output strings.Builder
		output.WriteByte('"')
		for _, unit := range utf16.Encode([]rune(value)) {
			switch short := strings.IndexRune("\"\\\n\r\t\f\b", rune(unit)); {
			case short >= 0:
				output.WriteString(`\` + `"\nrtfb`[short:short+1])
			case unit < ' ' || unit > '~':
				fmt.Fprintf(&output, `\u%04x`, unit)
			default:
				output.WriteByte(byte(unit))
			}
		}
		return output.String() + `"`, nil
	case []any:
		items := make([]string, len(value))
		for i, item := range value {
			var err error
			if items[i], err = pythonJSON(item); err != nil {
				return "", err
			}
		}
		return "[" + strings.Join(items, ", ") + "]", nil
	case map[string]any:
		if len(value) > 1 {
			return "", NewFault(deploys, "SourceMarkers", "the order of the keys in an object is unknown")
		}
		for key, item := range value {
			name, _ := pythonJSON(key)
			text, err := pythonJSON(item)
			return "{" + name + ": " + text + "}", err
		}
		return "{}", nil
	case json.Number:
		return pythonNumber(value)
	}
	text, err := json.Marshal(value) // null, true or false
	return string(text), err
}

// pythonNumber keeps the digits of an integer and writes any other number as
// Python writes a float.
func pythonNumber(number json.Number) (string, error) {
	text := number.String()
	if text == "-0" {
		return "0", nil
	}
	if !strings.ContainsAny(text, ".eE") {
		return text, nil
	}
	value, err := number.Float64()
	if err != nil {
		return "", NewFault(deploys, "SourceMarkers", "a number is too large")
	}
	if size := math.Abs(value); size != 0 && (size < 1e-4 || size >= 1e16) {
		return strconv.FormatFloat(value, 'e', -1, 64), nil
	}
	text = strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.Contains(text, ".") {
		text += ".0"
	}
	return text, nil
}

// filter applies Exclude, then Include, as `aws s3 sync` does: the last
// pattern that matches decides. The command puts the folder with the files and
// the destination before each pattern and compares whole paths. So a pattern
// selects the same names in both places only if it does not replace them, and if
// the destination has no pattern itself.
func (d BucketDeployment) filter(ctx context.Context) (func(name string) (bool, error), error) {
	if len(d.Exclude)+len(d.Include) != 0 && strings.ContainsAny(d.DestinationBucketKeyPrefix, "*?[") {
		return nil, NewFault(deploys, "DestinationBucketKeyPrefix", "a prefix with *, ? or [ is not supported together with Exclude or Include")
	}
	exclude, err := globs(ctx, "Exclude", d.Exclude)
	if err != nil {
		return nil, err
	}
	include, err := globs(ctx, "Include", d.Include)
	if err != nil {
		return nil, err
	}
	matches := func(patterns []*regexp.Regexp, name string) (found bool, err error) {
		err = Each(ctx, slices.Values(patterns), func(pattern *regexp.Regexp) error {
			found = found || pattern.MatchString(name)
			return nil
		})
		return found, err
	}
	return func(name string) (bool, error) {
		excluded, err := matches(exclude, name)
		if err != nil || !excluded {
			return true, err
		}
		return matches(include, name)
	}, nil
}

// globs translates the patterns of Python's fnmatch. A star also matches a
// slash.
func globs(ctx context.Context, field Word, patterns []string) ([]*regexp.Regexp, error) {
	var result []*regexp.Regexp
	err := Each(ctx, slices.Values(patterns), func(pattern string) error {
		if strings.HasPrefix(pattern, "/") {
			return NewFault(deploys, field, "a pattern that starts with a slash is not supported")
		}
		var expression strings.Builder
		for rest := pattern; rest != ""; {
			next, size := utf8.DecodeRuneInString(rest)
			rest = rest[size:]
			switch next {
			case '*':
				expression.WriteString(".*")
			case '?':
				expression.WriteString(".")
			case '[':
				// A bracket directly after the opening is part of the set.
				start := len(rest) - len(strings.TrimPrefix(strings.TrimPrefix(rest, "!"), "]"))
				end := strings.IndexByte(rest[start:], ']')
				if end < 0 {
					expression.WriteString(`\[`)
					continue
				}
				set, negated := strings.CutPrefix(rest[:start+end], "!")
				rest = rest[start+end+1:]
				expression.WriteString("[")
				if negated {
					expression.WriteString("^")
				}
				expression.WriteString(strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`, `^`, `\^`).Replace(set) + "]")
			default:
				expression.WriteString(regexp.QuoteMeta(string(next)))
			}
		}
		compiled, err := regexp.Compile(`(?s)\A` + expression.String() + `\z`)
		if err != nil {
			return NewFault(deploys, field, "unsupported pattern")
		}
		result = append(result, compiled)
		return nil
	})
	return result, err
}

// Object is one entry in the list of a bucket. The other fields are the text of
// the list, so a missing size is not a size of zero.
type Object struct{ Key, Size, LastModified string }

// Stale returns the keys of the objects that the deployment removes from its
// destination. The ones that are also at old go later. An empty object whose key
// ends with a slash stands for a folder and stays, so every object needs a size.
func (d BucketDeployment) Stale(ctx context.Context, objects []Object, files map[string][]byte, old BucketDeployment) ([]string, error) {
	selected, err := d.filter(ctx)
	if err != nil || !bool(d.Prune) {
		return nil, err
	}
	var stale []string
	err = Each(ctx, slices.Values(objects), func(object Object) error {
		size, err := strconv.ParseUint(object.Size, 10, 63)
		if err != nil {
			return NewFault("s3:ListBucket", "DestinationBucketName", "the list has an object without a valid size")
		}
		name, below := strings.CutPrefix(object.Key, d.Prefix())
		folder := size == 0 && strings.HasSuffix(object.Key, "/")
		if _, uploaded := files[name]; !below || uploaded || folder || old.Holds(d.DestinationBucketName, object.Key) {
			return nil
		}
		wanted, err := selected(name)
		if err == nil && wanted {
			stale = append(stale, object.Key)
		}
		return err
	})
	return stale, err
}

var systemHeaders = map[string]string{
	"cache-control": "Cache-Control", "content-disposition": "Content-Disposition", "content-encoding": "Content-Encoding", "content-language": "Content-Language",
	"content-type": "Content-Type", "expires": "Expires", "acl": "X-Amz-Acl", "storage-class": "X-Amz-Storage-Class", "website-redirect": "X-Amz-Website-Redirect-Location",
	"sse": "X-Amz-Server-Side-Encryption", "sse-kms-key-id": "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id",
}

// A header has a token of HTTP as its name. The AWS CLI sends only ASCII in a
// value, and HTTP drops a space at its ends.
var (
	headerName  = regexp.MustCompile("^[0-9A-Za-z!#$%&'*+.^_`|~-]+$")
	headerValue = regexp.MustCompile(`^([!-~]([ -~]*[!-~])?)?$`)
)

// Headers returns the headers that store a file with its metadata.
func (d BucketDeployment) Headers(name string) (http.Header, error) {
	headers := http.Header{}
	if media := contentType(name); media != "" {
		headers.Set("Content-Type", media)
	}
	seen := map[string]bool{}
	for key, value := range d.SystemMetadata {
		header := systemHeaders[strings.ToLower(key)]
		if header == "" {
			return nil, NewFault(deploys, "SystemMetadata", "unsupported key")
		}
		if !headerValue.MatchString(value) {
			return nil, NewFault(deploys, "SystemMetadata", unsupportedValue)
		}
		// The AWS CLI rewrites a time in any other form.
		if when, _ := time.Parse(http.TimeFormat, value); header == "Expires" && when.Format(http.TimeFormat) != value {
			return nil, NewFault(deploys, "SystemMetadata", "expires is not a date of HTTP, such as Thu, 01 Jan 2099 00:00:00 GMT")
		}
		// Two spellings of one key would leave its value to the order of the map.
		if seen[header] {
			return nil, NewFault(deploys, "SystemMetadata", "repeated key")
		}
		seen[header] = true
		headers.Set(header, value)
	}
	for key, value := range d.UserMetadata {
		if !headerName.MatchString(key) {
			return nil, NewFault(deploys, "UserMetadata", "a key is not a name that HTTP allows")
		}
		if !headerValue.MatchString(value) {
			return nil, NewFault(deploys, "UserMetadata", unsupportedValue)
		}
		header := http.CanonicalHeaderKey("X-Amz-Meta-" + key)
		if seen[header] {
			return nil, NewFault(deploys, "UserMetadata", "repeated key")
		}
		seen[header] = true
		headers.Set(header, value)
	}
	return headers, nil
}

// contentTypes is a table of Python's mimetypes module, which the AWS CLI asks
// for the type of a file. It is equal to mimetypes._types_map_default of CPython
// 3.13.9, and it differs from the ones of 3.12.12 and 3.14.11. It holds no entry
// of a mime.types file, which Python reads too if the computer has one. Which
// Python runs the AWS CLI of the function is not recorded here.
//
//go:embed content_types.txt
var contentTypes string

func contentType(name string) string {
	// Leading dots start a name, not an extension.
	base := strings.TrimLeft(path.Base(name), ".")
	found := path.Ext(base)
	switch strings.ToLower(found) {
	case ".svgz":
		found = ".svg"
	case ".tgz", ".taz", ".tz", ".tbz2", ".txz":
		found = ".tar"
	}
	switch found { // An encoding counts only in this spelling.
	case ".gz", ".Z", ".bz2", ".xz", ".br":
		found = path.Ext(strings.TrimSuffix(base, found))
	}
	if found == "" {
		return ""
	}
	for _, want := range []string{found, strings.ToLower(found)} {
		if _, rest, ok := strings.Cut("\n"+contentTypes, "\n"+want+" "); ok {
			media, _, _ := strings.Cut(rest, "\n")
			return media
		}
	}
	return ""
}
