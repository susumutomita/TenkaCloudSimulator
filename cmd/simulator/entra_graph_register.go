package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entragraph"
)

const graphRegisterUsage = "entra-graph register-application --directory /path/to/directory --display-name NAME --permission Application.Read.All --output /path/to/new-file\n" +
	"Use --permission Application.ReadWrite.All to allow non-gallery template creation.\n" +
	"Optional: --tenant-id UUID --assignment-permission AppRoleAssignment.ReadWrite.All for user assignments.\n" +
	"Optional: --tenant-id UUID --user-permission User.Read.All to list directory users.\n" +
	"Optional: --tenant-id UUID --user-permission User.Invite.All to test refused invitations. No guest or mail is created. Repeat --user-permission for both.\n" +
	"Optional: --tenant-id UUID --organization-permission Organization.Read.All to read the verified domain.\n" +
	"Optional: --tenant-id UUID --group-permission Group.ReadWrite.All to search and delete groups. The directory has none.\n" +
	"Optional: --tenant-id UUID --policy-permission Policy.Read.All or Policy.ReadWrite.ApplicationConfiguration.\n"

var graphRegisterID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type graphRegistration struct {
	client                           *http.Client
	endpoint, tenant, graphID, admin string
}

func runEntraGraphRegister(ctx context.Context, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("entra-graph register-application", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	values := make(map[string]string)
	for _, name := range []string{"directory", "display-name", "permission", "output", "assignment-permission", "policy-permission", "organization-permission", "group-permission", "tenant-id"} {
		flags.Func(name, name, func(value string) error {
			if _, exists := values[name]; exists {
				return errors.New("duplicate option")
			}
			values[name] = value
			return nil
		})
	}
	// A client can have both user permissions, each named once.
	var users []string
	flags.Func("user-permission", "user-permission", func(value string) error {
		if slices.Contains(users, value) {
			return errors.New("duplicate option")
		}
		users = append(users, value)
		return nil
	})
	err := flags.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = io.WriteString(output, graphRegisterUsage)
		return err
	}
	name, dest := values["display-name"], values["output"]
	roleID, known := entragraph.ApplicationRoleID(values["permission"])
	assignment, extra := values["assignment-permission"]
	tenant, bound := values["tenant-id"]
	policy, withPolicy := values["policy-permission"]
	roles := []string{roleID}
	if extra {
		roles = append(roles, entragraph.AppRoleAssignmentReadWriteAll)
	}
	if withPolicy {
		switch policy {
		case "Policy.Read.All":
			roles = append(roles, entragraph.PolicyReadAll)
		case "Policy.ReadWrite.ApplicationConfiguration":
			roles = append(roles, entragraph.PolicyReadWriteApplicationConfiguration)
		default:
			return errors.New("unsupported policy permission")
		}
	}
	withUsers := len(users) > 0
	for _, permission := range users {
		switch permission {
		case "User.Read.All":
			roles = append(roles, entragraph.UserReadAll)
		case "User.Invite.All":
			roles = append(roles, entragraph.UserInviteAll)
		default:
			return errors.New("unsupported user permission")
		}
	}
	organization, withOrganization := values["organization-permission"]
	if withOrganization {
		if organization != "Organization.Read.All" {
			return errors.New("unsupported organization permission")
		}
		roles = append(roles, entragraph.OrganizationReadAll)
	}
	group, withGroups := values["group-permission"]
	if withGroups {
		if group != "Group.ReadWrite.All" {
			return errors.New("unsupported group permission")
		}
		roles = append(roles, entragraph.GroupReadWriteAll)
	}
	if (extra || withPolicy || withUsers || withOrganization || withGroups) != bound || (bound && !graphRegisterID.MatchString(tenant)) || (extra && assignment != "AppRoleAssignment.ReadWrite.All") {
		return errors.New("additional permissions require the matching directory tenant ID")
	}
	if err != nil || flags.NArg() != 0 || !known ||
		!utf8.ValidString(name) || name == "" || strings.TrimSpace(name) != name || utf8.RuneCountInString(name) > 256 ||
		strings.IndexFunc(name, unicode.IsControl) >= 0 || filepath.Clean(dest) != dest || !filepath.IsAbs(dest) {
		return errors.New("expected a display name, an explicit supported application permission and absolute directory and output paths")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	out, err := graphRegisterDirectory(filepath.Dir(dest))
	if err != nil {
		return err
	}
	defer out.Close()
	file := filepath.Base(dest)
	if _, err := out.Lstat(file); !errors.Is(err, os.ErrNotExist) {
		return errors.New("registration output must be a new file")
	}
	reg, err := openGraphRegistration(values["directory"])
	if err != nil {
		return err
	}
	defer reg.client.CloseIdleConnections()
	if bound && tenant != reg.tenant {
		return errors.New("registration tenant mismatch")
	}
	return reg.register(ctx, name, roles, out, file)
}

func graphRegisterDirectory(path string) (*os.Root, error) {
	refused := errors.New("registration requires a private absolute directory without symlinks")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, refused
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return nil, refused
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil, refused
	}
	info, err := dir.Stat(".")
	current, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !os.SameFile(info, current) || info.Mode().Perm() != 0700 {
		dir.Close()
		return nil, refused
	}
	return dir, nil
}

