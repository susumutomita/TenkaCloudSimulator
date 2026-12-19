package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func localSAMLSetupNativeClient(t *testing.T, roots *x509.CertPool, addresses ...string) *http.Client {
	t.Helper()
	allowed := map[string]bool{}
	for _, raw := range addresses {
		u, err := url.Parse(raw)
		if err != nil || u.User != nil || u.Hostname() != "127.0.0.1" || !validLocalSSOPort(u.Port()) ||
			(u.Scheme != "https" && (u.Scheme != "http" || roots != nil)) {
			t.Fatal("fixture endpoint must be exact local loopback")
		}
		allowed[u.Host] = true
	}
	dial := &net.Dialer{Timeout: 3 * time.Second}
	tr := &http.Transport{DisableKeepAlives: true,
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, ServerName: "127.0.0.1"},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" || !allowed[address] {
				return nil, errors.New("fixture refused an unknown destination")
			}
			return dial.DialContext(ctx, "tcp4", address)
		}}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 6 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func localSAMLSetupNativeRequest(t *testing.T, ctx context.Context, transport *http.Client, origin, token, op string, input any, originHeader string) (int, http.Header, []byte) {
	t.Helper()
	return localSAMLSetupSignedRequest(t, ctx, transport, origin, token, localSSOService, cognitoidp.TargetPrefix+op, input, originHeader)
}

func localSAMLSetupSignedRequest(t *testing.T, ctx context.Context, transport *http.Client, origin, token, service, target string, input any, originHeader string) (int, http.Header, []byte) {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/", bytes.NewReader(body))
	if err != nil {
		t.Fatal("could not construct local fixture request")
	}
	req.Header.Set("Content-Type", cognitoidp.JSONMediaType)
	req.Header.Set("X-Amz-Target", target)
	if token != "" {
		localSSOSign(req, body, token, service, time.Now())
	}
	if originHeader != "" {
		req.Header.Set("Origin", originHeader)
	}
	res, err := transport.Do(req)
	if err != nil {
		t.Fatal("local fixture transport failed")
	}
	defer res.Body.Close()
	out, err := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	if err != nil {
		t.Fatal("could not read local fixture response")
	}
	return res.StatusCode, res.Header, out
}

func TestLocalSAMLSetupNativeProfileRemainsDormantUntilOperatorAttaches(t *testing.T) {
	testLocalSAMLSetupNativeProfile(t, "Entra", "", false, "")
}

func TestLocalSAMLSetupExplicitScopesRequireExternalRegistration(t *testing.T) {
	testLocalSAMLSetupNativeProfile(t, "team-entra", "https://127.0.0.1:18443/", true, "email openid profile files/read files/write")
	testLocalSAMLSetupNativeProfile(t, "Entra", "", false, "openid email")
}

