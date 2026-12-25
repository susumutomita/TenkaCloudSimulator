package table

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
)

// maxChanges is the limit of Azure for one change set.
const maxChanges = 100

type part struct {
	header textproto.MIMEHeader
	body   []byte
}

// parts splits a multipart/mixed body. It reads one part more than the limit,
// so that the caller sees that there are too many.
func parts(contentType string, body []byte) ([]part, error) {
	invalid := because("InvalidInput", "The body is not a batch of multipart/mixed parts.")
	media, parameters, err := mime.ParseMediaType(contentType)
	if err != nil || media != "multipart/mixed" || parameters["boundary"] == "" {
		return nil, invalid
	}
	reader, out := multipart.NewReader(bytes.NewReader(body), parameters["boundary"]), []part{}
	for len(out) <= maxChanges {
		p, err := reader.NextRawPart()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, invalid
		}
		content, err := io.ReadAll(p)
		if err != nil {
			return nil, invalid
		}
		out = append(out, part{p.Header, content})
	}
	return out, nil
}

// inner reads the request in a part of a batch. Its URL is that of the account
// or relative to the account; the host in it is not compared.
func (c *call) inner(p part) (*call, error) {
	invalid := because("InvalidInput", "A part of the batch is not an HTTP request.")
	if media, _, err := mime.ParseMediaType(p.header.Get("Content-Type")); err != nil || media != "application/http" {
		return nil, invalid
	}
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(p.body)))
	line, err := reader.ReadLine()
	words := strings.Fields(line)
	if err != nil || len(words) != 3 {
		return nil, invalid
	}
	header, err := reader.ReadMIMEHeader()
	if err != nil && err != io.EOF { // without a body, the last empty line can be missing
		return nil, invalid
	}
	body, err := io.ReadAll(reader.R)
	if err != nil {
		return nil, invalid
	}
	target, err := url.Parse(words[1])
	if err != nil {
		return nil, refuse("InvalidUri")
	}
	query, err := url.ParseQuery(target.RawQuery)
	if err != nil {
		return nil, refuse("InvalidQueryParameterValue")
	}
	if sent := header.Values("X-Ms-Version"); len(sent) > 0 && !slices.Equal(sent, []string{APIVersion}) {
		return nil, because("InvalidHeaderValue", "The header x-ms-version must be "+APIVersion+".")
	}
	path := strings.TrimPrefix(strings.TrimPrefix(target.EscapedPath(), c.base.EscapedPath()), "/")
	in := &call{Handler: c.Handler, tx: c.tx, base: c.base, method: words[0], path: path, query: query, header: http.Header(header), body: body}
	return in, in.prepare()
}

// batch runs one query, or a change set whose changes are stored together or
// not at all.
func (c *call) batch() (*response, error) {
	if len(c.query) > 0 {
		return nil, because("UnsupportedQueryParameter", "A batch has no query parameters.")
	}
	outer, err := parts(c.header.Get("Content-Type"), c.body)
	if err != nil {
		return nil, err
	}
	if len(outer) != 1 {
		return nil, because("InvalidInput", "A batch holds exactly one change set or one query.")
	}
	id := newID()
	if media, _, _ := mime.ParseMediaType(outer[0].header.Get("Content-Type")); media != "multipart/mixed" {
		in, err := c.inner(outer[0])
		if err == nil && in.method != http.MethodGet {
			err = because("InvalidInput", "A change must be in a change set.")
		}
		var out *response
		if err == nil {
			out, err = in.run(in)
		}
		if out, err = settle(out, err, ""); err != nil {
			return nil, err
		}
		return wrap("batchresponse_"+id, []string{out.text(outer[0])}, false), nil
	}
	changes, err := parts(outer[0].header.Get("Content-Type"), outer[0].body)
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return nil, because("InvalidInput", "The change set is empty.")
	}
	if len(changes) > maxChanges {
		out := refusal(because("InvalidInput", "The batch request operation exceeds the maximum 100 changes per change set."), fmt.Sprintf("%d:", maxChanges))
		return change(id, []string{out.text(changes[maxChanges])}, true), nil
	}
	var first *call
	rows, texts := map[string]bool{}, []string{}
	for i, p := range changes {
		var out *response
		in, err := c.inner(p)
		if first == nil {
			first = in
		}
		switch {
		case err != nil:
		case !in.change:
			err = because("InvalidInput", "A change set holds only changes of entities.")
		case in.partition != first.partition || !strings.EqualFold(in.table, first.table):
			err = because("InvalidInput", "All changes of a change set must be in one partition of one table.")
		case rows[in.row]:
			err = refuse("InvalidDuplicateRow")
		default:
			rows[in.row] = true
			out, err = in.run(in)
		}
		if out, err = settle(out, err, fmt.Sprintf("%d:", i)); err != nil {
			return nil, err
		}
		if out.failed {
			// The only answer of a change set that failed is that of the change that failed.
			return change(id, []string{out.text(p)}, true), nil
		}
		texts = append(texts, out.text(p))
	}
	return change(id, texts, false), nil
}

// settle turns a refusal into the answer of one operation. Any other error is
// a failure of the whole batch.
func settle(out *response, err error, place string) (*response, error) {
	var p *problem
	if !errors.As(err, &p) {
		return out, err
	}
	out = refusal(err, place)
	out.failed = true
	return out, nil
}

// text is the response as the part of a batch. It repeats the Content-ID of
// the request.
func (r *response) text(request part) string {
	var b bytes.Buffer
	b.WriteString("Content-Type: application/http\r\nContent-Transfer-Encoding: binary\r\n\r\n")
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", r.status, http.StatusText(r.status))
	header := http.Header{}
	for name, values := range r.header {
		header[name] = values
	}
	if id := request.header.Get("Content-ID"); id != "" {
		header.Set("Content-ID", id)
	}
	_ = header.Write(&b)
	b.WriteString("\r\n")
	b.Write(r.body)
	return b.String()
}

func mixed(boundary string, texts []string) string {
	var b strings.Builder
	for _, text := range texts {
		b.WriteString("--" + boundary + "\r\n" + text + "\r\n")
	}
	return b.String() + "--" + boundary + "--\r\n"
}

func wrap(boundary string, texts []string, failed bool) *response {
	return &response{status: http.StatusAccepted, body: []byte(mixed(boundary, texts)), failed: failed,
		header: http.Header{"Content-Type": {"multipart/mixed; boundary=" + boundary}}}
}

func change(id string, texts []string, failed bool) *response {
	boundary := "changesetresponse_" + id
	return wrap("batchresponse_"+id, []string{"Content-Type: multipart/mixed; boundary=" + boundary + "\r\n\r\n" + mixed(boundary, texts)}, failed)
}
