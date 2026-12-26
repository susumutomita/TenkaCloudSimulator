package table

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

// response is an answer. A failed one is the answer of a batch whose changes
// must not be stored.
type response struct {
	status int
	header http.Header
	body   []byte
	failed bool
	// write makes the body, and headers that depend on it, after the
	// transaction: the one connection to the state file does not wait for JSON.
	write func(*response) error
}

func (r *response) written() (*response, error) {
	if r.write == nil {
		return r, nil
	}
	return r, r.write(r)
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
	"AuthorizationFailure":          {403, "", "Only the configured local Azure owner may use this account."},
	"DuplicatePropertiesSpecified":  {400, "", "A property is specified more than one time."},
	"EntityAlreadyExists":           {409, "", "The specified entity already exists."},
	"EntityTooLarge":                {400, "", "The entity is larger than the maximum size permitted."},
	"InternalError":                 {500, "", "The server encountered an internal error. Please retry the request."},
	"InvalidDuplicateRow":           {400, "", "A command with this RowKey is already present in the batch. An entity can appear only once in a batch."},
	"InvalidHeaderValue":            {400, "", ""},
	"InvalidInput":                  {400, "", "One of the request inputs is not valid."},
	"InvalidQueryParameterValue":    {400, "", "An invalid value was specified for one of the query parameters in the request URI."},
	"InvalidResourceName":           {400, "", "The specified resource name contains invalid characters."},
	"InvalidUri":                    {400, "", "The requested URI doesn't represent any resource on the server."},
	"InvalidValueType":              {400, "", "The value specified is invalid."},
	"MethodNotAllowed":              {405, "", "The requested method is not allowed on the specified resource."},
	"MissingRequiredHeader":         {400, "", ""},
	"NoAuthenticationInformation":   {401, "", "The request has no valid access token of the simulator."},
	"NotImplemented":                {501, "", "The requested operation is not implemented on the specified resource."},
	"OutOfRangeInput":               {400, "", "One of the request inputs is out of range."},
	"OutOfRangeQueryParameterValue": {400, "", "A query parameter specified in the request URI is outside the permissible range."},
	"PropertiesNeedValue":           {400, "", "The values are not specified for all properties in the entity."},
	"PropertyNameInvalid":           {400, "", "The property name is invalid."},
	"PropertyNameTooLong":           {400, "", "The property name exceeds the maximum allowed length."},
	"PropertyValueTooLarge":         {400, "", "The property value is larger than the maximum size permitted."},
	"QuotaExceeded":                 {409, "", "The account is at a limit of the simulator."},
	"RequestBodyTooLarge":           {413, "", "The size of the request body exceeds the maximum size permitted."},
	"ResourceNotFound":              {404, "", "The specified resource does not exist."},
	"TableAlreadyExists":            {409, "", "The table specified already exists."},
	"TableNotFound":                 {404, "", "The table specified does not exist."},
	"TooManyProperties":             {400, "", "The entity contains more properties than allowed."},
	"UnsupportedQueryParameter":     {400, "", ""},
	"UpdateConditionNotSatisfied":   {412, "", "The update condition specified in the request was not satisfied."},
}

func refuse(code string) error { return because(code, problems[code].text) }

func because(code, text string) error { return &problem{problems[code].status, code, text} }

// refusal is the answer to an error. A failure of the storage shows no detail,
// and is never the answer that something does not exist. place is the number of
// the operation in a batch, with a colon.
func refusal(err error, place string) *response {
	var p *problem
	if !errors.As(err, &p) {
		errors.As(refuse("InternalError"), &p)
	}
	body, _ := json.Marshal(map[string]any{"odata.error": map[string]any{"code": p.code,
		"message": map[string]any{"lang": "en-US", "value": place + p.text}}})
	return &response{status: p.status, body: body, header: http.Header{"Content-Type": {mediaTypes[minimalMetadata]}, "X-Ms-Error-Code": {p.code}}}
}

// The levels of metadata of a response.
const (
	noMetadata = iota
	minimalMetadata
	fullMetadata
)

var (
	levels     = map[string]int{"": minimalMetadata, "nometadata": noMetadata, "minimalmetadata": minimalMetadata, "fullmetadata": fullMetadata}
	mediaTypes = []string{
		"application/json;odata=nometadata;streaming=true;charset=utf-8",
		"application/json;odata=minimalmetadata;streaming=true;charset=utf-8",
		"application/json;odata=fullmetadata;streaming=true;charset=utf-8",
	}
)

