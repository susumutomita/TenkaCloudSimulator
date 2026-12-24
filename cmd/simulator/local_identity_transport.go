package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const localSSOHandlerTimeout = 6 * time.Second

var (
	errLocalSSOCloseListener = errors.New("could not close a local SSO listener")
	errLocalSSOCloseState    = errors.New("could not close local SSO state")
	errLocalSSORemoveState   = errors.New("could not remove private local SSO state")
)

// A write to a closed pipe on the standard output or error would end the process
// by a signal, before it removes its private files. Until the returned function
// runs, such a write returns an error instead.
func reportBrokenPipes() func() {
	broken := make(chan os.Signal, 1)
	signal.Notify(broken, syscall.SIGPIPE)
	return func() { signal.Stop(broken) }
}

// Cleanup errors are reported even if startup already failed, without
// disclosing temporary paths, transport internals or credentials.
func localSSOJoinCleanup(primary, actual, public error) error {
	if actual == nil {
		return primary
	}
	return errors.Join(primary, public)
}

type localSSOListener struct {
	net.Listener
	server        *http.Server
	done          chan error
	serveFinished bool
	mu            sync.Mutex
	closing       bool
	active        sync.WaitGroup
}

func (l *localSSOListener) origin() string { return "https://" + l.Addr().String() }
func (l *localSSOListener) serve(handler http.Handler, leaf tls.Certificate) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{leaf}}
	admit := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		if l.closing {
			l.mu.Unlock()
			http.Error(w, "Local SSO stopping.", http.StatusServiceUnavailable)
			return
		}
		l.active.Add(1)
		l.mu.Unlock()
		defer l.active.Done()
		ctx, cancel := context.WithTimeout(r.Context(), localSSOHandlerTimeout)
		defer cancel()
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
	l.server = &http.Server{Handler: admit, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 6 * time.Second,
		WriteTimeout: 8 * time.Second, IdleTimeout: 6 * time.Second, MaxHeaderBytes: 16 << 10, TLSConfig: cfg,
		ErrorLog: log.New(io.Discard, "", 0)}
	l.done = make(chan error, 1)
	go func() { l.done <- l.server.Serve(tls.NewListener(l.Listener, cfg)) }()
}
func (l *localSSOListener) close() error {
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
	var closeErr error
	if l.server != nil {
		closeErr = l.server.Close()
		if !l.serveFinished {
			<-l.done
			l.serveFinished = true
		}
		l.active.Wait()
		l.server = nil
	} else {
		closeErr = l.Listener.Close()
	}
	if errors.Is(closeErr, net.ErrClosed) {
		return nil
	}
	return closeErr
}

func localSSOEntropy() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func localSSOCertSerial() (*big.Int, error) {
	n, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if e != nil {
		return nil, e
	}
	return n.Add(n, big.NewInt(1)), nil
}

func localSSOTLS(n int, now time.Time) ([]byte, *x509.CertPool, []tls.Certificate, error) {
	return localSSOTLSFor(n, now, 15*time.Minute)
}

func localSSOTLSFor(n int, now time.Time, lifetime time.Duration) ([]byte, *x509.CertPool, []tls.Certificate, error) {
	makeKey := func() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }
	key, e := makeKey()
	if e != nil {
		return nil, nil, nil, e
	}
	serial, e := localSSOCertSerial()
	if e != nil {
		return nil, nil, nil, e
	}
	ca := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "TenkaCloudSimulator ephemeral local SSO"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(lifetime), IsCA: true, BasicConstraintsValid: true,
		MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, e := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if e != nil {
		return nil, nil, nil, e
	}
	ca, e = x509.ParseCertificate(caDER)
	if e != nil {
		return nil, nil, nil, e
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	leaves := make([]tls.Certificate, 0, n)
	for range n {
		leafKey, e := makeKey()
		if e != nil {
			return nil, nil, nil, e
		}
		serial, e := localSSOCertSerial()
		if e != nil {
			return nil, nil, nil, e
		}
		t := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "TenkaCloudSimulator loopback"},
			NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		der, e := x509.CreateCertificate(rand.Reader, t, ca, &leafKey.PublicKey, key)
		if e != nil {
			return nil, nil, nil, e
		}
		leaves = append(leaves, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: leafKey})
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), roots, leaves, nil
}