func testLocalSAMLSetupNativeProfile(t *testing.T, label, logout string, parameters bool, clientScopes string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 38*time.Second)
	defer cancel()
	dir := localSAMLSetupTestRoot(t)
	const callback = "https://127.0.0.1:18443/api/auth/callback/cognito"
	args := localSAMLSetupTestArgs(dir, callback)
	wantScope := "openid email"
	if clientScopes != "" {
		args = append(args, "--client-scopes", clientScopes)
		wantScope = clientScopes
	}
	if label != "Entra" {
		args = append(args, "--provider-name", label)
	}
	if logout != "" {
		args = append(args, "--logout-url", logout)
	}
	if parameters {
		args = append(args, "--parameter-store")
	}
	token := localSSOEntropy()
	if err := os.WriteFile(args[1], []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	ordinaryPath := filepath.Join(dir, "ordinary.sqlite")
	ordinary, err := core.New(ordinaryPath)
	if err != nil {
		t.Fatal("could not prepare an ordinary file-backed SQLite fixture", err)
	}
	if err := ordinary.Close(); err != nil {
		t.Fatal("could not close the ordinary SQLite fixture", err)
	}
	ordinaryBefore, err := os.ReadFile(ordinaryPath)
	if err != nil || len(ordinaryBefore) == 0 {
		t.Fatal("could not read the ordinary SQLite fixture", err)
	}
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, append([]string{localSAMLSetupCommand}, args...), localSSODescriptorWriter{ready})
	}()
	stopped := false
	stop := func() {
		cancel()
		if stopped {
			return
		}
		stopped = true
		select {
		case err := <-done:
			if err != nil {
				t.Error("managed local fixture did not stop cleanly", err)
			}
		case <-time.After(8 * time.Second):
			t.Error("managed local fixture remained running")
		}
	}
	t.Cleanup(stop)
	var descriptor localSAMLSetupReady
	var notice string
	select {
	case notice = <-ready:
		if err := json.Unmarshal([]byte(notice), &descriptor); err != nil || descriptor.CallbackURL != callback ||
			descriptor.Provider != label || descriptor.LogoutURL != logout || descriptor.Scope != wantScope ||
			!localSSOPoolID.MatchString(descriptor.UserPoolID) || !localSSOClientID.MatchString(descriptor.ClientID) {
			t.Fatal("managed launcher did not report exact native setup identifiers")
		}
	case err := <-done:
		stopped = true
		t.Fatal("managed launcher exited before readiness", err)
	case <-ctx.Done():
		t.Fatal("managed launcher missed readiness deadline")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(notice), &fields) != nil || fields["registered"] != nil {
		t.Fatal("readiness must not report provider registration")
	}
	if clientScopes != "" {
		if descriptor.Subject == "" || !strings.HasPrefix(descriptor.Email, "user-"+descriptor.Subject+"@tenant-") || !strings.HasSuffix(descriptor.Email, ".entra.invalid") {
			t.Fatal("explicit scopes require the synthetic provisioning identity")
		}
	} else if fields["subject"] != nil || fields["email"] != nil {
		t.Fatal("default setup published extra identity fields")
	}
	wantMapping := map[string]string{"email": entraidp.EmailClaimURI}
	if slices.Contains(strings.Split(wantScope, " "), "profile") {
		wantMapping["name"] = entraidp.NameClaimURI
	}
	if !maps.Equal(descriptor.AttributeMapping, wantMapping) {
		t.Fatal("unexpected attribute mapping for client scopes")
	}
	entries, err := os.ReadDir(args[3])
	if err != nil || len(entries) != 2 || entries[0].Name() != "local-ca.pem" || entries[1].Name() != "login-code" {
		t.Fatal("managed setup should emit only the local CA and login code, with no on-disk database", err)
	}
	for _, filename := range []string{"login-code", "local-ca.pem"} {
		file, err := os.Stat(filepath.Join(args[3], filename))
		if err != nil || !file.Mode().IsRegular() || file.Mode().Perm() != 0600 {
			t.Fatal("fixture artifacts are not private regular files", err)
		}
	}
	code, err := os.ReadFile(filepath.Join(args[3], "login-code"))
	if err != nil || strings.TrimSpace(string(code)) == token {
		t.Fatal("synthetic browser credential is missing or shares management authority")
	}
	for _, private := range []string{token, strings.TrimSpace(string(code)), args[1], args[3], "login-code", "state.sqlite"} {
		if private == "" || strings.Contains(notice, private) {
			t.Fatal("readiness leaked a credential or a private path")
		}
	}
	ca, err := os.ReadFile(filepath.Join(args[3], "local-ca.pem"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("local setup CA is unavailable")
	}
	transport := localSAMLSetupNativeClient(t, roots, descriptor.ManagementURL, descriptor.Issuer, descriptor.EntraMetadataURL)
	checkLocalSAMLSetupParameters(t, ctx, transport, descriptor, token, parameters)
	issuer, _ := url.Parse(descriptor.Issuer)
	hostedRoot := issuer.Scheme + "://" + issuer.Host
	management, _ := url.Parse(descriptor.ManagementURL)
	provider, _ := url.Parse(descriptor.EntraMetadataURL)
	if management.Host == issuer.Host || provider.Host == issuer.Host || provider.Host == management.Host {
		t.Fatal("runtime did not preserve distinct handler origins")
	}
	read := map[string]any{"UserPoolId": descriptor.UserPoolID, "ClientId": descriptor.ClientID}
	for _, authorization := range []struct {
		where, secret, origin string
		status                int
	}{
		{descriptor.ManagementURL, "", "", http.StatusForbidden},
		{descriptor.ManagementURL, strings.TrimSpace(string(code)), "", http.StatusForbidden},
		{descriptor.ManagementURL, token, descriptor.ManagementURL, http.StatusForbidden},
		{hostedRoot, token, "", http.StatusNotFound},
		{provider.Scheme + "://" + provider.Host, token, "", http.StatusForbidden},
	} {
		status, _, _ := localSAMLSetupNativeRequest(t, ctx, transport, authorization.where, authorization.secret,
			"DescribeUserPoolClient", read, authorization.origin)
		if status != authorization.status {
			t.Fatalf("native/browser authority was not isolated: status %d, want %d", status, authorization.status)
		}
	}
	_, err = localSSOGet(ctx, transport, descriptor.ManagementURL+"/_simulator/login")
	if err == nil {
		t.Fatal("managed setup listener unexpectedly exposed an operator login page")
	}
	native := func(op string, input, output any) {
		t.Helper()
		if err := localSSOAWS(ctx, transport, descriptor.ManagementURL, token, op, input, output); err != nil {
			t.Fatal("signed fixture operation failed", op, err)
		}
	}
	clientReply := func(op string, input any, want localSAMLSetupClient) localSAMLSetupClient {
		t.Helper()
		var body json.RawMessage
		native(op, input, &body)
		return localSAMLSetupWitnessRequireClient(t, op, body, want)
	}
	begin := func(dormant bool) {
		t.Helper()
		q := url.Values{
			"response_type": {"code"}, "client_id": {descriptor.ClientID}, "redirect_uri": {callback},
			"scope": {descriptor.Scope}, "state": {localSSOEntropy()}, "nonce": {localSSOEntropy()},
			"code_challenge": {localSSOEntropy()}, "code_challenge_method": {"S256"}, "identity_provider": {descriptor.Provider},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, descriptor.Issuer+"/oauth2/authorize?"+q.Encode(), nil)
		if err != nil {
			t.Fatal("could not construct fixture authorization")
		}
		res, err := transport.Do(req)
		if err != nil {
			t.Fatal("could not reach hosted fixture")
		}
		defer res.Body.Close()
		if dormant {
			if res.StatusCode != http.StatusBadRequest || res.Header.Get("Location") != "" || len(res.Cookies()) != 0 {
				t.Fatal("dormant client produced a browser entry, redirect or cookie")
			}
			return
		}
		target, err := res.Location()
		if err != nil || res.StatusCode < 300 || res.StatusCode >= 400 ||
			target.Host != provider.Host || !strings.HasSuffix(target.Path, "/saml2") ||
			target.Query().Get("SAMLRequest") == "" || target.Query().Get("Signature") == "" {
			t.Fatal("the same client did not enter the real signed Entra flow")
		}
	}
	defer func() {
		stop()
		if _, err := os.Stat(args[3]); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("native fixture directory not cleaned")
		}
		if b, err := os.ReadFile(args[1]); err != nil || string(b) != token {
			t.Fatal("cleanup changed existing operator token")
		}
		if b, err := os.ReadFile(ordinaryPath); err != nil || !bytes.Equal(b, ordinaryBefore) {
			t.Fatal("managed setup changed the existing ordinary SQLite database", err)
		}
	}()
	want := localSAMLSetupWitnessDormant(descriptor)
	want.Scopes = strings.Split(wantScope, " ")
	stored := clientReply("DescribeUserPoolClient", read, want)
	identity := map[string]any{"UserPoolId": descriptor.UserPoolID, "ProviderName": descriptor.Provider}
	if status, hdr, _ := localSAMLSetupNativeRequest(t, ctx, transport, descriptor.ManagementURL, token, "DescribeIdentityProvider", identity, ""); status != http.StatusBadRequest || hdr.Get("X-Amzn-ErrorType") != "ResourceNotFoundException" {
		t.Fatal("launcher already saved a provider or returned the wrong absence", status)
	}
	begin(true)
	metadata, err := localSSOGet(ctx, transport, descriptor.EntraMetadataURL)
	if err != nil || len(metadata) == 0 {
		t.Fatal("actual local IdP metadata unavailable")
	}
	details := map[string]string{"MetadataFile": string(metadata)}
	if logout != "" {
		details["IDPSignout"] = "true"
	}
	native("CreateIdentityProvider", map[string]any{
		"UserPoolId": descriptor.UserPoolID, "ProviderName": descriptor.Provider, "ProviderType": "SAML",
		"AttributeMapping": descriptor.AttributeMapping, "ProviderDetails": details,
	}, nil)
	var providerSaved struct {
		IdentityProvider struct {
			UserPoolID                        string `json:"UserPoolId"`
			ProviderName, ProviderType        string
			ProviderDetails, AttributeMapping map[string]string
		}
	}
	native("DescribeIdentityProvider", identity, &providerSaved)
	saved := providerSaved.IdentityProvider
	tenant, _, found := strings.Cut(descriptor.EntraMetadataURL, "/federationmetadata/")
	wantDetails := map[string]string{"SSORedirectBindingURI": tenant + "/saml2", "IDPInit": "false", "IDPSignout": "false"}
	if logout != "" {
		wantDetails["IDPSignout"] = "true"
		wantDetails["SLORedirectBindingURI"] = tenant + "/saml2/logout"
	}
	if !found || saved.UserPoolID != descriptor.UserPoolID || saved.ProviderName != descriptor.Provider ||
		saved.ProviderType != "SAML" || !maps.Equal(saved.AttributeMapping, wantMapping) || !maps.Equal(saved.ProviderDetails, wantDetails) {
		t.Fatal("saved native IdP did not read back the real local fixture")
	}
	begin(true)
	clientReply("DescribeUserPoolClient", read, stored)
	attached := stored
	attached.Providers = []string{descriptor.Provider}
	update := map[string]any{
		"UserPoolId": descriptor.UserPoolID, "ClientId": descriptor.ClientID, "ClientName": stored.Name,
		"AllowedOAuthFlowsUserPoolClient": stored.OAuth, "AllowedOAuthFlows": stored.Flows,
		"AllowedOAuthScopes": stored.Scopes, "CallbackURLs": stored.Callbacks,
		"SupportedIdentityProviders": attached.Providers,
	}
	if logout != "" {
		update["LogoutURLs"] = stored.LogoutURLs
	}
	clientReply("UpdateUserPoolClient", update, attached)
	clientReply("DescribeUserPoolClient", read, attached)
	begin(false)
	t.Log("managed native setup: dormant and saved-only login refused; manual native provider and same-ID attach accepted; exact signed hosted redirect; credential separation and cleanup passed")
}

