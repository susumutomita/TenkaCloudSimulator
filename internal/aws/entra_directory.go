package aws

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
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
type entraDirectory struct {
	path   string
	inside bool // The directory is any one in path.
}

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
	r.leadToEntra(entraDirectory{path: directory}, functions)
	return nil
}

// UseNeighbours connects the local Entra processes whose private directories
// are in the same directory as the simulator's own, whenever they start:
// entra-graph as in UseEntraDirectory, and the metadata of every entra-saml.
func (r *ServiceRoutes) UseNeighbours(directory string) {
	r.leadToEntra(entraDirectory{directory, true}, r.provisioner.provisions("AWS::Lambda::Function"))
}

func (r *ServiceRoutes) leadToEntra(entra entraDirectory, functions bool) {
	r.entra = entra
	if !functions {
		return
	}
	if r.provisioner.hosts == nil {
		r.provisioner.hosts = map[string]functionHost{}
	}
	for _, name := range entraHosts {
		if _, named := r.provisioner.hosts[name]; !named {
			r.provisioner.hosts[name] = functionHost{name, r.entra}
		}
	}
}

// find returns the directory of the program that runs now.
func (d entraDirectory) find() (string, error) {
	if !d.inside {
		return d.path, nil
	}
	found := neighbours(d.path, "graph-id")
	switch len(found) {
	case 0:
		return "", errNoEntra
	case 1:
		return found[0], nil
	}
	return "", errors.New("more than one local Entra directory is running, so --entra-directory must name one")
}

// neighbours returns the directories in parent that have a regular file with
// this name.
func neighbours(parent, file string) (found []string) {
	entries, _ := os.ReadDir(parent)
	for _, entry := range entries {
		path := filepath.Join(parent, entry.Name())
		if info, err := os.Lstat(filepath.Join(path, file)); entry.IsDir() && err == nil && info.Mode().IsRegular() {
			found = append(found, path)
		}
	}
	return found
}

// authorities returns the CA files that certify the federation metadata.
func (d entraDirectory) authorities() (files []string) {
	switch {
	case d.inside:
		for _, directory := range neighbours(d.path, "graph-id") {
			files = append(files, filepath.Join(directory, "ca.pem"))
		}
		for _, directory := range neighbours(d.path, "local-ca.pem") {
			files = append(files, filepath.Join(directory, "local-ca.pem"))
		}
	case d.path != "":
		files = []string{filepath.Join(d.path, "ca.pem")}
	}
	return files
}

// EntraSignIn is what a browser needs to open the sign-in pages of the local
// Entra programs. It is empty while no such program runs.
type EntraSignIn struct {
	Pins string // of the public keys of their listeners, with commas
	CA   string // PEM, of the directory
}

// BrowserPinFile has the pin of an entra-saml program.
const BrowserPinFile = "browser-pin"

// EntraSignIn describes the programs that run now.
func (r *ServiceRoutes) EntraSignIn() (signIn EntraSignIn) {
	if r.entra.path == "" {
		return signIn
	}
	var pins []string
	if pin, ca, ok := r.entra.signIn(); ok {
		pins, signIn.CA = append(pins, pin), ca
	}
	if r.entra.inside {
		for _, directory := range neighbours(r.entra.path, BrowserPinFile) {
			text, err := r.entra.read(filepath.Join(directory, BrowserPinFile))
			if pin, ok := listedPin(strings.TrimSpace(string(text))); err == nil && ok {
				pins = append(pins, pin)
			}
		}
	}
	signIn.Pins = strings.Join(pins, ",")
	return signIn
}

// signIn returns the pin and the CA of the directory, if it signs users in.
func (d entraDirectory) signIn() (pin, authority string, ok bool) {
	directory, err := d.find()
	if err != nil {
		return "", "", false
	}
	record, err := d.read(filepath.Join(directory, "saml.json"))
	if err != nil {
		return "", "", false
	}
	ca, err := d.read(filepath.Join(directory, "ca.pem"))
	var public struct {
		TLSPin string `json:"tlsPin"`
	}
	if err != nil || json.Unmarshal(record, &public) != nil || !x509.NewCertPool().AppendCertsFromPEM(ca) {
		return "", "", false
	}
	pin, ok = listedPin(public.TLSPin)
	return pin, string(ca), ok
}

// listedPin checks a pin, because it becomes a part of a list in a browser's
// command line.
func listedPin(text string) (string, bool) {
	pin, err := base64.StdEncoding.Strict().DecodeString(text)
	return base64.StdEncoding.EncodeToString(pin), err == nil && len(pin) == sha256.Size
}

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

var errEntraAddress = errors.New("the local Entra directory has no address on 127.0.0.1 or no CA")

// address returns the host and port of the program that runs now.
func (d entraDirectory) address() (string, error) {
	directory, err := d.find()
	if err != nil {
		return "", err
	}
	endpoint, err := d.read(filepath.Join(directory, "endpoint"))
	if err != nil {
		return "", err
	}
	address := egressLoopback.FindStringSubmatch(strings.TrimSpace(string(endpoint)))
	if address == nil {
		return "", errEntraAddress
	}
	return address[1], nil
}

// RoundTrip sends a request for one of entraHosts to the local Entra.
func (d entraDirectory) RoundTrip(request *http.Request) (*http.Response, error) {
	address, err := d.address()
	if err != nil {
		return nil, err
	}
	directory, err := d.find()
	if err != nil {
		return nil, err
	}
	pem, err := d.read(filepath.Join(directory, "ca.pem"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errEntraAddress
	}
	local := request.Clone(request.Context())
	local.URL.Host, local.Host = address, ""
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DisableCompression: true, DisableKeepAlives: true,
		TLSHandshakeTimeout: 10 * time.Second, MaxResponseHeaderBytes: 64 << 10}
	return transport.RoundTrip(local)
}

// CloseIdleConnections has nothing to do: a request keeps no connection.
func (d entraDirectory) CloseIdleConnections() {}
