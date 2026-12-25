package files

import (
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// response is an answer. A part of a file is read while it is sent, after the
// transaction of the request.
type response struct {
	status  int
	header  http.Header
	body    []byte
	content *content
	sum     bool // the answer needs the checksum of the content
}

func answer(status int) *response { return &response{status: status, header: http.Header{}} }

func (r *response) with(name, value string) *response {
	r.header.Set(name, value)
	return r
}

// document answers with an XML document.
func document(value any) (*response, error) {
	data, err := xml.Marshal(value)
	r := answer(http.StatusOK).with("Content-Type", "application/xml")
	r.body = append([]byte(xml.Header), data...)
	return r, err
}

// problem is a refusal with a code of the protocol.
type problem struct {
	status     int
	code, text string
}

func (p *problem) Error() string { return p.code + ": " + p.text }

// The codes and the texts are those of the official lists of errors, except
// for QuotaExceeded, which is a limit of the simulator.
var problems = map[string]problem{
	"AuthorizationFailure":                      {403, "", "Only the configured local Azure owner may use this account."},
	"DirectoryNotEmpty":                         {409, "", "The specified directory isn't empty."},
	"FileInvalidPermission":                     {501, "", "The simulator has no security descriptors: a permission is only inherit or preserve."},
	"InternalError":                             {500, "", "The server encountered an internal error. Please retry the request."},
	"InvalidFileOrDirectoryPathName":            {400, "", "File or directory path is too long or has too many subdirectories."},
	"InvalidHeaderValue":                        {400, "", "The value for one of the HTTP headers is not in the correct format."},
	"InvalidInput":                              {400, "", "One of the request inputs is not valid."},
	"InvalidMetadata":                           {400, "", "The specified metadata is invalid. It includes characters that are not permitted."},
	"InvalidQueryParameterValue":                {400, "", "An invalid value was specified for one of the query parameters in the request URI."},
	"InvalidRange":                              {416, "", "The range specified is invalid for the current size of the resource."},
	"InvalidResourceName":                       {400, "", "The specified resource name contains invalid characters."},
	"LeaseAlreadyPresent":                       {409, "", "There is already a lease present."},
	"LeaseIdMismatchWithFileLeaseOperation":     {409, "", "The lease ID specified didn't match the lease ID for the file."},
	"LeaseIdMismatchWithFileOperation":          {412, "", "The lease ID specified didn't match the lease ID for the file."},
	"LeaseIdMissingWithFileOperation":           {412, "", "There's currently a lease on the file and no lease ID was specified in the request."},
	"LeaseLostWithFileOperation":                {412, "", "A lease ID was specified, but the lease for the file has expired or is released."},
	"LeaseNotPresentWithFileLeaseOperation":     {409, "", "There's currently no lease on the file."},
	"LeaseNotPresentWithFileOperation":          {412, "", "There's currently no lease on the file."},
	"Md5Mismatch":                               {400, "", "The MD5 value specified in the request did not match the MD5 value calculated by the server."},
	"MetadataTooLarge":                          {400, "", "The size of the specified metadata exceeds the maximum size permitted."},
	"MissingRequiredHeader":                     {400, "", "An HTTP header that's mandatory for this request is not specified."},
	"NoAuthenticationInformation":               {401, "", "The request has no valid access token of the simulator."},
	"NotImplemented":                            {501, "", "The simulator does not implement the requested operation."},
	"OutOfRangeInput":                           {400, "", "One of the request inputs is out of range."},
	"OutOfRangeQueryParameterValue":             {400, "", "A query parameter specified in the request URI is outside the permissible range."},
	"ParentNotFound":                            {404, "", "The specified parent path doesn't exist."},
	"QuotaExceeded":                             {409, "", "The account is at a limit of the simulator."},
	"ReadOnlyAttribute":                         {409, "", "The specified resource is read-only and can't be modified at this time."},
	"RenameAcrossAccountsAndSharesNotSupported": {400, "", "REST Rename doesn't support renaming a file between different accounts or shares."},
	"RenameDirectoryOperationNotSupported":      {400, "", "REST Rename doesn't support overwriting a directory."},
	"RenameCycle":                               {409, "", "Attempt to move directory to its subdirectory isn't supported."},
	"RequestBodyTooLarge":                       {413, "", "The size of the request body exceeds the maximum size permitted."},
	"ResourceAlreadyExists":                     {409, "", "The specified resource already exists."},
	"ResourceNotFound":                          {404, "", "The specified resource does not exist."},
	"ResourceTypeMismatch":                      {409, "", "The specified resource type does not match the type of the existing resource."},
	"ShareAlreadyExists":                        {409, "", "The specified share already exists."},
	"ShareNotFound":                             {404, "", "The specified share doesn't exist."},
	"ShareSizeLimitReached":                     {403, "", "The specified share is full."},
	"UnsupportedHeader":                         {400, "", "One of the HTTP headers specified in the request is not supported."},
	"UnsupportedHttpVerb":                       {405, "", "The resource doesn't support the specified HTTP verb."},
	"UnsupportedQueryParameter":                 {400, "", "One of the query parameters specified in the request URI is not supported."},
}

func refuse(code string) error { return because(code, problems[code].text) }

func because(code, format string, args ...any) error {
	return &problem{problems[code].status, code, fmt.Sprintf(format, args...)}
}

// refusal is the answer to an error. A failure of the storage shows no detail,
// and is never the answer that something does not exist.
func refusal(err error) *response {
	var p *problem
	if !errors.As(err, &p) {
		errors.As(refuse("InternalError"), &p)
	}
	r, err := document(struct {
		XMLName xml.Name `xml:"Error"`
		Code    string
		Message string
	}{Code: p.code, Message: p.text})
	if err != nil {
		r = answer(http.StatusInternalServerError)
	}
	r.status = p.status
	return r.with("x-ms-error-code", p.code)
}

const (
	maxPath      = 2048 // characters, a limit of Azure
	maxComponent = 255  // characters, a limit of Azure
	maxDepth     = 250  // a limit of Azure
	maxMetadata  = 8 << 10
	maxText      = 1 << 10 // of a content header
)

var (
	shareForm    = regexp.MustCompile(`^[a-z0-9](?:-?[a-z0-9])*$`)
	metadataForm = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	reserved     = regexp.MustCompile(`^(?i:LPT[1-9]|COM[1-9]|PRN|AUX|NUL|CON|CLOCK\$|\.|\.\.)$`)
)

func length(text string) int { return len(utf16.Encode([]rune(text))) }

// components splits the path below a share and checks the names. Dots at the
// end of a name do not count, unless the caller wants to keep them.
func components(path string, dots bool) ([]string, error) {
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		return nil, nil
	}
	if len(path) > 4*maxPath || !utf8.ValidString(path) || length(path) > maxPath {
		return nil, refuse("InvalidFileOrDirectoryPathName")
	}
	names := strings.Split(path, "/")
	if len(names) > maxDepth {
		return nil, refuse("InvalidFileOrDirectoryPathName")
	}
	for i, name := range names {
		if !dots && name != "." && name != ".." {
			name = strings.TrimRight(name, ".")
			names[i] = name
		}
		if name == "" || length(name) > maxComponent || reserved.MatchString(name) || strings.ContainsFunc(name, func(r rune) bool {
			return r < 0x20 || r == 0xFFFE || r == 0xFFFF || strings.ContainsRune(`"\/:|<>*?`, r)
		}) {
			return nil, refuse("InvalidResourceName")
		}
	}
	return names, nil
}