func TestLocalSAMLSetupOldNativeBackendRefusesDormantClient(t *testing.T) {
	const oldDigest = "28f25e01b0e82c42fe24337fed18d01bda4837a8ea158f333f7cfef70daaa177"
	old := os.Getenv("TCSIM_TEST_OLD_MANAGEMENT_BINARY")
	if old == "" {
		t.Skip("requires the known existing prior native binary; no download or build")
	}
	file, err := os.Open(old)
	if err != nil {
		t.Fatal("previous binary unavailable")
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	closeErr := file.Close()
	if err != nil || closeErr != nil || hex.EncodeToString(hash.Sum(nil)) != oldDigest {
		t.Fatal("previous native binary is not the immutable reviewed artifact")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dir := t.TempDir()
	token := localSSOEntropy()
	tokenFile := filepath.Join(dir, "operator")
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, old, "--listen", "127.0.0.1:0", "--state", filepath.Join(dir, "old.sqlite"),
		"--token-file", tokenFile, "--cognito-local-federation-config")
	stdout, err := command.StdoutPipe()
	if err != nil || command.Start() != nil {
		t.Fatal("could not start the isolated prior simulator")
	}
	defer func() { cancel(); _ = command.Wait() }()
	var endpoint string
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		if value, ok := strings.CutPrefix(sc.Text(), "AWS simulation endpoint "); ok {
			endpoint = value
			break
		}
	}
	if endpoint == "" {
		t.Fatal("old isolated native listener was not ready")
	}
	transport := localSAMLSetupNativeClient(t, nil, endpoint)
	var attempted []string
	oldNative := func(ctx context.Context, op string, input, output any) error {
		attempted = append(attempted, op)
		status, h, out := localSAMLSetupNativeRequest(t, ctx, transport, endpoint, token, op, input, "")
		if op == "CreateUserPoolClient" {
			if status != http.StatusBadRequest || h.Get("X-Amzn-ErrorType") != "InvalidParameterException" {
				t.Fatalf("old native dormant write did not return typed refusal (HTTP %d)", status)
			}
			return errors.New("typed older backend refusal")
		}
		if status != http.StatusOK {
			t.Fatalf("old regular pool API did not work (HTTP %d)", status)
		}
		return json.Unmarshal(out, output)
	}
	pool, client, err := localSAMLSetupBootstrap(ctx, oldNative, "https://127.0.0.1:18443/callback", nil)
	if err == nil || pool != "" || client != "" || !slices.Equal(attempted, []string{"CreateUserPool", "CreateUserPoolClient"}) {
		t.Fatal("launcher bootstrap published identifiers, fell back or attempted an IdP write")
	}
	t.Log("previous real native endpoint accepts the signed pool write but refuses dormant client; launcher bootstrap fails closed without published IDs or fallback")
}

