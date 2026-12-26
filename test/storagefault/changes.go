package storagefault

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// maxChanges bounds the changes of one request.
const maxChanges = 400

var (
	changed sync.Map // name of a change -> true
	digits  = regexp.MustCompile(`[0-9]+`)
)

// change sends a request that the service accepts once more with each of its
// members and query parameters gone or of another kind, and undoes each. The
// service may accept or refuse these, but must not fail.
func (d *DB) change(h http.Handler, request func() *http.Request, body []byte) {
	d.t.Helper()
	first := request()
	name := first.Method + " " + digits.ReplaceAllString(first.URL.Path, "0")
	left := maxChanges
	send := func(what string, r *http.Request) {
		d.t.Helper()
		if _, sent := changed.LoadOrStore(name+" "+what, true); sent || left == 0 {
			return
		}
		left--
		// A change can also ask for an answer that waits.
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		recorder := httptest.NewRecorder()
		if err := d.undone(func() { h.ServeHTTP(recorder, r.WithContext(ctx)) }); err != nil {
			d.t.Fatal(err)
		}
		if ctx.Err() == nil && recorder.Code >= 500 && recorder.Code != http.StatusNotImplemented {
			d.t.Errorf("%s, with %s: %d %.300s", name, what, recorder.Code, recorder.Body)
		}
	}
	query := first.URL.Query()
	for _, key := range append(slices.Sorted(maps.Keys(query)), "noSuchParameter") {
		for _, values := range [][]string{nil, {"-?"}, {"1", "2"}} {
			r := request()
			q := maps.Clone(query)
			if q[key] = values; values == nil {
				delete(q, key)
			}
			r.URL.RawQuery = q.Encode()
			send(fmt.Sprintf("%s=%q", key, values), r)
		}
	}
	var document map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	if decoder.UseNumber(); decoder.Decode(&document) != nil || document == nil {
		return
	}
	otherValues(document, "", func(what string) {
		d.t.Helper()
		text, _ := json.Marshal(document)
		r := request()
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(text)), int64(len(text))
		send(what, r)
	})
}

// otherValues calls try while each value in the document is gone or another one.
func otherValues(in any, path string, try func(what string)) {
	switch in := in.(type) {
	case map[string]any:
		in["noSuchMember"] = true
		try(path + ".noSuchMember")
		delete(in, "noSuchMember")
		for _, key := range slices.Sorted(maps.Keys(in)) {
			value, place := in[key], digits.ReplaceAllString(path+"."+key, "0")
			delete(in, key)
			try(place + " gone")
			for _, other := range []any{nil, true, -1, "", "~", strings.Repeat("x", 5000), []any{}, map[string]any{}} {
				in[key] = other
				try(fmt.Sprintf("%s %.10v", place, other))
			}
			in[key] = value
			otherValues(value, place, try)
		}
	case []any:
		if len(in) == 0 {
			return
		}
		value := in[0]
		for _, other := range []any{nil, -1, "~", map[string]any{}} {
			in[0] = other
			try(fmt.Sprintf("%s[] %.10v", path, other))
		}
		in[0] = value
		otherValues(value, path+"[]", try)
	}
}