// level is the level of metadata that $format or, without it, Accept asks for.
func (c *call) level() (int, error) {
	accept := c.query.Get("$format")
	if accept == "" {
		accept = strings.Join(c.header.Values("Accept"), ",")
	}
	if accept == "" {
		return minimalMetadata, nil
	}
	for _, item := range strings.Split(accept, ",") {
		media, parameters, err := mime.ParseMediaType(item)
		if err != nil || media != "application/json" && media != "application/*" && media != "*/*" {
			continue
		}
		if level, known := levels[strings.ToLower(parameters["odata"])]; known {
			return level, nil
		}
	}
	return 0, because("InvalidHeaderValue", "The response is JSON with odata=nometadata, minimalmetadata or fullmetadata. Accept or $format asks for something else.")
}

// answer is a response with a JSON object. about completes the metadata URL.
func (c *call) answer(status, level int, about string, describe func() map[string]any, header http.Header) *response {
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", mediaTypes[level])
	return &response{status: status, header: header, write: func(r *response) (err error) {
		body := describe()
		if level != noMetadata {
			body["odata.metadata"] = c.base.String() + "/$metadata#" + about
		}
		r.body, err = json.Marshal(body)
		return err
	}}
}

// page is a response with a list of at most limit of the n items that were
// read. It ends before maxPageBytes of JSON, because names in $select make an
// answer much larger than what is stored. next names the first item left out.
func (c *call) page(level int, about string, limit, n int, describe func(int) map[string]any, next func(int, http.Header)) *response {
	return &response{status: http.StatusOK, header: http.Header{"Content-Type": {mediaTypes[level]}}, write: func(r *response) error {
		var b bytes.Buffer
		b.WriteByte('{')
		if level != noMetadata {
			metadata, _ := json.Marshal(c.base.String() + "/$metadata#" + about)
			fmt.Fprintf(&b, `"odata.metadata":%s,`, metadata)
		}
		b.WriteString(`"value":[`)
		for i := range n {
			if i == limit {
				next(i, r.header)
				break
			}
			item, err := json.Marshal(describe(i))
			if err != nil {
				return err
			}
			if i > 0 {
				if b.Len()+len(item) > maxPageBytes {
					next(i, r.header)
					break
				}
				b.WriteByte(',')
			}
			b.Write(item)
		}
		b.WriteString("]}")
		r.body = b.Bytes()
		return nil
	}}
}

// created answers a creation, with or without the new object as Prefer says.
func (c *call) created(link, about, tag string, describe func(level int) map[string]any) (*response, error) {
	level, err := c.level()
	if err != nil {
		return nil, err
	}
	header := http.Header{"Location": {c.base.String() + "/" + link}}
	if tag != "" {
		header.Set("ETag", tag)
	}
	prefer := strings.ToLower(strings.TrimSpace(c.header.Get("Prefer")))
	if prefer == "return-no-content" || prefer == "return-content" {
		header.Set("Preference-Applied", prefer)
	}
	if prefer == "return-no-content" {
		header.Set("DataServiceId", c.base.String()+"/"+link)
		return &response{status: http.StatusNoContent, header: header}, nil
	}
	return c.answer(http.StatusCreated, level, about, func() map[string]any { return describe(level) }, header), nil
}

// link is the address of an entity below the account.
func link(table string, e *entity) string {
	quote := func(key string) string { return url.PathEscape(strings.ReplaceAll(key, "'", "''")) }
	return table + "(PartitionKey='" + quote(e.partition) + "',RowKey='" + quote(e.row) + "')"
}

// describe is an entity in a response. With names it has only these
// properties, and null for one that the entity does not have.
func (c *call) describe(table string, e *entity, names []string, level int) map[string]any {
	out := map[string]any{}
	if names == nil {
		names = append(names, "PartitionKey", "RowKey", "Timestamp")
		for name := range e.properties {
			names = append(names, name)
		}
	}
	for _, name := range names {
		v, found := e.get(name)
		if !found {
			out[name] = nil
			continue
		}
		out[name] = v.wire()
		if system := name == "Timestamp"; level == fullMetadata && system || level != noMetadata && !system && v.annotated() {
			out[name+"@odata.type"] = v.Type
		}
	}
	if level == fullMetadata {
		out["odata.type"], out["odata.etag"], out["odata.editLink"] = c.cfg.Account+"."+table, e.tag(), link(table, e)
		out["odata.id"] = c.base.String() + "/" + link(table, e)
	}
	return out
}

// continuation makes a token from the first key of the next page. A key can
// hold what a header cannot, and can be empty.
func continuation(key string) string {
	return "1!" + base64.RawURLEncoding.EncodeToString([]byte(key))
}

// token reads the key back. A page without a token begins at the first key.
func token(query url.Values, name string) (string, error) {
	if !query.Has(name) {
		return "", nil
	}
	text, ok := strings.CutPrefix(query.Get(name), "1!")
	key, err := base64.RawURLEncoding.DecodeString(text)
	if !ok || err != nil || !utf8.Valid(key) {
		return "", refuse("InvalidQueryParameterValue")
	}
	return string(key), nil
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
