package aws

import (
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ListDistributions is the only management operation performed by the
// viewer service. A stack output, alias or request cannot nominate a port.
const viewerListPath = "/2020-05-31/distribution"

var viewerID = regexp.MustCompile("^[A-Z0-9]{1,64}$")

type viewerList struct {
	XMLName   xml.Name `xml:"DistributionList"`
	Truncated bool     `xml:"IsTruncated"`
	Quantity  int
	Items     []struct {
		ID         string `xml:"Id"`
		DomainName string
		Enabled    bool
		Origins    []struct {
			S3     *struct{} `xml:"S3OriginConfig"`
			Custom *struct{} `xml:"CustomOriginConfig"`
		} `xml:"Origins>Items>Origin"`
	} `xml:"Items>DistributionSummary"`
}

// viewerBindings maps the address of each enabled distribution to its ID. The
// address is a domain name, as in AWS, if naming gives it one. Otherwise it is
// the loopback listener of the emulator, and only for static content.
func viewerBindings(data []byte, naming distributionNaming) (map[string]string, error) {
	var list viewerList
	if xml.Unmarshal(data, &list) != nil || list.Truncated || list.Quantity != len(list.Items) || list.Quantity > 64 {
		return nil, errors.New("incomplete or oversized CloudFront distribution list")
	}
	bindings := map[string]string{}
	for _, item := range list.Items {
		static := len(item.Origins) != 0
		for _, o := range item.Origins {
			static = static && o.S3 != nil && o.Custom == nil
		}
		if naming == nameAll || naming == nameDynamic && !static {
			if item.Enabled && viewerID.MatchString(item.ID) {
				bindings[distributionName(item.ID)] = item.ID
			}
			continue
		}
		host, port, err := net.SplitHostPort(item.DomainName)
		n, parseErr := strconv.ParseUint(port, 10, 16)
		if !item.Enabled || err != nil || host != "127.0.0.1" || parseErr != nil || n < 1024 || strconv.FormatUint(n, 10) != port || !viewerID.MatchString(item.ID) || !static {
			continue
		}
		if _, seen := bindings[item.DomainName]; seen {
			return nil, errors.New("duplicate CloudFront listener")
		}
		bindings[item.DomainName] = item.ID
	}
	return bindings, nil
}

func (e *localEmulator) viewerInventory(ctx context.Context, naming distributionNaming) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := e.invoke(ctx, "us-east-1", "cloudfront", http.MethodGet, viewerListPath, "", "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	const max = 2 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil || len(data) > max || resp.StatusCode != 200 {
		return nil, errors.New("CloudFront inventory unavailable")
	}
	return viewerBindings(data, naming)
}

// StartCloudFrontViewers mirrors the emulator's loopback ports when its
// distribution listeners live in a different network namespace. No wildcard
// route enables this. Each TLS listener serves just one distribution.
// Distributions with a domain name need no port of their own.
func (r *ServiceRoutes) StartCloudFrontViewers(cert tls.Certificate) func() {
	if r == nil || !r.viewers || r.naming() == nameAll {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		type serving struct {
			id     string
			server *http.Server
		}
		live := map[string]serving{}
		defer func() {
			for _, s := range live {
				_ = s.server.Close()
			}
		}()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		unavailable := false
		for {
			next, err := r.emulator.viewerInventory(ctx, nameNone)
			if ctx.Err() != nil {
				return
			}
			if err != nil && !unavailable {
				log.Print("CloudFront inventory unavailable, closing local viewers")
			}
			unavailable = err != nil
			for addr, s := range live {
				if next[addr] != s.id {
					_ = s.server.Close()
					delete(live, addr)
				}
			}
			for addr, id := range next {
				if _, ok := live[addr]; ok {
					continue
				}
				l, err := net.Listen("tcp4", addr)
				if err != nil {
					continue
				}
				srv := &http.Server{Handler: r.emulator.viewer(addr, id), ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0)}
				live[addr] = serving{id, srv}
				listener := tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}})
				go func() { _ = srv.Serve(listener) }()
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	return func() { cancel(); <-done }
}

// The public viewer does not share the signed SDK handler. All reads use the
// backend's distribution data plane and the backend enforces origin access.
func (e *localEmulator) viewer(addr, id string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := r.URL
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(405)
			return
		}
		if r.Host != addr || r.ContentLength != 0 || u.IsAbs() || u.Host != "" || u.Opaque != "" || u.RawPath != "" || len(r.RequestURI) > 8192 || !strings.HasPrefix(u.Path, "/") || strings.ContainsAny(u.Path, "\\%\x00\r\n") || strings.TrimSuffix(u.Path, "/") != strings.TrimSuffix(path.Clean(u.Path), "/") || r.Header.Get("Authorization") != "" || r.Header.Get("X-Amz-Target") != "" {
			http.Error(w, "Invalid viewer request", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		upstream := url.URL{Scheme: "https", Host: e.host, Path: "/_aws/cloudfront/" + id + u.Path, RawQuery: u.RawQuery}
		req, err := http.NewRequestWithContext(ctx, r.Method, upstream.String(), nil)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		for _, k := range []string{"Accept", "Accept-Encoding", "If-None-Match", "If-Modified-Since", "Range"} {
			if v := r.Header.Values(k); len(v) > 0 {
				req.Header[k] = v
			}
		}
		resp, err := e.transport.RoundTrip(req)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != 304 || resp.ContentLength > routeObjectLimit {
			w.WriteHeader(502)
			return
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, routeObjectLimit+1))
		if err != nil || len(data) > routeObjectLimit {
			w.WriteHeader(502)
			return
		}
		for _, k := range []string{"Content-Type", "Content-Encoding", "Content-Length", "Content-Range", "Content-Security-Policy", "Content-Disposition", "Cache-Control", "ETag", "Last-Modified", "Vary", "Referrer-Policy", "Permissions-Policy", "X-Content-Type-Options", "X-Frame-Options", "Cross-Origin-Opener-Policy", "Cross-Origin-Resource-Policy", "Cross-Origin-Embedder-Policy"} {
			for _, v := range resp.Header.Values(k) {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})
}