func graphRegisterField(root *os.Root, name string) (string, error) {
	const limit = 16 << 10
	refused := errors.New("invalid private Entra directory file: " + name)
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() > limit {
		return "", refused
	}
	file, err := root.Open(name)
	if err != nil {
		return "", refused
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || actual.Mode().Perm() != 0600 {
		return "", refused
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit || len(data) < 2 || data[len(data)-1] != '\n' {
		return "", refused
	}
	return string(data[:len(data)-1]), nil
}

func openGraphRegistration(path string) (*graphRegistration, error) {
	dir, err := graphRegisterDirectory(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	fields := make(map[string]string)
	for _, key := range []string{"endpoint", "tenant-id", "graph-id", "ca.pem", "admin-token"} {
		fields[key], err = graphRegisterField(dir, key)
		if err != nil {
			return nil, err
		}
	}
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(fields["endpoint"], "https://"))
	if err != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") || addr.Port() == 0 || fields["endpoint"] != "https://"+addr.String() {
		return nil, errors.New("registration requires an exact HTTPS endpoint on 127.0.0.1 with an explicit port")
	}
	if !graphRegisterID.MatchString(fields["tenant-id"]) || !graphRegisterID.MatchString(fields["graph-id"]) ||
		!regexp.MustCompile(`(?i)^[a-f0-9]{64}$`).MatchString(fields["admin-token"]) {
		return nil, errors.New("invalid Entra directory identifiers or operator token")
	}
	block, rest := pem.Decode([]byte(fields["ca.pem"]))
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected one Entra directory CA")
	}
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil || !ca.IsCA || ca.CheckSignatureFrom(ca) != nil {
		return nil, errors.New("invalid Entra directory CA")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
			MaxResponseHeaderBytes: 16 << 10,
			DisableCompression:     true,
			DisableKeepAlives:      true,
		},
	}
	return &graphRegistration{client: client, endpoint: fields["endpoint"], tenant: fields["tenant-id"], graphID: fields["graph-id"], admin: fields["admin-token"]}, nil
}

