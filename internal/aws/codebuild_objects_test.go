package aws

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestBuildObjectCLITransfer(t *testing.T) {
	policy, err := core.ParsePolicy([]byte(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"arn:aws:s3:::test-bucket/*"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("unsigned request")
		}
		switch r.Method {
		case "HEAD":
			switch r.URL.Path {
			case "/test-bucket/input.zip":
				w.Header().Set("Content-Length", "9")
				w.Header().Set("Content-Type", "application/zip")
				w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
				w.Header().Set("ETag", `"unit"`)
				w.Header().Set("X-Amz-Meta-Extra", "omitted")
			case "/test-bucket/other":
				w.Header().Set("X-Amz-Bucket-Region", "us-west-2")
			case "/test-bucket/large":
				w.Header().Set("Content-Length", "16777217")
			case "/test-bucket/bad":
				w.Header().Set("Content-Length", "0")
				w.Header().Set("ETag", strings.Repeat("x", 513))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "PUT":
			writes.Add(1)
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != "123456789" || r.Header.Get("Content-Type") != "application/zip" || r.URL.Path != "/test-bucket/input.zip" {
				t.Error("wrong upload")
			}
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
	}))
	defer server.Close()
	routes := &ServiceRoutes{emulator: &localEmulator{host: strings.TrimPrefix(server.URL, "https://"), transport: server.Client().Transport.(*http.Transport), key: "test", secret: "test"}}
	for _, tc := range []struct {
		key    string
		status int
	}{
		{"input.zip", 200}, {"missing", 404}, {"large", 400}, {"bad", 502}, {"other", 403},
	} {
		status, reply := routes.buildObject(context.Background(), "us-east-1", policy, "S3.HeadObject", []byte("test-bucket/"+tc.key+"\n"))
		if status != tc.status {
			t.Fatalf("%s: got %d, want %d", tc.key, status, tc.status)
		}
		if status == 200 {
			var m map[string]string
			if len(reply) < 2 || reply[0] != 0 || json.Unmarshal(reply[1:], &m) != nil || len(m) != 4 ||
				m["content-length"] != "9" || m["content-type"] != "application/zip" || m["etag"] != `"unit"` || m["last-modified"] != "Mon, 02 Jan 2006 15:04:05 GMT" {
				t.Fatalf("unexpected metadata %q", reply)
			}
		}
	}
	for _, tc := range []struct {
		digest string
		status int
	}{
		{"", 400}, {"AAAAAAAAAAA=", 400}, {"rosUhgp5mIg=", 200}, // CRC64NVME check value for "123456789".
	} {
		data := []byte("test-bucket/input.zip\napplication/zip\t" + tc.digest + "\n123456789")
		status, _ := routes.buildObject(context.Background(), "us-east-1", policy, "S3.PutObject", data)
		if status != tc.status {
			t.Fatalf("digest %q: got %d, want %d", tc.digest, status, tc.status)
		}
	}
	if writes.Load() != 1 {
		t.Fatal("bad checksum reached the backend")
	}
}
