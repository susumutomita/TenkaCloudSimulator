package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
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

	"github.com/susumutomita/TenkaCloudSimulator/internal/githubapp"
)

const githubAppUsage = "github-app serve --config ABSOLUTE_PUBLIC_CONFIG --directory NEW_PRIVATE_PATH\n"

// The synthetic App serves a separate team-local HTTPS origin. Only the
// public CA leaves this process. There is no direct GitHub fallback.
func runGitHubApp(ctx context.Context, args []string, output io.Writer) (result error) {
	if len(args) == 1 && args[0] == "--help" {
		_, err := io.WriteString(output, githubAppUsage)
		return err
	}
	flags := flag.NewFlagSet("github-app serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	config := flags.String("config", "", "public app and fixture definition")
	dir := flags.String("directory", "", "new run directory")
	if len(args) == 0 || args[0] != "serve" || flags.Parse(args[1:]) != nil || flags.NArg() != 0 ||
		!filepath.IsAbs(*config) || !filepath.IsAbs(*dir) || filepath.Clean(*dir) != *dir || !utf8.ValidString(*dir) {
		return errors.New("use github-app --help for options")
	}
	file, err := os.Lstat(*config)
	if err != nil || !file.Mode().IsRegular() || file.Size() > 64<<10 {
		return errors.New("expected a regular GitHub App configuration of at most 64 KiB")
	}
	f, err := os.Open(*config)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if e := errors.Join(err, f.Close()); e != nil {
		return e
	}
	setup, cancel := context.WithTimeout(ctx, 30*time.Second)
	app, err := githubapp.New(setup, data)
	cancel()
	if err != nil {
		return err
	}

	parent, err := graphRegisterDirectory(filepath.Dir(*dir))
	if err != nil {
		return errors.New("github-app needs a private directory parent")
	}
	files, remove, err := newLocalSAMLWorkspace(parent, filepath.Base(*dir))
	if err != nil {
		return errors.New("cannot create new private GitHub App directory")
	}
	defer func() { result = errors.Join(result, remove()) }()
	const lifetime = 8 * time.Hour
	ca, _, certificates, err := localSSOTLSFor(1, time.Now(), lifetime)
	if err != nil {
		return err
	}
	if err := files.write("ca.pem", ca); err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	addr := listener.Addr().String()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr || r.TLS == nil || !strings.HasPrefix(r.RemoteAddr, "127.0.0.1:") || r.URL.IsAbs() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		for name := range r.Header {
			if name == "Cookie" || name == "Origin" || name == "Proxy-Authorization" || name == "Forwarded" || strings.HasPrefix(name, "X-Forwarded-") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
		}
		app.ServeHTTP(w, r)
	})
	ctx, stop := context.WithTimeout(ctx, lifetime)
	defer stop()
	server := &http.Server{Handler: handler, ReadTimeout: 15 * time.Second, WriteTimeout: 60 * time.Second,
		IdleTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan error, 1)
	defer reportBrokenPipes()()
	go func() {
		done <- server.Serve(tls.NewListener(listener, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: certificates}))
	}()
	record := map[string]string{"endpoint": "https://" + addr, "ca": filepath.Join(*dir, "ca.pem")}
	if result = json.NewEncoder(output).Encode(record); result == nil {
		select {
		case result = <-done:
			return errors.Join(result, server.Close())
		case <-ctx.Done():
		}
	}
	result = errors.Join(result, server.Close())
	if err := <-done; !errors.Is(err, http.ErrServerClosed) {
		result = errors.Join(result, err)
	}
	return result
}
