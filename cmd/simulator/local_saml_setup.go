package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/server"
)

const (
	localSAMLSetupCommand    = "local-saml-setup"
	localSAMLSetupClientName = "Local managed SAML application"
)

var (
	localSAMLSetupCallback = regexp.MustCompile(`^https://127\.0\.0\.1:[1-9][0-9]{0,4}/[A-Za-z0-9._~/-]+$`)
	localSAMLSetupLoopback = netip.MustParseAddr("127.0.0.1")
)

type localSAMLSetupOptions struct {
	tokenFile       string
	fixtureDir      string
	callback        string
	logoutURL       string
	interactive     bool
	parallelSignIns bool
	provider        string
	register        bool
	scopes          []string
	preToken        bool
	parameterStore  bool
}

func parseLocalSAMLSetup(args []string, output io.Writer) (localSAMLSetupOptions, error) {
	var cfg localSAMLSetupOptions
	flags := flag.NewFlagSet(localSAMLSetupCommand, flag.ContinueOnError)
	// Operator/config paths and unexpected argument values are never echoed.
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.tokenFile, "token-file", "", "existing private management token file")
	flags.StringVar(&cfg.fixtureDir, "fixture-dir", "", "new private directory under an existing private parent")
	flags.StringVar(&cfg.callback, "callback-url", "", "exact existing local HTTPS application callback")
	flags.BoolVar(&cfg.interactive, "interactive", false, "rotate the one-time code for each fresh sign-in in an eight-hour local development run")
	flags.BoolVar(&cfg.parallelSignIns, "parallel-sign-ins", false, "allow up to eight independent interactive sign-ins with signed logout")
	flags.StringVar(&cfg.provider, "provider-name", "Entra", "registered name for this local Entra provider")
	var scopes string
	flags.BoolVar(&cfg.register, "register-provider", false, "attach this run's Entra metadata to the app client before readiness")
	flags.StringVar(&scopes, "client-scopes", "openid email", "space-delimited scopes for the registered client")
	flags.BoolVar(&cfg.parameterStore, "parameter-store", false, "enable signed GetParameter and PutParameter in this disposable management endpoint")
	flags.BoolVar(&cfg.preToken, "pre-token-generation", false, "invoke a V1 ID token trigger over inherited private socket 3")
	flags.StringVar(&cfg.logoutURL, "logout-url", "", "optional exact local HTTPS sign-out return on the same app")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(output, "Usage: tenkacloud-simulator local-saml-setup --token-file ABSOLUTE_FILE --fixture-dir NEW_ABSOLUTE_DIRECTORY --callback-url https://127.0.0.1:PORT/PATH [--logout-url https://127.0.0.1:PORT/PATH [--interactive [--parallel-sign-ins]]]")
			fmt.Fprintln(output, "--register-provider registers this run's provider and verifies its client before readiness. Optional --client-scopes requires openid and email.")
			fmt.Fprintln(output, "--parameter-store also exposes signed GetParameter and PutParameter for this run.")
			fmt.Fprintln(output, "--provider-name selects the Entra registration name. --pre-token-generation requires a private socket on descriptor 3.")
			fmt.Fprintln(output, "Interactive forms link to read-only Entra SAML settings. --parallel-sign-ins allows a fresh sign-in before the last session expires.")
			fmt.Fprintln(output, "--interactive requires signed logout. Open a fresh sign-in form before reading the private login-code file. Stop with Ctrl+C (eight-hour limit).")
			fmt.Fprintln(output, "Use local-ca.pem and login-code inside your selected fixture directory. The run's files are removed when it stops.")
			return cfg, err
		}
		return cfg, errors.New("invalid local SAML setup arguments")
	}
	for _, path := range []string{cfg.tokenFile, cfg.fixtureDir} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) == path {
			return cfg, errors.New("local SAML setup requires explicit absolute token and fixture paths")
		}
	}
	if !cognitoidp.ValidLocalEntraProviderName(cfg.provider) || flags.NArg() != 0 || cfg.tokenFile == cfg.fixtureDir {
		return cfg, errors.New("invalid local SAML setup arguments")
	}
	if len(cfg.callback) > 384 || !localSAMLSetupCallback.MatchString(cfg.callback) {
		return cfg, errors.New("local SAML setup requires an exact numeric-loopback HTTPS callback")
	}
	callback, err := url.Parse(cfg.callback)
	if err != nil || callback.String() != cfg.callback || !validLocalSSOPort(callback.Port()) {
		return cfg, errors.New("local SAML setup requires an exact numeric-loopback HTTPS callback")
	}
	for _, segment := range strings.Split(callback.Path[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return cfg, errors.New("local SAML setup callback path is not canonical")
		}
	}
	providedScopes := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "client-scopes" {
			providedScopes = true
		}
	})
	if cfg.register {
		cfg.scopes = strings.Split(scopes, " ")
		if !cognitoidp.ValidLocalEntraScopes(cfg.scopes) {
			return cfg, errors.New("invalid local SAML client scopes")
		}
	} else if providedScopes {
		return cfg, errors.New("custom client scopes require provider registration")
	}
	if cfg.parallelSignIns && !cfg.interactive {
		return cfg, errors.New("parallel sign-ins require interactive setup")
	}
	if cfg.interactive && cfg.logoutURL == "" {
		return cfg, errors.New("interactive local SAML setup requires an exact sign-out URL")
	}
	// An explicit root on the validated callback origin is also a canonical
	// logout target. Keep the callback's nonempty path requirement intact.
	if cfg.logoutURL != "" && cfg.logoutURL != "https://"+callback.Host+"/" {
		logout, err := url.Parse(cfg.logoutURL)
		if err != nil || len(cfg.logoutURL) > 384 || !localSAMLSetupCallback.MatchString(cfg.logoutURL) ||
			logout.String() != cfg.logoutURL || logout.Host != callback.Host || logout.Path == callback.Path {
			return cfg, errors.New("local SAML setup requires an exact distinct sign-out URL on the callback origin")
		}
		for _, segment := range strings.Split(logout.Path[1:], "/") {
			if segment == "" || segment == "." || segment == ".." {
				return cfg, errors.New("local SAML setup sign-out path is not canonical")
			}
		}
	}
	return cfg, nil
}

