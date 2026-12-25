package dataplane

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// The most that a program gets with a request. The body crosses the sandbox in
// Base64, and shares the 256 KiB of an event with the rest.
const (
	MaxBody    = 128 << 10
	MaxHeaders = 16 << 10
	MaxTarget  = 8 << 10
)

// Request is a request to a program of the project, without what is only for
// the simulator. Path is escaped and begins with a slash.
type Request struct {
	Method, Path, Query, Client string
	Headers                     http.Header
	Body                        []byte
}

// Reply is what a program answered, or what the simulator answers for it.
type Reply struct {
	Status  int
	Headers http.Header
	Body    []byte
	// Failed says why the program did not answer itself.
	Failed string
}

// Fail is a reply of the simulator.
func Fail(status int, format string, args ...any) Reply {
	return Reply{Status: status, Failed: fmt.Sprintf(format, args...)}
}

// Read reads a request for the program at an escaped path. A reply that has a
// status is the refusal of one.
func Read(w http.ResponseWriter, r *http.Request, path string) (Request, Reply) {
	if len(path)+len(r.URL.RawQuery) > MaxTarget {
		return Request{}, Fail(http.StatusRequestURITooLong, "The path and the query are larger than the limit of the simulator, %d bytes.", MaxTarget)
	}
	q := Request{Method: r.Method, Path: path, Query: r.URL.RawQuery, Client: Client(r).String(), Headers: http.Header{}}
	size := 0
	for name, values := range Headers(r) {
		// The credentials of the caller are those of the simulator. WSGI writes a
		// dash as an underscore, so a name with one could pass for any other.
		if name == "Authorization" || strings.Contains(name, "_") {
			continue
		}
		for _, value := range values {
			size += len(name) + len(value)
		}
		q.Headers[name] = values
	}
	if size > MaxHeaders {
		return Request{}, Fail(http.StatusRequestHeaderFieldsTooLarge, "The headers are larger than the limit of the simulator, %d bytes.", MaxHeaders)
	}
	var err error
	if q.Body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody)); err != nil {
		return Request{}, Fail(http.StatusRequestEntityTooLarge, "The body is larger than the limit of the simulator, %d bytes, or could not be read.", MaxBody)
	}
	return q, Reply{}
}

// returned are the headers that a program may set. Cookies, redirections,
// caching and the security policy stay with the simulator.
var returned = map[string]bool{"content-type": true, "content-language": true, "content-disposition": true, "etag": true, "last-modified": true, "vary": true, "allow": true, "retry-after": true}

var headerName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")

// Write sends the reply to the request r.
func (reply Reply) Write(w http.ResponseWriter, r *http.Request) {
	Protect(w.Header())
	w.Header().Set("Cache-Control", "no-store")
	if reply.Failed != "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(reply.Status)
		_, _ = io.WriteString(w, reply.Failed+"\n")
		return
	}
	for name, values := range reply.Headers {
		for _, value := range values {
			if headerName.MatchString(name) && !strings.ContainsAny(value, "\r\n\x00") && returned[strings.ToLower(name)] {
				w.Header().Add(name, value)
			}
		}
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	w.WriteHeader(reply.Status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(reply.Body)
	}
}