// Only fixed paths and validated UUIDs enter URLs. Never return transport or
// response diagnostics, which may echo credentials.
func (r *graphRegistration) request(ctx context.Context, method, path, token string, input any, status int, result any) bool {
	var body io.Reader
	var contentType string
	switch data := input.(type) {
	case nil:
	case url.Values:
		body, contentType = strings.NewReader(data.Encode()), "application/x-www-form-urlencoded"
	default:
		raw, err := json.Marshal(input)
		if err != nil {
			return false
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, r.endpoint+path, body)
	if err != nil {
		return false
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		return false
	}
	if result == nil {
		return true
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	return err == nil && len(data) <= limit && json.Unmarshal(data, result) == nil
}

func (r *graphRegistration) register(ctx context.Context, name string, roles []string, out *os.Root, file string) (err error) {
	type application struct{ ID, AppID, DisplayName string }
	var app, verified application
	if !r.request(ctx, "POST", "/v1.0/applications", r.admin, map[string]string{"displayName": name}, 201, &app) ||
		!graphRegisterID.MatchString(app.ID) {
		return errors.New("could not create synthetic Entra application")
	}
	path := "/v1.0/applications/" + app.ID
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if !r.request(cleanup, "DELETE", path, r.admin, nil, 204, nil) {
				err = errors.Join(err, errors.New("synthetic Entra application cleanup failed"))
			}
		}
	}()
	if app.DisplayName != name || !graphRegisterID.MatchString(app.AppID) {
		return errors.New("invalid synthetic Entra application")
	}
	var principal struct{ ID, AppID string }
	if !r.request(ctx, "POST", "/v1.0/servicePrincipals", r.admin, map[string]string{"appId": app.AppID}, 201, &principal) ||
		!graphRegisterID.MatchString(principal.ID) || principal.AppID != app.AppID {
		return errors.New("could not create synthetic Entra service principal")
	}
	assignments := "/v1.0/servicePrincipals/" + principal.ID + "/appRoleAssignments"
	for _, roleID := range roles {
		grant := map[string]string{"principalId": principal.ID, "resourceId": r.graphID, "appRoleId": roleID}
		if !r.request(ctx, "POST", assignments, r.admin, grant, 201, nil) {
			return errors.New("could not grant the requested application permission")
		}
	}
	var password struct{ KeyID, SecretText string }
	credential := map[string]map[string]string{"passwordCredential": {"displayName": name}}
	if !r.request(ctx, "POST", path+"/addPassword", r.admin, credential, 200, &password) ||
		!graphRegisterID.MatchString(password.KeyID) || strings.TrimSpace(password.SecretText) == "" || password.SecretText == r.admin {
		return errors.New("could not issue synthetic Entra password")
	}
	form := url.Values{
		"grant_type": {"client_credentials"}, "scope": {"https://graph.microsoft.com/.default"},
		"client_id": {app.AppID}, "client_secret": {password.SecretText},
	}
	var token struct {
		AccessToken string `json:"access_token"`
		Type        string `json:"token_type"`
	}
	if !r.request(ctx, "POST", "/"+r.tenant+"/oauth2/v2.0/token", "", form, 200, &token) ||
		strings.TrimSpace(token.AccessToken) == "" || token.AccessToken == r.admin || (token.Type != "" && !strings.EqualFold(token.Type, "Bearer")) {
		return errors.New("synthetic Entra client credentials rejected")
	}
	if !r.request(ctx, "GET", path, token.AccessToken, nil, 200, &verified) || verified != app {
		return errors.New("synthetic Entra application read-back failed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(roles) > 1 {
		var grants struct {
			Value []struct{ PrincipalID, ResourceID, AppRoleID string }
		}
		if !r.request(ctx, "GET", assignments, token.AccessToken, nil, 200, &grants) || len(grants.Value) != len(roles) {
			return errors.New("synthetic Entra permissions read-back failed")
		}
		want := map[string]bool{}
		for _, role := range roles {
			want[role] = true
		}
		for _, g := range grants.Value {
			if g.PrincipalID != principal.ID || g.ResourceID != r.graphID || !want[g.AppRoleID] {
				return errors.New("unexpected synthetic Entra grant")
			}
			delete(want, g.AppRoleID)
		}
	}
	dst, err := out.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("could not create private registration file")
	}
	config := map[string]string{"tenantId": r.tenant, "clientId": app.AppID, "clientSecret": password.SecretText}
	if errors.Join(json.NewEncoder(dst).Encode(config), dst.Close()) != nil {
		_ = out.Remove(file)
		return errors.New("could not save private registration file")
	}
	return nil
}