func TestLocalSAMLSetupOrdinaryLaunchDoesNotAdmitManagedOperations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 24*time.Second)
	defer cancel()
	dir := localSAMLSetupTestRoot(t)
	token := localSSOEntropy()
	tokenFile := filepath.Join(dir, "operator")
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	output, done := make(chan string, 8), make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--listen", "127.0.0.1:0", "--token-file", tokenFile,
			"--state", filepath.Join(dir, "ordinary.sqlite")}, localSSODescriptorWriter{output})
	}()
	running := true
	t.Cleanup(func() {
		cancel()
		if !running {
			return
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error("ordinary fixture shutdown failed", err)
			}
		case <-time.After(8 * time.Second):
			t.Error("ordinary fixture did not stop")
		}
	})
	var endpoint string
	for endpoint == "" {
		select {
		case text := <-output:
			for line := range strings.SplitSeq(text, "\n") {
				if value, ok := strings.CutPrefix(line, "AWS simulation endpoint "); ok {
					endpoint = value
				}
			}
		case err := <-done:
			running = false
			t.Fatal("ordinary fixture exited before readiness", err)
		case <-ctx.Done():
			t.Fatal("ordinary fixture startup timed out")
		}
	}
	transport := localSAMLSetupNativeClient(t, nil, endpoint)
	status, header, _ := localSAMLSetupNativeRequest(t, ctx, transport, endpoint, token,
		"UpdateUserPoolClient", map[string]string{"UserPoolId": "us-east-1_Unconfigured", "ClientId": "abcdef0123456789abcdef01"}, "")
	if status != http.StatusBadRequest || header.Get("X-Amzn-ErrorType") != "UnknownOperationException" {
		t.Fatal("ordinary mode admitted signed federation update without local opt-in")
	}
}
