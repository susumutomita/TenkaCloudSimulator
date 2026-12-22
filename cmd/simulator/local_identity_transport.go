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
	"path/filepath"
	"sync"
	"time"
)

const localSSOHandlerTimeout = 6 * time.Second

var (
	errLocalSSOCloseListener = errors.New("could not close a local SSO listener")
	errLocalSSOCloseState    = errors.New("could not close local SSO state")
	errLocalSSORemoveState   = errors.New("could not remove private local SSO state")
)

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

func localSAMLSetupWorkspace(path string) (*os.Root, func() error, error) {
	parent, err := openLocalSAMLSetupPrivateDir(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	return newLocalSAMLWorkspace(parent, filepath.Base(path))
}

// Takes ownership of parent, including on failure.
func newLocalSAMLWorkspace(parent *os.Root, name string) (*os.Root, func() error, error) {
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
	return root, func() error {
		var result error
		for _, file := range []string{"login-code", "local-ca.pem"} {
			if err := root.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				result = errors.Join(result, errLocalSSORemoveState)
			}
		}
		return errors.Join(result, localSSOJoinCleanup(nil, root.Close(), errLocalSSOCloseState), remove())
	}, nil
}

func localSAMLSetupWrite(root *os.Root, name string, contents []byte) error {
	_, err := localSAMLSetupCreate(root, name, contents)
	return err
}

func localSAMLSetupCreate(root *os.Root, name string, contents []byte) (os.FileInfo, error) {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, errors.New("could not create local SAML setup fixture file")
	}
	return localSAMLSetupSave(root, name, f, contents)
}

// newFile is what localSAMLSetupSave needs of an *os.File.
type newFile interface {
	io.WriteCloser
	Stat() (os.FileInfo, error)
}

// localSAMLSetupSave fills a file that this process just created, and describes
// the result. A failure leaves no part of the contents behind.
func localSAMLSetupSave(root *os.Root, name string, f newFile, contents []byte) (os.FileInfo, error) {
	failed := errors.New("could not save local SAML setup fixture file")
	created, err := f.Stat()
	if err != nil {
		// Without this the file could not be told from another one later, so
		// it stays empty.
		_ = f.Close()
		return nil, failed
	}
	_, err = f.Write(contents)
	err = errors.Join(err, f.Close())
	saved, lookErr := root.Lstat(name)
	own := lookErr == nil && os.SameFile(created, saved)
	if err == nil && own {
		return saved, nil
	}
	if own {
		_ = root.Remove(name)
	}
	return nil, failed
}

// unchangedFile compares more than os.SameFile, because a system can give the
// identity of a deleted file to the next new one.
func unchangedFile(saved, current os.FileInfo) bool {
	return os.SameFile(saved, current) && saved.Size() == current.Size() && saved.ModTime().Equal(current.ModTime())
}

// runFiles are the files that this process created in its private directory.
type runFiles struct {
	root  *os.Root
	owned map[string]os.FileInfo
}

func newRunFiles(root *os.Root) *runFiles { return &runFiles{root, map[string]os.FileInfo{}} }

func (f *runFiles) write(name string, contents []byte) error {
	info, err := localSAMLSetupCreate(f.root, name, contents)
	if err == nil {
		f.owned[name] = info
	}
	return err
}

// remove leaves a file that somebody else changed or put in the place of one of
// them, and reports it.
func (f *runFiles) remove() error {
	var result error
	for name, info := range f.owned {
		current, err := f.root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !unchangedFile(info, current) || f.root.Remove(name) != nil {
			result = errors.Join(result, errors.New("could not remove "+name+" from the private directory"))
		}
	}
	return result
}