// Use an open, checked private parent and only single-component relative
// operations for caller-selected files. Never create or replace a token file.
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

func readLocalSAMLSetupToken(path string) (string, error) {
	const refusal = "local SAML setup requires an existing private management token file"
	parent, err := openLocalSAMLSetupPrivateDir(filepath.Dir(path))
	if err != nil {
		return "", errors.New(refusal)
	}
	defer parent.Close()
	name := filepath.Base(path)
	info, err := parent.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 512 {
		return "", errors.New(refusal)
	}
	file, err := parent.Open(name)
	if err != nil {
		return "", errors.New(refusal)
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm()&0077 != 0 {
		return "", errors.New(refusal)
	}
	data, err := io.ReadAll(io.LimitReader(file, 513))
	if err != nil || len(data) > 512 {
		return "", errors.New(refusal)
	}
	// NewAccess performs the same authoritative token validation as main.
	return strings.TrimSpace(string(data)), nil
}

func localSAMLSetupWorkspace(path string) (*os.Root, func() error, error) {
	parent, err := openLocalSAMLSetupPrivateDir(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	name := filepath.Base(path)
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
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("could not create local SAML setup fixture file")
	}
	_, writeErr := f.Write(contents)
	if errors.Join(writeErr, f.Close()) != nil {
		return errors.New("could not save local SAML setup fixture file")
	}
	return nil
}

func localSAMLSetupHost(l net.Listener) (string, error) {
	address, ok := l.Addr().(*net.TCPAddr)
	if !ok || address.IP == nil || address.Zone != "" || address.IP.String() != localSAMLSetupLoopback.String() ||
		address.Port <= 0 || address.Port > 65535 {
		return "", errors.New("local SAML setup requires distinct exact IPv4 loopback listeners")
	}
	return address.String(), nil
}

// This is the existing native Cognito management path, not a browser or
// bearer-token login. NewAccess and the provider, not this presentation
// guard, verify the actual signature and authorize the selected action.
func localSAMLSetupManagement(host string, next http.Handler) http.Handler {
	return localSAMLManagementServices(host, next, false)
}

func localSAMLManagementServices(host string, next http.Handler, parameters bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || peer.Addr() != localSAMLSetupLoopback || peer.Port() == 0 || r.Host != host ||
			r.TLS == nil || r.Method != http.MethodPost || r.URL.Path != "/" || r.URL.IsAbs() ||
			r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.NotFound(w, r)
			return
		}
		for field := range r.Header {
			name := strings.ToLower(field)
			if name == "origin" || name == "cookie" || name == "forwarded" || name == "x-simulator-token" ||
				strings.HasPrefix(name, "x-forwarded-") || strings.HasPrefix(name, "sec-fetch-") {
				http.Error(w, "Direct signed management required", http.StatusForbidden)
				return
			}
		}
		authorization := r.Header.Values("Authorization")
		target := r.Header.Values("X-Amz-Target")
		if len(authorization) != 1 || !strings.HasPrefix(authorization[0], "AWS4-HMAC-SHA256 ") || len(target) != 1 {
			http.Error(w, "Direct signed management required", http.StatusForbidden)
			return
		}
		if parameters && (target[0] == "AmazonSSM.GetParameter" || target[0] == "AmazonSSM.PutParameter") {
			next.ServeHTTP(w, r)
			return
		}
		op, native := strings.CutPrefix(target[0], cognitoidp.TargetPrefix)
		if !native {
			http.NotFound(w, r)
			return
		}
		switch op {
		case "CreateUserPool", "DescribeUserPool", "ListUserPools", "DeleteUserPool",
			"CreateUserPoolClient", "DescribeUserPoolClient", "UpdateUserPoolClient",
			"CreateIdentityProvider", "DescribeIdentityProvider", "UpdateIdentityProvider":
			next.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
}

type localSAMLSetupNative func(context.Context, string, any, any) error

type localSAMLSetupClient struct {
	ID         string   `json:"ClientId"`
	Pool       string   `json:"UserPoolId"`
	Name       string   `json:"ClientName"`
	Providers  []string `json:"SupportedIdentityProviders"`
	Callbacks  []string `json:"CallbackURLs"`
	LogoutURLs []string `json:"LogoutURLs,omitempty"`
	Flows      []string `json:"AllowedOAuthFlows"`
	Scopes     []string `json:"AllowedOAuthScopes"`
	OAuth      bool     `json:"AllowedOAuthFlowsUserPoolClient"`
}

// Both manual setup and automatic registration begin with a dormant client.
func localSAMLSetupBootstrap(ctx context.Context, native localSAMLSetupNative, callback string, scopes []string, logoutURLs ...string) (string, string, error) {
	var pool struct{ UserPool struct{ ID string } }
	if err := native(ctx, "CreateUserPool", map[string]any{"PoolName": "Local SAML setup"}, &pool); err != nil {
		return "", "", errors.New("could not create the local SAML setup pool")
	}
	id := pool.UserPool.ID
	if !localSSOPoolID.MatchString(id) || len(id) > 96 {
		return "", "", errors.New("invalid local SAML setup pool")
	}
	if scopes == nil {
		scopes = []string{"openid", "email"}
	}
	var created, stored struct{ UserPoolClient localSAMLSetupClient }
	input := map[string]any{
		"UserPoolId": id, "ClientName": localSAMLSetupClientName, "GenerateSecret": false, "CallbackURLs": []string{callback},
		"AllowedOAuthFlowsUserPoolClient": true, "AllowedOAuthFlows": []string{"code"}, "AllowedOAuthScopes": scopes,
		"SupportedIdentityProviders": []string{},
	}
	if len(logoutURLs) != 0 {
		input["LogoutURLs"] = slices.Clone(logoutURLs)
	}
	if err := native(ctx, "CreateUserPoolClient", input, &created); err != nil {
		return "", "", errors.New("dormant native app client could not be created; this build may not support managed SAML setup")
	}
	valid := func(c localSAMLSetupClient) bool {
		return localSSOClientID.MatchString(c.ID) && c.Pool == id && c.Name == localSAMLSetupClientName && c.OAuth &&
			c.Providers != nil && len(c.Providers) == 0 && slices.Equal(c.Callbacks, []string{callback}) &&
			slices.Equal(c.Flows, []string{"code"}) && slices.Equal(c.Scopes, scopes) && slices.Equal(c.LogoutURLs, logoutURLs)
	}
	client := created.UserPoolClient.ID
	if !valid(created.UserPoolClient) {
		return "", "", errors.New("native app client creation did not confirm dormant configuration")
	}
	if err := native(ctx, "DescribeUserPoolClient", map[string]any{"UserPoolId": id, "ClientId": client}, &stored); err != nil ||
		!valid(stored.UserPoolClient) || stored.UserPoolClient.ID != client {
		return "", "", errors.New("stored dormant app client could not be confirmed")
	}
	return id, client, nil
}

type localSAMLProviderInput struct {
	UserPoolID                        string `json:"UserPoolId"`
	ProviderName, ProviderType        string
	AttributeMapping, ProviderDetails map[string]string
}

// Register through the same signed SDK operations as manual setup. A write
// acknowledgement alone does not establish that the actual client is ready.
func (cfg localSAMLSetupOptions) registerProvider(ctx context.Context, native localSAMLSetupNative, pool, client string, profile localSAMLProviderInput, idpInfo entraidp.Publication) error {
	if err := native(ctx, "CreateIdentityProvider", profile, nil); err != nil {
		return err
	}
	var saved struct{ IdentityProvider localSAMLProviderInput }
	if err := native(ctx, "DescribeIdentityProvider", map[string]any{
		"UserPoolId": pool, "ProviderName": cfg.provider,
	}, &saved); err != nil {
		return err
	}
	idp := saved.IdentityProvider
	if idp.UserPoolID != pool || idp.ProviderName != cfg.provider || idp.ProviderType != "SAML" ||
		!maps.Equal(idp.AttributeMapping, profile.AttributeMapping) ||
		idp.ProviderDetails["SSORedirectBindingURI"] != idpInfo.SSOURL ||
		idp.ProviderDetails["SLORedirectBindingURI"] != idpInfo.LogoutURL ||
		idp.ProviderDetails["IDPInit"] != "false" || idp.ProviderDetails["IDPSignout"] != fmt.Sprint(cfg.logoutURL != "") {
		return errors.New("registered local SAML provider did not match")
	}
	want := localSAMLSetupClient{ID: client, Pool: pool, Name: localSAMLSetupClientName,
		Providers: []string{cfg.provider}, Callbacks: []string{cfg.callback}, OAuth: true,
		Flows: []string{"code"}, Scopes: cfg.scopes}
	if cfg.logoutURL != "" {
		want.LogoutURLs = []string{cfg.logoutURL}
	}
	if err := native(ctx, "UpdateUserPoolClient", want, nil); err != nil {
		return err
	}
	var stored struct{ UserPoolClient localSAMLSetupClient }
	if err := native(ctx, "DescribeUserPoolClient", map[string]any{"UserPoolId": pool, "ClientId": client}, &stored); err != nil {
		return err
	}
	got := stored.UserPoolClient
	if got.Pool != want.Pool || got.ID != want.ID || got.Name != want.Name || !got.OAuth ||
		!slices.Equal(got.Flows, want.Flows) || !slices.Equal(got.Providers, want.Providers) ||
		!slices.Equal(got.Callbacks, want.Callbacks) || !slices.Equal(got.LogoutURLs, want.LogoutURLs) || !slices.Equal(got.Scopes, want.Scopes) {
		return errors.New("registered local SAML client did not match")
	}
	return nil
}

type localSAMLSetupReady struct {
	Registered       bool              `json:"registered,omitempty"`
	ManagementURL    string            `json:"managementUrl"`
	Issuer           string            `json:"issuer"`
	UserPoolID       string            `json:"userPoolId"`
	ClientID         string            `json:"clientId"`
	ClientName       string            `json:"clientName"`
	CallbackURL      string            `json:"callbackUrl"`
	LogoutURL        string            `json:"logoutUrl,omitempty"`
	Provider         string            `json:"identityProvider"`
	Subject          string            `json:"subject,omitempty"`
	Email            string            `json:"email,omitempty"`
	Scope            string            `json:"scope"`
	SPMetadataURL    string            `json:"spMetadataUrl"`
	EntraMetadataURL string            `json:"entraMetadataUrl"`
	AttributeMapping map[string]string `json:"attributeMapping"`
}

func runLocalSAMLSetup(parent context.Context, args []string, output io.Writer) error {
	return runLocalSAMLSetupWithListener(parent, args, output, net.Listen)
}

func runLocalSAMLSetupWithListener(parent context.Context, args []string, output io.Writer, listen func(string, string) (net.Listener, error)) (result error) {
	cfg, err := parseLocalSAMLSetup(args, output)
	if err != nil {
		return err
	}
	if err := parent.Err(); err != nil {
		return err
	}
	var socket net.Conn
	if cfg.preToken {
		socket, err = localSAMLTriggerSocket()
		if err != nil {
			return err
		}
		defer socket.Close()
	}
	token, err := readLocalSAMLSetupToken(cfg.tokenFile)
	if err != nil {
		return err
	}
	var management http.Handler
	access, err := server.NewAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		management.ServeHTTP(w, r)
	}), token, false)
	if err != nil {
		return errors.New("invalid local SAML setup management token")
	}
	workspace, cleanup, err := localSAMLSetupWorkspace(cfg.fixtureDir)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, cleanup()) }()
	lifetime := 10 * time.Minute
	if cfg.interactive {
		lifetime = entraidp.InteractiveLifetime
	}
	ctx, cancel := context.WithTimeout(parent, lifetime)
	defer cancel()
	var sockets []*localSSOListener
	var idp *entraidp.Fixture
	var closeState func() error
	defer func() {
		if idp != nil {
			idp.Close()
		}
		for i := len(sockets) - 1; i >= 0; i-- {
			result = localSSOJoinCleanup(result, sockets[i].close(), errLocalSSOCloseListener)
		}
		if closeState != nil {
			result = localSSOJoinCleanup(result, closeState(), errLocalSSOCloseState)
		}
	}()
	callback, _ := url.Parse(cfg.callback) // canonical at argument admission
	used := map[string]bool{callback.Host: true}
	const listenerCount = 3
	for range listenerCount {
		l, err := listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return errors.New("could not bind local SAML setup listeners")
		}
		sockets = append(sockets, &localSSOListener{Listener: l})
		host, err := localSAMLSetupHost(l)
		if err != nil || used[host] {
			return errors.New("local SAML setup listener origins must be distinct IPv4 loopback origins")
		}
		used[host] = true
	}
	aws, hosted, entra := sockets[0], sockets[1], sockets[2]
	ca, roots, leaves, err := localSSOTLSFor(listenerCount, time.Now(), lifetime+5*time.Minute)
	if err != nil {
		return errors.New("could not create isolated local SAML setup trust")
	}
	httpClient, closeClient := localSSOHTTP(roots, sockets)
	defer closeClient()
	options := server.DefaultProviderConfig()
	options.CognitoLocalFederationConfig = true
	// The two Cognito handlers share one unique, process-owned SQLite backing.
	// No filesystem path to a database enters this disposable launch.
	construct := server.NewWithLocalCognitoHosted
	var logoutURLs []string
	if cfg.logoutURL != "" {
		construct = server.NewWithLocalCognitoHostedSignout
		logoutURLs = []string{cfg.logoutURL}
	}
	pair, closePair, err := construct(":memory:", options, hosted.origin())
	if err != nil {
		return errors.New("could not open shared local SAML setup state")
	}
	closeState = closePair
	if err := cognitoidp.ConfigureLocalEntraProvider(pair.Browser, cfg.provider, cfg.scopes...); err != nil {
		return err
	}
	management = pair.AWS // assigned once before starting the serving goroutine
	aws.serve(localSAMLManagementServices(aws.Addr().String(), access, cfg.parameterStore), leaves[0])
	call := func(ctx context.Context, op string, input, output any) error {
		return localSSOAWS(ctx, httpClient, aws.origin(), token, op, input, output)
	}
	pool, client, err := localSAMLSetupBootstrap(ctx, call, cfg.callback, cfg.scopes, logoutURLs...)
	if err != nil {
		return err
	}
	sp, err := pair.Browser.ServiceProvider(ctx, pool)
	if err != nil {
		return errors.New("local SAML setup service-provider metadata unavailable")
	}
	var code string
	idpCfg := entraidp.Config{IncludeName: slices.Contains(cfg.scopes, "profile"), Origin: entra.origin(), ServiceProvider: entraidp.ServiceProvider{
		EntityID: sp.EntityID, ACS: sp.ACS, LogoutACS: sp.LogoutACS, SigningCertificateDER: sp.SigningCertificateDER}}
	if cfg.interactive {
		idp, err = entraidp.NewInteractiveWithOptions(idpCfg, localSAMLCodePublisher(workspace), entraidp.InteractiveOptions{
			ApplicationOrigin: "https://" + callback.Host,
			ParallelSignIns:   cfg.parallelSignIns,
		})
	} else {
		idp, code, err = entraidp.New(idpCfg)
	}
	if err != nil {
		return errors.New("could not enroll the local Entra fixture with that service provider")
	}
	var subject, email string
	if cfg.preToken {
		pair.Browser, err = cognitoidp.WithPreTokenTrigger(pair.Browser, localSAMLTrigger(socket, cfg.provider+"_"+idp.Public().ObjectID))
		if err != nil {
			return errLocalTrigger
		}
	}
	if cfg.preToken || cfg.register {
		subject, email = idp.Public().ObjectID, idp.Public().Email()
	}
	hosted.serve(pair.Browser, leaves[1])
	entra.serve(idp, leaves[2])
	if _, err := localSSOGet(ctx, httpClient, sp.MetadataURL); err != nil {
		return errors.New("local SAML setup hosted metadata listener unavailable")
	}
	metadataURL := idp.Public().MetadataURL
	metadata, err := localSSOGet(ctx, httpClient, metadataURL)
	if err != nil || len(metadata) == 0 {
		return errors.New("local SAML setup Entra metadata listener unavailable")
	}
	mapping := map[string]string{"email": entraidp.EmailClaimURI}
	if idpCfg.IncludeName {
		mapping["name"] = entraidp.NameClaimURI
	}
	// Require the exported metadata to fit a signed management request.
	providerDetails := map[string]string{"MetadataFile": string(metadata)}
	if cfg.logoutURL != "" {
		providerDetails["IDPSignout"] = "true"
		providerDetails["IDPInit"] = "false"
	}
	profile := localSAMLProviderInput{UserPoolID: pool, ProviderName: cfg.provider, ProviderType: "SAML", AttributeMapping: mapping, ProviderDetails: providerDetails}
	provider, err := json.Marshal(profile)
	if err != nil || len(provider) > cognitoidp.RequestLimit {
		return errors.New("local Entra metadata exceeds the signed setup request limit")
	}
	scope := "openid email"
	if cfg.register {
		if err := cfg.registerProvider(ctx, call, pool, client, profile, idp.Public()); err != nil {
			return err
		}
		scope = strings.Join(cfg.scopes, " ")
	}
	if err := localSAMLSetupWrite(workspace, "local-ca.pem", ca); err != nil {
		return err
	}
	if !cfg.interactive {
		if err := localSAMLSetupWrite(workspace, "login-code", []byte(code+"\n")); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, socket := range sockets {
		select {
		case <-socket.done:
			socket.serveFinished = true
			return errors.New("a local SAML setup listener stopped before readiness")
		default:
		}
	}
	if err := json.NewEncoder(output).Encode(localSAMLSetupReady{
		ManagementURL: aws.origin(), Issuer: hosted.origin() + "/_simulator/cognito/" + pool,
		UserPoolID: pool, ClientID: client, ClientName: localSAMLSetupClientName, CallbackURL: cfg.callback, LogoutURL: cfg.logoutURL, Provider: cfg.provider, Subject: subject, Email: email, Scope: scope, Registered: cfg.register,
		SPMetadataURL: sp.MetadataURL, EntraMetadataURL: metadataURL, AttributeMapping: mapping,
	}); err != nil {
		return errors.New("could not publish local SAML setup readiness")
	}
	select {
	case <-ctx.Done():
		return nil
	case <-aws.done:
		aws.serveFinished = true
	case <-hosted.done:
		hosted.serveFinished = true
	case <-entra.done:
		entra.serveFinished = true
	}
	return errors.New("a local SAML setup listener stopped")
}
