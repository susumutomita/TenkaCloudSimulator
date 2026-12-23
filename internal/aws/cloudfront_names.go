package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// The AWS Emulator gives a distribution an address of its own machine with a
// port. In AWS, a distribution has a domain name, and the Host header of its
// viewers has no port. With AWS::CloudFront::Distribution, Tenka gives each
// distribution of the emulator such a name and serves it there.

// distributionZone ends the domain name of every distribution.
const distributionZone = "cloudfront.net"

// BrowserZones are the domains whose names can belong to a local resource.
var BrowserZones = []string{"execute-api." + browserRegion + ".amazonaws.com", "auth." + browserRegion + ".amazoncognito.com", distributionZone}

func (r *ServiceRoutes) namesDistributions() bool {
	return r != nil && r.provisioner.provisions("AWS::CloudFront::Distribution")
}

func distributionName(id string) string { return strings.ToLower(id) + "." + distributionZone }

// distributionDomain answers for the resource that a template asks for the
// domain name of a distribution. It changes nothing.
func distributionDomain(request customRequest) (string, map[string]any, error) {
	if request.RequestType == "Delete" {
		return request.PhysicalResourceId, nil, nil
	}
	var wanted struct{ DistributionId string }
	if json.Unmarshal(request.ResourceProperties, &wanted) != nil || !viewerID.MatchString(wanted.DistributionId) {
		return "", nil, provision.NewFault("GetDistribution", "DistributionId", "invalid distribution ID")
	}
	name := distributionName(wanted.DistributionId)
	return name, map[string]any{"DomainName": name}, nil
}

// nameDistributions puts the domain name of each distribution into an answer of
// the CloudFront API.
func nameDistributions(answer []byte) []byte {
	type element struct {
		name     string
		text     strings.Builder
		from, to int64
		id       string
		address  *element
	}
	type edit struct {
		from, to int64
		name     string
	}
	var open []*element
	var edits []edit
	decoder := xml.NewDecoder(bytes.NewReader(answer))
	for {
		token, err := decoder.Token()
		if err != nil {
			break // An answer that is not XML has no edits.
		}
		switch token := token.(type) {
		case xml.StartElement:
			open = append(open, &element{name: token.Name.Local, from: decoder.InputOffset()})
		case xml.CharData:
			if len(open) != 0 {
				last := open[len(open)-1]
				last.text.Write(token)
				last.to = decoder.InputOffset()
			}
		case xml.EndElement:
			last := open[len(open)-1]
			open = open[:len(open)-1]
			switch {
			case last.name == "Distribution" || last.name == "DistributionSummary":
				if last.address != nil && viewerID.MatchString(last.id) {
					edits = append(edits, edit{last.address.from, last.address.to, distributionName(last.id)})
				}
			case len(open) != 0 && last.name == "Id":
				open[len(open)-1].id = last.text.String()
			case len(open) != 0 && last.name == "DomainName":
				if address, err := netip.ParseAddrPort(last.text.String()); err == nil && address.Addr().IsLoopback() {
					open[len(open)-1].address = last
				}
			}
		}
	}
	var named []byte
	done := int64(0)
	for _, one := range edits {
		named = append(append(named, answer[done:one.from]...), one.name...)
		done = one.to
	}
	return append(named, answer[done:]...)
}

// site serves a distribution under its domain name. The AWS Emulator applies
// its behaviors, functions and origin access. No credentials of Tenka go there.
func (e *localEmulator) site(id string) http.Handler {
	const root = "/_aws/cloudfront/"
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.URL.RawQuery = "https", e.host, r.In.URL.RawQuery
			r.Out.URL.Path = root + id + r.In.URL.Path
			if r.In.URL.RawPath != "" {
				r.Out.URL.RawPath = root + id + r.In.URL.RawPath
			}
			for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if values := r.In.Header.Values(name); len(values) != 0 {
					r.Out.Header[name] = values // The viewer sent it, and the distribution decides.
				}
			}
			if sites := fetchSites(r.In); len(sites) != 0 {
				r.Out.Header["Sec-Fetch-Site"] = sites
			}
		},
		Transport: e.transport, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The path must stay below the distribution.
		if r.URL.IsAbs() || !strings.HasPrefix(r.URL.Path, "/") || dotSegment(strings.ReplaceAll(r.URL.Path, `\`, "/")) {
			http.Error(w, "Invalid viewer request", http.StatusBadRequest)
			return
		}
		// An origin can stream for longer than a call of an API lasts.
		control := http.NewResponseController(w)
		_, _ = control.SetReadDeadline(time.Time{}), control.SetWriteDeadline(time.Time{})
		proxy.ServeHTTP(w, r)
	})
}

// fetchSites returns the values of Sec-Fetch-Site for the AWS Emulator. It
// refuses a viewer that comes from another site, and one that states only its
// Origin. CloudFront refuses neither. The emulator reads the first value only,
// and the origin gets all of them, so it can still refuse another site.
func fetchSites(viewer *http.Request) []string {
	sites, origins := viewer.Header.Values("Sec-Fetch-Site"), viewer.Header.Values("Origin")
	switch {
	case len(sites) == 0 && len(origins) == 0, len(sites) != 0 && (sites[0] == "same-origin" || sites[0] == "none"):
		return sites
	case len(sites) != 0:
		return append([]string{"none"}, sites...)
	case len(origins) == 1 && origins[0] == "https://"+viewer.Host:
		return []string{"same-origin"}
	}
	return []string{"none", "cross-site"}
}

// siteNames keeps the distributions that a build can call.
type siteNames struct {
	present atomic.Pointer[map[string]string]
}

// follow reads the distributions until ctx ends. A build can create one and
// call it. resolve learns every new name.
func (s *siteNames) follow(ctx context.Context, emulator *localEmulator, resolve func([]string)) {
	known := map[string]bool{}
	for {
		if present, err := emulator.viewerInventory(ctx, true); err == nil {
			s.present.Store(&present)
			names := slices.DeleteFunc(slices.Sorted(maps.Keys(present)), func(name string) bool { return known[name] })
			for _, name := range names {
				known[name] = true
			}
			if len(names) != 0 {
				resolve(names)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// or serves the distributions, and every other name with next.
func (s *siteNames) or(emulator *localEmulator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if present := s.present.Load(); present != nil && (*present)[r.Host] != "" {
			emulator.site((*present)[r.Host]).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
