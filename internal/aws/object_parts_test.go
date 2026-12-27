package aws

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"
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
