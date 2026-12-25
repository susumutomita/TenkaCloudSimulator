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

// maxLine bounds the address of a request in a batch, as the server bounds that
// of a request on its own.
const maxLine = 32 << 10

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
// or relative to the account.
func (c *call) inner(p part) (*call, error) {
	invalid := because("InvalidInput", "A part of the batch is not an HTTP request.")
	if media, _, err := mime.ParseMediaType(p.header.Get("Content-Type")); err != nil || media != "application/http" {
		return nil, invalid
	}
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(p.body)))
	line, err := reader.ReadLine()
	if len(line) > maxLine {
		return nil, because("InvalidInput", "The address of a request in the batch is too long.")
	}
	// The official examples have a space within the address.
	method, address, _ := strings.Cut(line, " ")
	address, found := strings.CutSuffix(address, " HTTP/1.1")
	if err != nil || !found {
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
	target, err := url.Parse(address)
	if err != nil || target.Host != "" && !strings.EqualFold(target.Host, c.base.Host) {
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
	in := &call{Handler: c.Handler, tx: c.tx, base: c.base, method: method, path: path, query: query, header: http.Header(header), body: body}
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
		return wrap("batchresponse_"+id, []*response{out}, outer, false), nil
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
		return change(id, []*response{out}, changes[maxChanges:], true), nil
	}
	var first *call
	rows, answers := map[string]bool{}, []*response{}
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
			return change(id, []*response{out}, changes[i:], true), nil
		}
		answers = append(answers, out)
	}
	return change(id, answers, changes, false), nil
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

// mixed writes the answers to the requests as the parts of a batch. Each one
// repeats the Content-ID of its request.
func mixed(b *bytes.Buffer, boundary string, answers []*response, requests []part) error {
	for i, answer := range answers {
		r, err := answer.written()
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "--%s\r\nContent-Type: application/http\r\nContent-Transfer-Encoding: binary\r\n\r\nHTTP/1.1 %d %s\r\n", boundary, r.status, http.StatusText(r.status))
		header := r.header.Clone()
		if id := requests[i].header.Get("Content-ID"); id != "" {
			if header == nil {
				header = http.Header{}
			}
			header.Set("Content-ID", id)
		}
		_ = header.Write(b)
		b.WriteString("\r\n")
		b.Write(r.body)
		b.WriteString("\r\n")
	}
	fmt.Fprintf(b, "--%s--\r\n", boundary)
	return nil
}

func wrap(boundary string, answers []*response, requests []part, failed bool) *response {
	return batched(boundary, failed, func(b *bytes.Buffer) error { return mixed(b, boundary, answers, requests) })
}

func change(id string, answers []*response, requests []part, failed bool) *response {
	outer, inner := "batchresponse_"+id, "changesetresponse_"+id
	return batched(outer, failed, func(b *bytes.Buffer) error {
		fmt.Fprintf(b, "--%s\r\nContent-Type: multipart/mixed; boundary=%s\r\n\r\n", outer, inner)
		err := mixed(b, inner, answers, requests)
		fmt.Fprintf(b, "\r\n--%s--\r\n", outer)
		return err
	})
}

func batched(boundary string, failed bool, write func(*bytes.Buffer) error) *response {
	return &response{status: http.StatusAccepted, header: http.Header{"Content-Type": {"multipart/mixed; boundary=" + boundary}}, failed: failed,
		write: func(r *response) error {
			var b bytes.Buffer
			err := write(&b)
			r.body = b.Bytes()
			return err
		}}
}