// fold is the form in which two names are compared, which ignores the case.
func fold(name string) string { return strings.ToUpper(name) }

// The ticks of Windows, 100 nanoseconds, count from 1970 here.
const second = 10_000_000

func ticks(t time.Time) int64 { return t.Unix()*second + int64(t.Nanosecond()/100) }

func moment(t int64) time.Time {
	seconds := t / second
	if t%second < 0 {
		seconds--
	}
	return time.Unix(seconds, (t-seconds*second)*100).UTC()
}

func iso(t int64) string    { return moment(t).Format("2006-01-02T15:04:05.0000000Z") }
func http1(t int64) string  { return moment(t).Format(http.TimeFormat) }
func tag(tick int64) string { return fmt.Sprintf(`"0x%X"`, tick) }

// when reads a time of a file. word is what the header can have in place of a
// time, besides now, and meant what it means.
func (c *call) when(header, word string, unset, meant int64) (int64, error) {
	text := c.Header.Get(header)
	switch {
	case text == "":
		return unset, nil
	case strings.EqualFold(text, "now"):
		return c.now, nil
	case strings.EqualFold(text, word):
		return meant, nil
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || len(text) > 40 || t.Year() < 1601 {
		return 0, because("InvalidHeaderValue", "%s must be a time of ISO 8601 from the year 1601 on.", header)
	}
	return ticks(t), nil
}

// The attributes of a file or directory.
const (
	readOnly = 1 << iota
	hidden
	system
	directoryBit
	archive
	temporary
	offline
	notIndexed
	noScrub
)

var attributeNames = []string{"ReadOnly", "Hidden", "System", "Directory", "Archive", "Temporary", "Offline", "NotContentIndexed", "NoScrubData"}

func showAttributes(bits int) string {
	names := []string{}
	for i, name := range attributeNames {
		if bits&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "None"
	}
	return strings.Join(names, "|")
}

// flags reads x-ms-file-attributes. word is what the header can have in place of
// attributes, and meant what it means.
func (c *call) flags(word string, unset, meant int, directory bool) (int, error) {
	text, bits := c.Header.Get("x-ms-file-attributes"), 0
	switch {
	case text == "":
		bits = unset
	case word != "" && strings.EqualFold(text, word):
		bits = meant
	default:
		parts := strings.Split(text, "|")
		for _, part := range parts {
			part = strings.TrimSpace(part)
			i := slices.IndexFunc(attributeNames, func(name string) bool { return strings.EqualFold(name, part) })
			switch {
			case i >= 0 && (1<<i != directoryBit || directory) && (1<<i != temporary || !directory):
				bits |= 1 << i
			case !strings.EqualFold(part, "None") || len(parts) > 1:
				return 0, because("InvalidHeaderValue", "x-ms-file-attributes has an attribute that does not exist here.")
			}
		}
	}
	if directory {
		return bits | directoryBit, nil
	}
	return bits, nil
}

// permission accepts only the words that change no security descriptor.
func (c *call) permission(words ...string) error {
	if text := c.Header.Get("x-ms-file-permission"); text != "" && !slices.Contains(words, strings.ToLower(text)) {
		return refuse("FileInvalidPermission")
	}
	return nil
}

func (c *call) flag(header string) (bool, error) {
	switch strings.ToLower(c.Header.Get(header)) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	}
	return false, because("InvalidHeaderValue", "%s must be true or false.", header)
}

