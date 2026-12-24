package catalog

import (
	"bytes"
	"io"
	"net/http"
)

// NativeCall names one API call of an AWS service that the simulator serves
// outside the catalog engine. Parameters and Resources are the only values of
// the request that its event keeps, so the caller lists them one by one.
type NativeCall struct {
	Source, Name, Region string
	Parameters           map[string]any
	Resources            []NativeResource
}

// NativeResource is one entry of the Resources member of LookupEvents.
type NativeResource struct {
	Type string `json:"ResourceType"`
	Name string `json:"ResourceName"`
}

// nativeAuditWriter holds the response of an audited native call back until
// its event is stored. The handler may write while its own transaction is
// open, and the database has one connection, so the event has to wait for the
// handler to return. The body is passed on without being read.
type nativeAuditWriter struct {
	http.ResponseWriter
	call   *NativeCall
	status int
	code   string
	body   bytes.Buffer
}

func (a *nativeAuditWriter) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
}

func (a *nativeAuditWriter) Write(data []byte) (int, error) {
	a.WriteHeader(http.StatusOK)
	return a.body.Write(data)
}

// noteError keeps the code only: an error message can repeat any value of the
// refused request, which is not on the list of recorded values.
func (a *nativeAuditWriter) noteError(code, _ string) { a.code = code }

// NoteError tells the event of an audited request which error its response
// reports. It does nothing for a request that is not audited.
func NoteError(w http.ResponseWriter, code, message string) {
	if noter, ok := w.(errorNoter); ok {
		noter.noteError(code, message)
	}
}

// NoteParameter adds an accepted request value to the event of an audited
// native call. It does nothing for a request that is not audited.
func NoteParameter(w http.ResponseWriter, name string, value any) {
	if a, ok := w.(*nativeAuditWriter); ok {
		a.call.Parameters[name] = value
	}
}

// NoteResource names the one resource that an audited native call has changed.
// It replaces what a lookup before the call found, because another request may
// have created or deleted that resource in between. It does nothing for a
// request that is not audited.
func NoteResource(w http.ResponseWriter, kind, name string) {
	if a, ok := w.(*nativeAuditWriter); ok {
		a.call.Resources = []NativeResource{{Type: kind, Name: name}}
	}
}

// MaxBytesReader is http.MaxBytesReader for a handler whose request may be
// audited. The original writer has to see a body that is too large, because it
// then closes the connection.
func MaxBytesReader(w http.ResponseWriter, body io.ReadCloser, limit int64) io.ReadCloser {
	if a, ok := w.(*nativeAuditWriter); ok {
		w = a.ResponseWriter
	}
	return http.MaxBytesReader(w, body, limit)
}

// AuditNative records one native call that changes something in the event
// history that LookupEvents reads. The handler has to write to the returned
// writer, and the returned function has to run after the handler is done: it
// stores the event and then sends the response. The rules are those of a
// catalog request: a refused call is recorded with its error code, and a 5xx
// response or a panic is not recorded.
func (e *Engine) AuditNative(w http.ResponseWriter, r *http.Request, principal string, call NativeCall) (http.ResponseWriter, func()) {
	if e == nil || !e.cloudTrailEvents {
		return w, func() {}
	}
	if call.Parameters == nil {
		call.Parameters = map[string]any{}
	}
	a := &nativeAuditWriter{ResponseWriter: w, call: &call}
	return a, func() {
		if failure := recover(); failure != nil {
			panic(failure)
		}
		if a.status == 0 {
			a.status = http.StatusOK
		}
		if a.status < 500 {
			requestID := w.Header().Get("X-Amzn-RequestId")
			if requestID == "" {
				requestID = w.Header().Get("X-Amz-Request-Id")
			}
			if requestID == "" {
				// The event and the response have to name the same request.
				if id, err := newID("uuid", ""); err == nil {
					requestID = id
					w.Header().Set("X-Amzn-RequestId", id)
				}
			}
			e.recordCloudTrailEvent(r, auditedCall{source: call.Source, name: call.Name, region: call.Region, principal: principal,
				requestID: requestID, failed: a.status >= 400, code: a.code, parameters: call.Parameters, resources: call.Resources})
		}
		w.WriteHeader(a.status)
		_, _ = w.Write(a.body.Bytes())
	}
}
