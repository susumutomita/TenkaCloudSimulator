package aws

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLargeObjectsAreStoredInParts(t *testing.T) {
	data := append(bytes.Repeat([]byte("tide"), objectPart/4), "last"...)
	const whole, begin, first, second, end, abort = "PUT ", "POST uploads=", "PUT partNumber=1&uploadId=u1", "PUT partNumber=2&uploadId=u1", "POST uploadId=u1", "DELETE uploadId=u1"
	refused := errors.New("no answer")
	for name, test := range map[string]struct {
		data   []byte
		fails  string
		status int
		answer string
		err    error
		want   []string
	}{
		"small":               {data: data[:objectPart], want: []string{whole}},
		"large":               {data: data, want: []string{begin, first, second, end}},
		"a refused start":     {data: data, fails: begin, status: 403, want: []string{begin}},
		"a refused part":      {data: data, fails: second, status: 403, want: []string{begin, first, second, abort}},
		"no answer to a part": {data: data, fails: first, err: refused, want: []string{begin, first, abort}},
		"a late failure":      {data: data, fails: end, status: 200, answer: "<Error><Code>InternalError</Code></Error>", want: []string{begin, first, second, end, abort}},
	} {
		t.Run(name, func(t *testing.T) {
			var calls []string
			var stored bytes.Buffer
			_, status, err := storeObject(func(method string, query url.Values, headers http.Header, body []byte) (http.Header, []byte, int, error) {
				call := method + " " + query.Encode()
				calls = append(calls, call)
				if (headers.Get("X-Amz-Meta-Tide") == "high") != (call == whole || call == begin) {
					t.Errorf("%s has the headers %v", call, headers)
				}
				if call == test.fails {
					return nil, []byte(test.answer), test.status, test.err
				}
				switch call {
				case begin:
					return nil, []byte("<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>"), 200, nil
				case end:
					var list struct {
						Part []struct{ PartNumber, ETag string }
					}
					if err := xml.Unmarshal(body, &list); err != nil || fmt.Sprint(list.Part) != `[{1 "e2"} {2 "e3"}]` {
						t.Error(err, list)
					}
				default:
					stored.Write(body)
				}
				return http.Header{"Etag": {fmt.Sprintf(`"e%d"`, len(calls))}}, nil, 200, nil
			}, http.Header{"X-Amz-Meta-Tide": {"high"}}, test.data)
			if !slices.Equal(calls, test.want) || !errors.Is(err, test.err) {
				t.Error(calls, err)
			}
			if good := err == nil && status == http.StatusOK; good != (test.fails == "") || good && !bytes.Equal(stored.Bytes(), test.data) {
				t.Error(status, err, stored.Len())
			}
		})
	}
}