// metadata reads the metadata of the request, and says whether it has any. The
// names lose their letter case, because the names of HTTP headers have none.
func (c *call) metadata() (map[string]string, error) {
	out, size := map[string]string{}, 0
	for header, values := range c.Header {
		name, found := strings.CutPrefix(strings.ToLower(header), "x-ms-meta-")
		if !found {
			continue
		}
		size += len(name) + len(values[0])
		if len(values) != 1 || !metadataForm.MatchString(name) || !utf8.ValidString(values[0]) {
			return nil, refuse("InvalidMetadata")
		}
		out[name] = values[0]
	}
	if size > maxMetadata {
		return nil, refuse("MetadataTooLarge")
	}
	return out, nil
}

// The headers that describe the content of a file. They come with the prefix
// x-ms-, and are stored without it.
var contentHeaders = []string{"content-type", "content-encoding", "content-language", "content-disposition", "cache-control", "content-md5"}

// describe reads the headers about the content, and says whether there is one.
// On creation, the plain form of most of them means the same.
func (c *call) describe(create bool) (map[string]string, bool, error) {
	out, any := map[string]string{}, false
	for _, name := range contentHeaders {
		values := c.Header.Values("x-ms-" + name)
		if any = any || len(values) > 0; len(values) == 0 && create && name != "content-md5" && name != "content-disposition" {
			values = c.Header.Values(name)
		}
		if len(values) == 0 || values[0] == "" {
			continue
		}
		if len(values) > 1 || len(values[0]) > maxText {
			return nil, false, because("InvalidHeaderValue", "%s has at most %d bytes.", name, maxText)
		}
		out[name] = values[0]
	}
	return out, any, nil
}

// identifier reads a lease ID in one of the forms of a GUID.
func identifier(text string) (string, error) {
	digits := strings.ToLower(strings.NewReplacer("-", "", "{", "", "}", "", "(", "", ")", "").Replace(text[:min(len(text), 40)]))
	if len(text) > 38 || len(digits) != 32 || strings.Trim(digits, "0123456789abcdef") != "" {
		return "", because("InvalidHeaderValue", "A lease ID must be a GUID.")
	}
	return digits[:8] + "-" + digits[8:12] + "-" + digits[12:16] + "-" + digits[16:20] + "-" + digits[20:], nil
}

var spanForm = regexp.MustCompile(`^bytes=([0-9]{1,15})-([0-9]{0,15})$`)

// span reads x-ms-range or Range. An open span ends at the end of the file.
func (c *call) span(size int64) (first, last int64, found bool, err error) {
	text := c.Header.Get("x-ms-range")
	if text == "" {
		text = c.Header.Get("Range")
	}
	if text == "" {
		return 0, size - 1, false, nil
	}
	parts := spanForm.FindStringSubmatch(text[:min(len(text), 64)])
	if parts == nil {
		return 0, 0, false, because("InvalidHeaderValue", "A range is bytes=<first>-<last>.")
	}
	first, _ = strconv.ParseInt(parts[1], 10, 64)
	last = size - 1
	if parts[2] != "" {
		last, _ = strconv.ParseInt(parts[2], 10, 64)
	}
	if first >= size || last < first {
		return 0, 0, false, refuse("InvalidRange")
	}
	return first, last, true, nil
}

// number reads a number in a header or in the query.
func number(code, name, text string, low, high int64) (int64, error) {
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n < low || n > high {
		return 0, because(code, "%s must be a number from %d to %d.", name, low, high)
	}
	return n, nil
}

// outside is the URL of the account as the caller sees it. path is the part of
// the request below the account.
func outside(r *http.Request, path string) *url.URL {
	sent, err := url.ParseRequestURI(r.RequestURI) // a proxy gets the whole URL here
	if err != nil {
		sent = r.URL
	}
	base := &url.URL{Scheme: "http", Host: r.Host}
	if r.TLS != nil {
		base.Scheme = "https"
	}
	base.Path = strings.TrimSuffix(strings.TrimSuffix(sent.Path, path), "/")
	return base
}
