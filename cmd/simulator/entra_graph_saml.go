package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entragraph"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraidp"
)

// An explicit operator handoff selects one resource. A directory API caller
// cannot select the relying party, the SP trust anchor or a callback.
func serveDirectorySAML(ctx context.Context, root *os.Root, dir string, d *entragraph.Directory, output io.Writer) (result error) {
	workspacePath, err := filepath.Abs(filepath.Clean(dir) + ".saml")
	if err != nil {
		return err
	}
	name := filepath.Base(dir)
	selector := name + ".saml-principal"
	enrollment := name + ".saml.sp.json"
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := root.Lstat(selector); errors.Is(err, os.ErrNotExist) {
				continue
			}
		}
		break
	}
	id, err := graphRegisterField(root, selector)
	if err != nil || !graphRegisterID.MatchString(id) {
		return errors.New("invalid private SAML principal selection")
	}
	access, err := d.BindSAML(id)
	if err != nil {
		return err
	}
	parent, err := root.OpenRoot(".")
	if err != nil {
		return err
	}
	workspace, cleanup, err := newLocalSAMLWorkspace(parent, name+".saml")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, cleanup()) }()
	workspace.dir = workspacePath
	return serveEntraSAML(ctx, workspace, output, entraidp.ServiceProvider{}, &samlEnrollment{root: root, file: enrollment, access: access, principal: id})
}

const directoryUsage = "entra-graph create-saml-application --directory DIR --tenant-id UUID --display-name NAME\n" +
	"entra-graph rename-saml-application --directory DIR --tenant-id UUID --application-object-id UUID --app-id UUID --principal-id UUID --display-name NAME\n" +
	"entra-graph assign-saml-user --directory DIR --tenant-id UUID --principal-id UUID --app-role-id UUID --subject UUID\n"

// Separate operator actions over the installed directory's own HTTPS API.
// No operation changes the permissions of an application client.
func runDirectoryOperation(ctx context.Context, op string, args []string, output io.Writer) error {
	// A new application without a published ID is removed again.
	defer reportBrokenPipes()()
	fs := flag.NewFlagSet(op, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	values := map[string]string{}
	keys := []string{"directory", "tenant-id"}
	if op == "create-saml-application" {
		keys = append(keys, "display-name")
	} else if op == "rename-saml-application" {
		keys = append(keys, "application-object-id", "app-id", "principal-id", "display-name")
	} else {
		keys = append(keys, "principal-id", "app-role-id", "subject")
	}
	invalid := errors.New("invalid directory operation, see entra-graph --help")
	for _, k := range keys {
		fs.Func(k, k, func(v string) error {
			if v == "" || values[k] != "" {
				return invalid
			}
			if k != "directory" && k != "display-name" && !graphRegisterID.MatchString(v) {
				return invalid
			}
			values[k] = v
			return nil
		})
	}
	if fs.Parse(args) != nil || fs.NArg() != 0 || len(values) != len(keys) {
		return invalid
	}
	reg, err := openGraphRegistration(values["directory"])
	if err != nil {
		return err
	}
	defer reg.client.CloseIdleConnections()
	if reg.tenant != values["tenant-id"] {
		return errors.New("directory tenant mismatch")
	}
	if op == "create-saml-application" || op == "rename-saml-application" {
		name := values["display-name"]
		if !utf8.ValidString(name) || strings.TrimSpace(name) != name || utf8.RuneCountInString(name) > 128 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return invalid
		}
		if op == "rename-saml-application" {
			return reg.renameSAML(ctx, values["application-object-id"], values["app-id"], values["principal-id"], name)
		}
		return reg.createSAML(ctx, name, output)
	}
	resource, subject, role := values["principal-id"], values["subject"], values["app-role-id"]
	path := "/v1.0/servicePrincipals/" + resource + "/appRoleAssignedTo"
	grant := map[string]string{"principalId": subject, "resourceId": resource, "appRoleId": role}
	var result struct{ ID, PrincipalID, ResourceID, AppRoleID string }
	if !reg.request(ctx, "POST", path, reg.admin, grant, 201, &result) || !graphRegisterID.MatchString(result.ID) ||
		result.PrincipalID != subject || result.ResourceID != resource || result.AppRoleID != role {
		return errors.New("directory user assignment failed")
	}
	return json.NewEncoder(output).Encode(map[string]string{"assignmentId": result.ID})
}

