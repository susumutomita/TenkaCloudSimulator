package aws

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const inventoryFixture = `<DistributionList><IsTruncated>false</IsTruncated><Quantity>1</Quantity><Items><DistributionSummary><Id>EDGEX1</Id><Enabled>true</Enabled><DomainName>127.0.0.1:43210</DomainName><Origins><Items><Origin><S3OriginConfig/></Origin></Items></Origins></DistributionSummary></Items></DistributionList>`

func TestLocalCloudFrontInventory(t *testing.T) {
	bindings, err := viewerBindings([]byte(inventoryFixture), nameNone)
	if err != nil || len(bindings) != 1 || bindings["127.0.0.1:43210"] != "EDGEX1" {
		t.Fatalf("inventory %v %v", bindings, err)
	}
	for _, tc := range [][2]string{
		{"Enabled>true", "Enabled>false"}, {"127.0.0.1", "localhost"}, {"127.0.0.1", "0.0.0.0"}, {"127.0.0.1", "[::1]"}, {"43210", "443"}, {"43210", "04444"}, {"43210", "65536"}, {"S3OriginConfig", "CustomOriginConfig"}, {"EDGEX1", "bad/id"}, {"Truncated>false", "Truncated>true"}, {"Quantity>1", "Quantity>2"},
	} {
		if got, _ := viewerBindings([]byte(strings.Replace(inventoryFixture, tc[0], tc[1], 1)), nameNone); len(got) > 0 {
			t.Errorf("accepted %v", tc)
		}
	}
	for _, spec := range [][]string{{"cloudfront.viewers=aws-emulator"}, {"cloudfront.viewers=tenka"}, {"s3=aws-emulator", "cloudfront.viewers=aws-emulator", "cloudfront.viewers=aws-emulator"}} {
		if _, err := NewServiceRoutes(spec, ""); err == nil {
			t.Errorf("accepted %v", spec)
		}
	}
	var r *ServiceRoutes
	r.StartCloudFrontViewers(tls.Certificate{})()
}

func TestLocalCloudFrontReadBoundary(t *testing.T) {
	const local = "127.0.0.1:43210"
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_aws/cloudfront/EDGEX1/leaf.js" || r.URL.RawQuery != "v=2" || r.Header.Get("Range") != "bytes=0-2" {
			t.Error("unexpected viewer resource")
		}
		for _, k := range []string{"Authorization", "Cookie", "X-Amz-Security-Token", "X-Simulator-Token", "X-Forwarded-For"} {
			if r.Header.Get(k) != "" {
				t.Errorf("forwarded %s", k)
			}
		}
		w.Header().Set("Set-Cookie", "synthetic=1")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		w.WriteHeader(403)
		_, _ = io.WriteString(w, "no")
	}))
	defer upstream.Close()
	e := &localEmulator{host: upstream.Listener.Addr().String(), transport: upstream.Client().Transport.(*http.Transport)}
	handler := e.viewer(local, "EDGEX1")
	for _, tc := range []struct {
		method, host, path string
		want               int
	}{
		{"GET", local, "/leaf.js?v=2", 403}, {"HEAD", local, "/leaf.js?v=2", 403},
		{"PUT", local, "/", 405}, {"GET", "example.invalid", "/", 400}, {"GET", local, "/../", 400}, {"GET", local, "/%2f", 400}, {"GET", local, "https://example.invalid/", 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Host = tc.host
		for _, k := range []string{"Cookie", "X-Amz-Security-Token", "X-Simulator-Token", "X-Forwarded-For"} {
			r.Header.Set(k, "local")
		}
		r.Header.Set("Range", "bytes=0-2")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want || w.Header().Get("Set-Cookie") != "" {
			t.Errorf("status for %#v: %d", tc, w.Code)
		}
		if tc.want == 403 && (w.Header().Get("Content-Security-Policy") == "" || ((tc.method == "GET") != (w.Body.String() == "no"))) {
			t.Errorf("viewer policy or body for %#v", tc)
		}
	}
}

func TestLocalCloudFrontViewersFollowInventory(t *testing.T) {
	held, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	addr := held.Addr().String()
	inventory := strings.ReplaceAll(inventoryFixture, "127.0.0.1:43210", addr)
	var state atomic.Int32
	var polls atomic.Int32
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case viewerListPath:
			if !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/cloudfront/aws4_request") {
				t.Error("unsigned inventory")
			}
			polls.Add(1)
			switch state.Load() {
			case 1:
				io.WriteString(w, "<DistributionList><Quantity>0</Quantity><IsTruncated>false</IsTruncated></DistributionList>")
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				io.WriteString(w, inventory)
			}
		case "/_aws/cloudfront/EDGEX1/":
			if r.Header.Get("Authorization") != "" {
				t.Error("viewer received management credentials")
			}
			io.WriteString(w, "library")
		default:
			t.Error("unexpected request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer backend.Close()
	emulator := &localEmulator{host: backend.Listener.Addr().String(), key: "example", secret: "synthetic", transport: backend.Client().Transport.(*http.Transport)}
	r := &ServiceRoutes{emulator: emulator, viewers: true}
	stop := r.StartCloudFrontViewers(backend.TLS.Certificates[0])
	defer stop()
	wait := func(what string, test func() bool) {
		t.Helper()
		end := time.Now().Add(6 * time.Second)
		for time.Now().Before(end) {
			if test() {
				return
			}
			time.Sleep(40 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}
	wait("inventory while port occupied", func() bool { return polls.Load() >= 2 })
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: emulator.transport, Timeout: time.Second}
	serving := func() bool {
		resp, err := client.Get("https://" + addr + "/")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return err == nil && resp.StatusCode == 200 && string(b) == "library"
	}
	unbound := func() bool {
		l, err := net.Listen("tcp4", addr)
		if err != nil {
			return false
		}
		l.Close()
		return true
	}
	wait("retry after port is free", serving)
	state.Store(1)
	wait("removal", unbound)
	state.Store(0)
	wait("recovery", serving)
	state.Store(2)
	wait("fail closed", unbound)
}