// The AWS Emulator refuses a request of more than 16 MiB. Amazon S3 does not.
func TestAnObjectLargerThanARequestOfTheOwner(t *testing.T) {
	role := signer{"ExampleRole01", "synthetic-role-secret", "synthetic-only-session"}
	data := append(bytes.Repeat([]byte("tide"), emulatorBody/4), "last"...)
	var parts int
	var departs func()
	front, routes, secret, seen := relayFront(t, []string{"s3"}, func(w http.ResponseWriter, r *http.Request) {
		switch query := r.URL.Query(); {
		case query.Has("uploads"):
			parts = 0
			_, _ = w.Write([]byte("<InitiateMultipartUploadResult><UploadId>u1</UploadId></InitiateMultipartUploadResult>"))
		case query.Has("partNumber"):
			if parts++; departs != nil && parts == 2 {
				departs()
			}
			w.Header().Set("ETag", fmt.Sprintf(`"e%d"`, parts))
		case r.Method == http.MethodPost:
			w.Header().Set("Content-Type", "application/xml")
			w.Header().Set("X-Amz-Version-Id", "v1")
			_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><ETag>"whole-3"</ETag></CompleteMultipartUploadResult>`))
		}
	})
	grantRole(t, routes, role, time.Now().Add(time.Hour))
	operator, owner := signer{key: "TCSIMOPERATOR", secret: secret}, signer{key: routes.emulator.key, secret: routes.emulator.secret}
	put := func(as signer, headers map[string]string, body []byte) (int, http.Header, string, []relayed) {
		headers["X-Amz-Meta-Tide"], headers["Content-Type"], headers["If-None-Match"] = "high", "application/zip", "*"
		if as.token != "" {
			headers["X-Amz-Security-Token"] = as.token
		}
		before := len(seen())
		status, header, answer := deliver(t, front, signedAs(as.key, as.secret, "s3", "PUT", "/bucket/day%20one.zip", "/bucket/day%20one.zip", "", headers, body))
		return status, header, answer, seen()[before:]
	}
	shape := func(calls []relayed) (order []string, stored string) {
		for _, call := range calls {
			_, query, _ := strings.Cut(call.uri, "?")
			order = append(order, strings.TrimSpace(call.method+" "+query))
			if strings.Contains(query, "partNumber") || query == "" {
				stored += call.body
			}
		}
		return order, stored
	}
	whole := []string{"POST uploads=", "PUT partNumber=1&uploadId=u1", "PUT partNumber=2&uploadId=u1", "PUT partNumber=3&uploadId=u1", "POST uploadId=u1"}
	for name, test := range map[string]struct {
		caller, sender signer
		payload        string
	}{
		"the operator":       {operator, owner, payloadHash(data)},
		"a role":             {role, role, payloadHash(data)},
		"an unsigned upload": {role, role, unsignedPayload},
	} {
		status, header, answer, calls := put(test.caller, map[string]string{"X-Amz-Content-Sha256": test.payload}, data)
		order, stored := shape(calls)
		if status != 200 || answer != "" || header.Get("ETag") != `"whole-3"` || header.Get("X-Amz-Version-Id") != "v1" || header.Get("Content-Type") != "" || !slices.Equal(order, whole) || stored != string(data) {
			t.Fatalf("%s: %d %v %q %v", name, status, header, answer, order)
		}
		first, last := calls[0], calls[len(calls)-1]
		if first.header.Get("X-Amz-Meta-Tide") != "high" || first.header.Get("Content-Type") != "application/zip" || first.header.Get("If-None-Match") != "" || last.header.Get("If-None-Match") != "*" {
			t.Errorf("%s: %v %v", name, first.header, last.header)
		}
		for _, call := range calls {
			if !strings.HasPrefix(call.uri, "/bucket/day%20one.zip?") || !strings.Contains(call.header.Get("Authorization"), "Credential="+test.sender.key+"/") {
				t.Errorf("%s: %s %v", name, call.uri, call.header)
			}
		}
	}
	// Nothing appears if the content is not the signed one.
	status, _, _, calls := put(role, map[string]string{"X-Amz-Content-Sha256": payloadHash([]byte("another"))}, data)
	if order, _ := shape(calls); status == 200 || len(order) != 5 || order[4] != "DELETE uploadId=u1" || !strings.Contains(calls[4].header.Get("Authorization"), "Credential="+owner.key+"/") {
		t.Error(status, order)
	}
	// A caller that goes away leaves no parts behind.
	leaving, leave := context.WithCancel(t.Context())
	departs = leave
	before := len(seen())
	if _, err := routes.emulator.relayInParts(leaving, httptest.NewRequest(http.MethodPut, "/bucket/tide.zip", bytes.NewReader(data)), sdkSignature{service: "s3", region: "us-east-1"}, owner); err == nil {
		t.Error("an incomplete object was stored")
	}
	if calls := seen()[before:]; calls[len(calls)-1].method != http.MethodDelete {
		order, _ := shape(calls)
		t.Error(order)
	}
	departs = nil
	forged := signer{role.key, "another-secret", role.token}
	if status, _, _, calls := put(forged, map[string]string{"X-Amz-Content-Sha256": unsignedPayload}, data); status != http.StatusForbidden || len(calls) != 0 {
		t.Error("a forged signature stored an object", status, len(calls))
	}
	// A small object, and one with a checksum, stay one request.
	for _, test := range []struct {
		headers map[string]string
		body    []byte
	}{{map[string]string{}, data[:emulatorBody]}, {map[string]string{"X-Amz-Checksum-Crc32": "AAAAAA=="}, data}} {
		test.headers["X-Amz-Content-Sha256"] = payloadHash(test.body)
		if _, _, _, calls := put(operator, test.headers, test.body); len(calls) != 1 || calls[0].body != string(test.body) {
			t.Error(len(calls))
		}
	}
}
