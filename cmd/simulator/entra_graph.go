package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entragraph"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

func runEntraGraph(ctx context.Context, args []string, output io.Writer) error {
	if len(args) > 0 && (args[0] == "create-saml-application" || args[0] == "assign-saml-user" || args[0] == "rename-saml-application") {
		return runDirectoryOperation(ctx, args[0], args[1:], output)
	}
	if len(args) > 0 && args[0] == "register-application" {
		return runEntraGraphRegister(ctx, args[1:], output)
	}
	if len(args) == 1 && args[0] == "--help" {
		_, err := io.WriteString(output, "entra-graph serve --directory NEW_PRIVATE_PATH [--saml]\n"+directorySignInUsage+graphRegisterUsage+directoryUsage)
		return err
	}
	flags := flag.NewFlagSet("entra-graph serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	saml := flags.Bool("saml", false, "bind one SAML provider to a directory resource")
	applications := flags.Bool("saml-applications", false, "SAML sign-in for every enterprise application")
	var replies []entraidp.LocalReply
	flags.Func("local-reply", "local address of a public reply URL", func(value string) error {
		reply, err := entraidp.ParseLocalReply(value)
		replies = append(replies, reply)
		return err
	})
	dir := flags.String("directory", "", "new private directory")
	if len(args) == 0 || args[0] != "serve" || flags.Parse(args[1:]) != nil || flags.NArg() != 0 || !filepath.IsAbs(*dir) || filepath.Clean(*dir) != *dir ||
		*saml && *applications || len(replies) > 0 && !*applications ||
		// The startup record is JSON, which cannot hold every path.
		*applications && !utf8.ValidString(*dir) {
		return errors.New("use entra-graph --help for the disposable directory options")
	}
	var signIn *directorySignIn
	if *applications {
		signIn = &directorySignIn{replies: replies}
	}
	return serveEntraGraph(ctx, *dir, *saml, signIn, output)
}

// poolReply leads the assertions for the domains of user pools to the sign-in of
// the simulator, on whichever port it is.
const poolReply = "https://*.auth.us-east-1.amazoncognito.com=https://127.0.0.1/*"

// The optional directory has a separate trust root and operator from every
// other listener. No app, password or app permission is created on startup.
func serveEntraGraph(ctx context.Context, dir string, saml bool, signIn *directorySignIn, output io.Writer) (result error) {
	defer reportBrokenPipes()()
	parent := filepath.Dir(dir)
	owner, err := graphRegisterDirectory(parent)
	if err != nil {
		return errors.New("expected a private directory parent")
	}
	defer owner.Close()
	name := filepath.Base(dir)
	beside := !saml && signIn == nil && besideSimulator(owner)
	if beside {
		reply, err := entraidp.ParseLocalReply(poolReply)
		if err != nil {
			return err
		}
		signIn = &directorySignIn{replies: []entraidp.LocalReply{reply}}
	}
	if saml {
		for _, suffix := range []string{".saml", ".saml-principal", ".saml.sp.json"} {
			if _, err := owner.Lstat(name + suffix); !errors.Is(err, os.ErrNotExist) {
				return errors.New("SAML workspace and handoffs must be new")
			}
		}
	}
	if err := owner.Mkdir(name, 0700); err != nil {
		return errors.New("a new directory is required")
	}
	root, err := owner.OpenRoot(name)
	if err != nil {
		return err
	}
	info, err := root.Stat(".")
	if err != nil || info.Mode().Perm()&0077 != 0 {
		root.Close()
		return errors.New("invalid private workspace")
	}
	files := newRunFiles(root)
	defer func() {
		result = errors.Join(result, files.remove())
		// While the root is open, no other directory can get its identity.
		current, err := owner.Lstat(name)
		same := err == nil && os.SameFile(info, current)
		result = errors.Join(result, root.Close())
		if !same {
			result = errors.Join(result, errors.New("directory path changed"))
			return
		}
		result = errors.Join(result, owner.Remove(name))
	}()
	const lifetime = 8 * time.Hour
	started := time.Now()
	ca, _, certs, err := localSSOTLSFor(1, started, lifetime)
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer l.Close()
	addr := l.Addr().String()
	d, admin := entragraph.New()
	if beside {
		d.ConsentTo(func(application, permission string) {
			log.Printf("Local directory: %q did not register for %s, but uses it. A real tenant refuses this until an administrator consents.", application, permission)
		})
	}
	for _, entry := range []struct{ file, value string }{
		{"ca.pem", string(ca)}, {"tenant-id", d.TenantID + "\n"}, {"graph-id", d.GraphID + "\n"},
		{"admin-token", admin + "\n"}, {"endpoint", "https://" + addr + "\n"},
	} {
		if err := files.write(entry.file, []byte(entry.value)); err != nil {
			return errors.New("cannot write private directory settings")
		}
	}
	headers := 8192
	record := []byte("Local directory https://" + addr + "\n")
	if signIn != nil {
		line, err := signIn.start(files, dir, "https://"+addr, d, certs[0].Certificate[0], started.Add(lifetime))
		if err != nil {
			return err
		}
		defer signIn.tenant.Close()
		record = append(record, line...)
		// The query holds the SAML request. The cookies of all open forms and of
		// other local services come along.
		headers = 32 << 10
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if signIn != nil && signIn.tenant.Handles(r.URL.Path) {
			signIn.tenant.ServeHTTP(w, r)
			return
		}
		if r.Host != addr || r.TLS == nil || !strings.HasPrefix(r.RemoteAddr, "127.0.0.1:") || r.URL.IsAbs() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		for k := range r.Header {
			if k == "Forwarded" || k == "Cookie" || k == "Origin" || k == "Proxy-Authorization" || strings.HasPrefix(k, "X-Forwarded-") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		d.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: handler, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: headers, ErrorLog: log.New(io.Discard, "", 0)}
	ctx, cancel := context.WithTimeout(ctx, lifetime)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- server.Serve(tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: certs}))
	}()
	if _, err := output.Write(record); err != nil {
		_ = server.Close()
		<-done
		return errors.New("could not publish local directory address")
	}
	var idp chan error
	if saml {
		finished := make(chan error, 1)
		idp = finished
		go func() { finished <- serveDirectorySAML(ctx, owner, name, d, output) }()
	}
	// Drain both services before unlinking any run files. Neither may
	// continue on its own after the other fails.
	select {
	case result = <-done:
		done = nil
	case result = <-idp:
		idp = nil
	case <-ctx.Done():
	}
	cancel()
	result = errors.Join(result, server.Close())
	if done != nil {
		if cause := <-done; !errors.Is(cause, http.ErrServerClosed) {
			result = errors.Join(result, cause)
		}
	}
	if idp != nil {
		result = errors.Join(result, <-idp)
	}
	return result
}
