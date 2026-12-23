package aws

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// entraHosts are the public addresses of Microsoft Entra ID that programs have
// built in.
var entraHosts = []string{"graph.microsoft.com", "login.microsoftonline.com"}

// entraDirectory is the directory of a local Entra (entra-graph serve). It
// exists while that program runs, and each run has another port and another CA.
// Every request therefore reads both. Without the program a request fails: it
// never goes to Microsoft.
type entraDirectory string

// UseEntraDirectory sends the requests of functions and builds for Microsoft
// Entra ID to the local Entra in directory. A host that the operator named for
// functions stays as it is. Call it after SelectFunctionHosts.
func (r *ServiceRoutes) UseEntraDirectory(directory string, builds bool) error {
	if !filepath.IsAbs(directory) {
		return errors.New("--entra-directory must be an absolute path")
	}
	if r == nil {
		return errors.New("--entra-directory requires --aws-emulator-dir")
	}
	functions := r.provisioner.provisions("AWS::Lambda::Function")
	if !functions && !builds {
		return errors.New("--entra-directory requires container builds or a policy that lets tenka provision AWS::Lambda::Function")
	}
	r.entra = entraDirectory(directory)
	if r.federation {
		r.metadataCAs = append(r.metadataCAs, r.entra.certificate())
	}
	if !functions {
		return nil
	}
	if r.provisioner.hosts == nil {
		r.provisioner.hosts = map[string]functionHost{}
	}
	for _, name := range entraHosts {
		if _, named := r.provisioner.hosts[name]; !named {
			r.provisioner.hosts[name] = functionHost{name, r.entra}
		}
	}
	return nil
}

func (d entraDirectory) certificate() string { return filepath.Join(string(d), "ca.pem") }

var errNoEntra = errors.New("the local Entra directory is not running")

func (d entraDirectory) read(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|openWithoutWaiting, 0)
	if err != nil {
		return nil, errNoEntra
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errNoEntra
	}
	return io.ReadAll(io.LimitReader(file, 64<<10))
}

// RoundTrip sends a request for one of entraHosts to the local Entra.
func (d entraDirectory) RoundTrip(request *http.Request) (*http.Response, error) {
	endpoint, err := d.read(filepath.Join(string(d), "endpoint"))
	if err != nil {
		return nil, err
	}
	pem, err := d.read(d.certificate())
	if err != nil {
		return nil, err
	}
	address := egressLoopback.FindStringSubmatch(strings.TrimSpace(string(endpoint)))
	roots := x509.NewCertPool()
	if address == nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("the local Entra directory has no address on 127.0.0.1 or no CA")
	}
	local := request.Clone(request.Context())
	local.URL.Host, local.Host = address[1], ""
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DisableCompression: true, DisableKeepAlives: true,
		TLSHandshakeTimeout: 10 * time.Second, MaxResponseHeaderBytes: 64 << 10}
	return transport.RoundTrip(local)
}

// CloseIdleConnections has nothing to do: a request keeps no connection.
func (d entraDirectory) CloseIdleConnections() {}
