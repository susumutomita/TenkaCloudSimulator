// Package resttest calls every method of an API that rest serves, so a new
// method is tried with what is missing and what is malformed without a test of
// its own. Only tests import it.
package resttest

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// EveryMethod calls each method with the IDs of resources that exist, by
// collection, and then with IDs that do not. send takes the path after the
// project and returns the status and the reply. No request may end in an
// internal error, and one that names a missing resource, an unknown member or a
// page token of nobody must be refused.
func EveryMethod(t *testing.T, api rest.API, ids map[string]string, send func(method, target, body string) (int, string)) {
	t.Helper()
	keys := slices.SortedFunc(maps.Keys(api.Methods), func(a, b string) int {
		// What removes comes last, so the others still find what they name.
		if x, y := removes(a), removes(b); x != y {
			if x {
				return 1
			}
			return -1
		}
		return strings.Compare(a, b)
	})
	try := func(key, target, body string, refused bool) {
		t.Helper()
		method, _, _ := strings.Cut(key, " ")
		code, reply := send(method, target, body)
		if code >= 500 && code != 501 || refused && code < 400 {
			t.Errorf("%s %s %s: %d %.300s", method, target, body, code, reply)
		}
	}
	gone := 0
	for _, key := range keys {
		m := api.Methods[key]
		_, pattern, _ := strings.Cut(key, " ")
		stars := strings.Count(pattern, "*")
		for star := range stars {
			gone++ // an earlier method may have created what it named
			target := fill(pattern, ids, star, gone)
			if strings.HasPrefix(pattern, "locations/*") && star == 0 {
				continue // the package rest checks locations
			}
			body := ""
			if m.Body > 0 {
				body = "{}"
			}
			try(key, target, body, m.Body == 0)
		}
		target := fill(pattern, ids, -1, 0)
		for _, name := range m.Query {
			value := url.QueryEscape("-?")
			try(key, target+"?"+name+"="+value, "", name == "pageToken" || name == "pageSize")
		}
		if m.Body == 0 {
			continue
		}
		create := ""
		for _, name := range m.Query {
			if strings.HasSuffix(name, "Id") {
				create = "?" + name + "=every-method"
			} else if name == "updateMask" {
				create = "?updateMask=labels"
				try(key, target+"?updateMask=noSuchMember", "{}", true)
				try(key, target+"?updateMask=name", `{"name":"other"}`, true)
			}
		}
		for _, body := range []string{`{"noSuchMember":1}`, `[]`} {
			try(key, target+create, body, true)
		}
		try(key, target+create, `{"name":1}`, false) // an API may ignore a member that it only returns
	}
	for _, key := range keys {
		m := api.Methods[key]
		_, pattern, _ := strings.Cut(key, " ")
		body := ""
		if m.Body > 0 {
			body = "{}"
		}
		try(key, fill(pattern, ids, -1, 0), body, false)
	}
}

func removes(key string) bool {
	return strings.HasPrefix(key, "DELETE") || strings.HasSuffix(key, ":destroy") || strings.HasSuffix(key, ":purge")
}

// fill puts an ID for each star, and one that does not exist for the star at
// the position missing.
func fill(pattern string, ids map[string]string, missing, gone int) string {
	segments, star := strings.Split(pattern, "/"), 0
	for i, segment := range segments {
		if !strings.HasPrefix(segment, "*") {
			continue
		}
		id, known := ids[segments[i-1]]
		if star == missing || !known {
			id = fmt.Sprint("gone-", gone)
			if _, err := strconv.Atoi(ids[segments[i-1]]); err == nil {
				id = "9999"
			}
		}
		segments[i], star = id+segment[1:], star+1
	}
	return strings.Join(segments, "/")
}