func browserPin(der []byte) (string, error) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(digest[:]), nil
}

func openLocalSAMLSetupPrivateDir(path string) (*os.Root, error) {
	const refusal = "local SAML setup requires an existing private directory"
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New(refusal)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errors.New(refusal)
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm()&0077 != 0 {
		_ = root.Close()
		return nil, errors.New(refusal)
	}
	return root, nil
}

func localSAMLSetupWorkspace(path string) (*runFiles, func() error, error) {
	parent, err := openLocalSAMLSetupPrivateDir(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	files, cleanup, err := newLocalSAMLWorkspace(parent, filepath.Base(path))
	if err == nil {
		files.dir = path
	}
	return files, cleanup, err
}

// Takes ownership of parent, including on failure.
func newLocalSAMLWorkspace(parent *os.Root, name string) (*runFiles, func() error, error) {
	if err := parent.Mkdir(name, 0700); err != nil {
		_ = parent.Close()
		return nil, nil, errors.New("local SAML setup fixture directory must be new and private")
	}
	info, err := parent.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		_ = parent.Close()
		return nil, nil, errors.New("could not confirm ownership of local SAML setup fixture directory")
	}
	remove := func() error {
		defer parent.Close()
		current, err := parent.Lstat(name)
		if err != nil || !os.SameFile(info, current) {
			return errLocalSSORemoveState
		}
		// Remove the directory only if it still owns the same path and is
		// empty; never discard files supplied by somebody else.
		return localSSOJoinCleanup(nil, parent.Remove(name), errLocalSSORemoveState)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, nil, errors.Join(errors.New("could not open local SAML setup fixture directory"), remove())
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm()&0077 != 0 {
		_ = root.Close()
		return nil, nil, errors.Join(errors.New("could not confirm ownership of local SAML setup fixture directory"), remove())
	}
	files := newRunFiles(root)
	return files, func() error {
		return errors.Join(files.remove(), localSSOJoinCleanup(nil, root.Close(), errLocalSSOCloseState), remove())
	}, nil
}

// runFiles are the files that this process wrote to its private directory. Only
// the contents decide which file is one of them. A name, a time and even the
// identity of a file can pass to another one. A regular file with the same name
// and the same contents counts, whoever put it there.
type runFiles struct {
	root    *os.Root
	written map[string]string
	dir     string // the absolute path of root, or empty
}

func newRunFiles(root *os.Root) *runFiles { return &runFiles{root: root, written: map[string]string{}} }

func (f *runFiles) write(name string, contents []byte) error {
	file, err := f.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("could not create local SAML setup fixture file")
	}
	return f.fill(name, file, contents)
}

// fill removes the file again after a failure. What it cannot remove at once
// stays for the end of the run.
func (f *runFiles) fill(name string, file io.WriteCloser, contents []byte) error {
	n, err := file.Write(contents)
	f.written[name] = string(contents[:n])
	if errors.Join(err, file.Close()) != nil {
		_ = f.drop(name)
		return errors.New("could not save local SAML setup fixture file")
	}
	return nil
}

func (f *runFiles) owns(name string) bool {
	contents, ok := f.written[name]
	info, err := f.root.Lstat(name)
	// The size keeps a large file of somebody else out of the memory.
	if !ok || err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(contents)) {
		return false
	}
	current, err := f.root.ReadFile(name)
	return err == nil && string(current) == contents
}

// drop removes one file of this process. It leaves anything else that is there
// under this name, and reports it.
func (f *runFiles) drop(name string) error {
	if _, err := f.root.Lstat(name); !errors.Is(err, os.ErrNotExist) && (!f.owns(name) || f.root.Remove(name) != nil) {
		return errors.New("could not remove " + name + " from the private directory")
	}
	delete(f.written, name)
	return nil
}

func (f *runFiles) remove() error {
	var result error
	for name := range f.written {
		result = errors.Join(result, f.drop(name))
	}
	return result
}