func (r *graphRegistration) createSAML(ctx context.Context, name string, output io.Writer) (err error) {
	const instantiate = "/v1.0/applicationTemplates/8adf8e6e-67b2-4cf2-a259-e3dc5476c621/instantiate"
	var pair struct {
		Application      struct{ ID, AppID string }
		ServicePrincipal struct {
			ID, AppID string
			AppRoles  []struct {
				ID        string
				IsEnabled bool
			}
		}
	}
	if !r.request(ctx, "POST", instantiate, r.admin, map[string]string{"displayName": name}, 201, &pair) || !graphRegisterID.MatchString(pair.Application.ID) {
		return errors.New("directory template creation failed")
	}
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if !r.request(cleanup, "DELETE", "/v1.0/applications/"+pair.Application.ID, r.admin, nil, 204, nil) {
				err = errors.Join(err, errors.New("directory application cleanup failed"))
			}
		}
	}()
	sp := pair.ServicePrincipal
	if !graphRegisterID.MatchString(sp.ID) || !graphRegisterID.MatchString(sp.AppID) || sp.AppID != pair.Application.AppID || len(sp.AppRoles) != 1 || !sp.AppRoles[0].IsEnabled || !graphRegisterID.MatchString(sp.AppRoles[0].ID) {
		return errors.New("unexpected directory template response")
	}
	path := "/v1.0/servicePrincipals/" + sp.ID
	config := map[string]any{"preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true}
	var pin struct{ Thumbprint string }
	var view struct {
		PreferredTokenSigningKeyThumbprint, PreferredSingleSignOnMode string
		AppRoleAssignmentRequired                                     bool
	}
	if !r.request(ctx, "PATCH", path, r.admin, config, 204, nil) ||
		!r.request(ctx, "POST", path+"/addTokenSigningCertificate", r.admin, map[string]string{"displayName": "CN=" + name}, 200, &pin) || pin.Thumbprint == "" ||
		!r.request(ctx, "PATCH", path, r.admin, map[string]string{"preferredTokenSigningKeyThumbprint": pin.Thumbprint}, 204, nil) ||
		!r.request(ctx, "GET", path+"?$select=preferredTokenSigningKeyThumbprint,preferredSingleSignOnMode,appRoleAssignmentRequired", r.admin, nil, 200, &view) ||
		view.PreferredTokenSigningKeyThumbprint != pin.Thumbprint || view.PreferredSingleSignOnMode != "saml" || !view.AppRoleAssignmentRequired {
		return errors.New("directory SAML configuration or readback failed")
	}
	return json.NewEncoder(output).Encode(map[string]string{"tenantId": r.tenant, "applicationObjectId": pair.Application.ID, "appId": sp.AppID, "principalId": sp.ID, "appRoleId": sp.AppRoles[0].ID})
}

// The target comes solely from the operator's immutable registration receipt.
// Names are not unique in Graph. Check discovery before and after the write,
// but never use its first match to choose an object or a signing authority.
func (r *graphRegistration) renameSAML(ctx context.Context, objectID, appID, principalID, name string) error {
	const apps = "/v1.0/applications"
	const principals = "/v1.0/servicePrincipals"
	type resource struct{ ID, AppID, DisplayName, ApplicationTemplateID string }
	var app resource
	var sp struct{ Value []resource }
	if !r.request(ctx, "GET", apps+"/"+objectID+"?$select=id,appId,applicationTemplateId,displayName", r.admin, nil, 200, &app) ||
		app.ID != objectID || app.AppID != appID || app.ApplicationTemplateID != "8adf8e6e-67b2-4cf2-a259-e3dc5476c621" ||
		!r.request(ctx, "GET", principals+"?$filter="+url.QueryEscape("appId eq '"+appID+"'")+"&$select=id,appId", r.admin, nil, 200, &sp) ||
		len(sp.Value) != 1 || sp.Value[0].ID != principalID || sp.Value[0].AppID != appID {
		return errors.New("directory application identity mismatch")
	}
	path := apps + "?$filter=" + url.QueryEscape("displayName eq '"+strings.ReplaceAll(name, "'", "''")+"'") + "&$select=id,appId,displayName"
	verify := func(allowEmpty bool) bool {
		var matches struct{ Value []resource }
		if !r.request(ctx, "GET", path, r.admin, nil, 200, &matches) || matches.Value == nil {
			return false
		}
		return (allowEmpty && len(matches.Value) == 0) || (len(matches.Value) == 1 && matches.Value[0].ID == objectID && matches.Value[0].AppID == appID && matches.Value[0].DisplayName == name)
	}
	if !verify(app.DisplayName != name) || (app.DisplayName != name && !r.request(ctx, "PATCH", apps+"/"+objectID, r.admin, map[string]string{"displayName": name}, 204, nil)) || !verify(false) {
		return errors.New("directory application name is ambiguous or could not be verified")
	}
	return nil
}
