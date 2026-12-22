package provision

import (
	"archive/zip"
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxDeployment bounds the sources and the files of one deployment, which stay
// in memory.
const MaxDeployment = 512 << 20

var errTooLarge = errors.New("the deployment is too large")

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

// flag is a boolean that CloudFormation may send as text.
type flag bool

func (f *flag) UnmarshalJSON(data []byte) error {
	switch strings.ToLower(strings.Trim(string(data), `"`)) {
	case "true":
		*f = true
	case "false":
		*f = false
	default:
		return fmt.Errorf("%s is not a boolean", data)
	}
	return nil
}

// ParseBucketDeployment reads the properties of a custom resource request.
func ParseBucketDeployment(properties []byte) (BucketDeployment, error) {
	d := BucketDeployment{Extract: true, RetainOnDelete: true, Prune: true, OutputObjectKeys: true, WaitForDistributionInvalidation: true}
	// A number can have more digits than a float64 keeps.
	decoder := json.NewDecoder(bytes.NewReader(properties))
	decoder.UseNumber()
	if err := decoder.Decode(&d); err != nil {
		return d, fmt.Errorf("invalid bucket deployment: %w", err)
	}
	if d.DestinationBucketName == "" || len(d.SourceBucketNames) == 0 || len(d.SourceBucketNames) != len(d.SourceObjectKeys) || len(d.SourceMarkers) > len(d.SourceBucketNames) {
		return d, errors.New("invalid bucket deployment: it needs a destination, and one bucket and key for each source")
	}
	d.DestinationBucketKeyPrefix = strings.TrimPrefix(d.DestinationBucketKeyPrefix, "/")
	if len(d.DistributionPaths) == 0 {
		d.DistributionPaths = []string{"/" + d.Prefix() + "*"}
	}
	return d, nil
}

// Prefix ends with a slash unless it is empty.
func (d BucketDeployment) Prefix() string {
	if d.DestinationBucketKeyPrefix == "" || strings.HasSuffix(d.DestinationBucketKeyPrefix, "/") {
		return d.DestinationBucketKeyPrefix
	}
	return d.DestinationBucketKeyPrefix + "/"
}

// Files returns the files to upload by their name below the prefix. sources
// holds one object for each source.
func (d BucketDeployment) Files(sources [][]byte) (map[string][]byte, error) {
	return d.files(sources, MaxDeployment)
}

func (d BucketDeployment) files(sources [][]byte, budget int64) (map[string][]byte, error) {
	files := map[string][]byte{}
	for i, source := range sources {
		if !d.Extract {
			files[path.Base(d.SourceObjectKeys[i])] = source
			continue
		}
		reader, err := zip.NewReader(bytes.NewReader(source), int64(len(source)))
		if err != nil {
			return nil, fmt.Errorf("%s is not a zip file", d.SourceObjectKeys[i])
		}
		markers, err := d.markers(i)
		if err != nil {
			return nil, err
		}
		for _, file := range reader.File {
			name := entryName(file.Name)
			if name == "" || strings.HasSuffix(file.Name, "/") {
				continue
			}
			if !utf8.ValidString(name) {
				return nil, fmt.Errorf("%s has a file name that is not UTF-8", d.SourceObjectKeys[i])
			}
			content, err := readEntry(file, budget)
			if err == nil {
				content, err = replaceMarkers(content, markers, budget)
			}
			if err != nil {
				return nil, fmt.Errorf("%s in %s: %w", name, d.SourceObjectKeys[i], err)
			}
			budget -= int64(len(content))
			files[name] = content
		}
	}
	selected, err := d.filter()
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(files, func(name string, _ []byte) bool { return !selected(name) })
	return files, nil
}

// replaceMarkers replaces all markers at once. The function replaces one after
// the other, in an order that CloudFormation does not keep, so a content for
// which the order matters is refused. Markers do not overlap each other.
func replaceMarkers(content []byte, markers map[string]string, limit int64) ([]byte, error) {
	text, size := string(content), int64(len(content))
	found := map[string]int{}
	for marker, value := range markers {
		if count := strings.Count(text, marker); count != 0 {
			found[marker] = count
			size += int64(count) * int64(len(value)-len(marker))
		}
	}
	if size > limit {
		return nil, errTooLarge
	}
	if len(found) == 0 {
		return content, nil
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
		// The value of another marker can complete this one.
		if others := len(found) > 1 || found[marker] == 0; others && strings.Count(replaced(marker), marker) != found[marker] {
			return nil, fmt.Errorf("the value of a marker completes the marker %s", marker)
		}
	}
	return []byte(replaced("")), nil
}

// entryName drops the parts of a name that would leave the target directory.
func entryName(name string) string {
	parts := strings.Split(name, "/")
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" || part == "." || part == ".." }), "/")
}

func readEntry(file *zip.File, limit int64) ([]byte, error) {
	open, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer open.Close()
	content, err := io.ReadAll(io.LimitReader(open, limit+1))
	if err == nil && int64(len(content)) > limit {
		err = errTooLarge
	}
	return content, err
}

// markers returns the text for each marker of one source.
func (d BucketDeployment) markers(source int) (map[string]string, error) {
	if source >= len(d.SourceMarkers) {
		return nil, nil
	}
	var config markersConfig
	if source < len(d.SourceMarkersConfig) {
		config = d.SourceMarkersConfig[source]
	}
	result := map[string]string{}
	for marker, value := range d.SourceMarkers[source] {
		text, err := config.encode(marker, value)
		if marker == "" {
			err = errors.New("a marker is empty")
		}
		if err != nil {
			return nil, err
		}
		result[marker] = text
	}
	// See replaceMarkers. The function also reads one line at a time.
	for marker := range result {
		if strings.Contains(marker, "\n") {
			return nil, fmt.Errorf("the marker %q has a line break", marker)
		}
		for other, text := range result {
			if marker != other && (strings.Contains(other, marker) || strings.Contains(text, marker)) {
				return nil, fmt.Errorf("the marker %s is a part of the marker %s or of its value", marker, other)
			}
			if len(result) > 1 && overlap(marker, other) {
				return nil, fmt.Errorf("the marker %s can begin inside the marker %s", other, marker)
			}
		}
	}
	return result, nil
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
	encoding := c.MarkerEncodings[marker]
	if encoding == "" {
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
		return "", fmt.Errorf("unknown marker encoding: %s", encoding)
	case !isText:
		return "", fmt.Errorf("marker %s needs text for the encoding %s", marker, encoding)
	case encoding == "YAML_STRING" && (!plainYAML.MatchString(text) || slices.Contains(reservedYAML, strings.ToLower(text))):
		return quoted, nil
	}
	return text, nil
}

// pythonJSON writes a value as json.dumps of Python does, with sorted keys.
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
		items := make([]string, 0, len(value))
		for _, key := range slices.Sorted(maps.Keys(value)) {
			name, _ := pythonJSON(key)
			item, err := pythonJSON(value[key])
			if err != nil {
				return "", err
			}
			items = append(items, name+": "+item)
		}
		return "{" + strings.Join(items, ", ") + "}", nil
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
	if !strings.ContainsAny(text, ".eE") {
		return text, nil
	}
	value, err := number.Float64()
	if err != nil {
		return "", fmt.Errorf("unsupported number %s", text)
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
// pattern that matches decides.
func (d BucketDeployment) filter() (func(name string) bool, error) {
	exclude, err := globs(d.Exclude)
	if err != nil {
		return nil, err
	}
	include, err := globs(d.Include)
	if err != nil {
		return nil, err
	}
	matches := func(patterns []*regexp.Regexp, name string) bool {
		return slices.ContainsFunc(patterns, func(pattern *regexp.Regexp) bool { return pattern.MatchString(name) })
	}
	return func(name string) bool { return !matches(exclude, name) || matches(include, name) }, nil
}

// globs translates the patterns of Python's fnmatch. A star also matches a
// slash.
func globs(patterns []string) ([]*regexp.Regexp, error) {
	var result []*regexp.Regexp
	for _, pattern := range patterns {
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
			return nil, fmt.Errorf("unsupported pattern %q", pattern)
		}
		result = append(result, compiled)
	}
	return result, nil
}

// Stale returns the keys that the deployment removes from its destination.
func (d BucketDeployment) Stale(keys []string, files map[string][]byte) ([]string, error) {
	selected, err := d.filter()
	if err != nil || !bool(d.Prune) {
		return nil, err
	}
	var stale []string
	for _, key := range keys {
		name, below := strings.CutPrefix(key, d.Prefix())
		if _, uploaded := files[name]; below && !uploaded && !strings.HasSuffix(key, "/") && selected(name) {
			stale = append(stale, key)
		}
	}
	return stale, nil
}

var systemHeaders = map[string]string{
	"cache-control": "Cache-Control", "content-disposition": "Content-Disposition", "content-encoding": "Content-Encoding", "content-language": "Content-Language",
	"content-type": "Content-Type", "expires": "Expires", "acl": "X-Amz-Acl", "storage-class": "X-Amz-Storage-Class", "website-redirect": "X-Amz-Website-Redirect-Location",
	"sse": "X-Amz-Server-Side-Encryption", "sse-kms-key-id": "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id",
}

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
			return nil, fmt.Errorf("unsupported system metadata %s", key)
		}
		// Two spellings of one key would leave its value to the order of the map.
		if seen[header] {
			return nil, fmt.Errorf("repeated system metadata %s", key)
		}
		seen[header] = true
		headers.Set(header, value)
	}
	for key, value := range d.UserMetadata {
		header := http.CanonicalHeaderKey("X-Amz-Meta-" + key)
		if seen[header] {
			return nil, fmt.Errorf("repeated user metadata %s", key)
		}
		seen[header] = true
		headers.Set(header, value)
	}
	return headers, nil
}

// contentTypes is the table of Python's mimetypes module, which the AWS CLI
// uses.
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
