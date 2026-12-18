package cognitoidp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

const (
	nativeCreateIdentityProvider   = "CreateIdentityProvider"
	nativeDescribeIdentityProvider = "DescribeIdentityProvider"
	nativeUpdateIdentityProvider   = "UpdateIdentityProvider"
	nativeCreateUserPoolClient     = "CreateUserPoolClient"
	nativeDescribeUserPoolClient   = "DescribeUserPoolClient"
	nativeUpdateUserPoolClient     = "UpdateUserPoolClient"
)

var localFederationConfigOperations = [...]string{
	nativeCreateIdentityProvider, nativeDescribeIdentityProvider, nativeUpdateIdentityProvider,
	nativeCreateUserPoolClient, nativeDescribeUserPoolClient, nativeUpdateUserPoolClient,
}

// LocalFederationConfigOperations is the opt-in wire capability, not sign-in.
func LocalFederationConfigOperations() []string {
	return slices.Clone(localFederationConfigOperations[:])
}

func localFederationOperation(op string) bool {
	return slices.Contains(localFederationConfigOperations[:], op)
}

// Use the actual socket peer and the signed Host. Never recover either
// from proxy headers or accept browser-origin management on this opt-in path.
func directLocalFederationRequest(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !peer.Addr().IsLoopback() || peer.Port() == 0 {
		return false
	}
	var host netip.Addr
	if addrPort, err := netip.ParseAddrPort(r.Host); err == nil {
		if addrPort.Port() == 0 {
			return false
		}
		host = addrPort.Addr()
	} else {
		name, bracketed := r.Host, false
		if strings.HasPrefix(name, "[") && strings.HasSuffix(name, "]") {
			name, bracketed = name[1:len(name)-1], true
		}
		host, err = netip.ParseAddr(name)
		if err != nil || host.Is6() != bracketed {
			return false
		}
	}
	if !host.IsLoopback() || host.Zone() != "" || peer.Addr().Zone() != "" {
		return false
	}
	for name := range r.Header {
		key := strings.ToLower(name)
		if key == "origin" || key == "cookie" || key == "forwarded" ||
			strings.HasPrefix(key, "x-forwarded-") || strings.HasPrefix(key, "sec-fetch-") {
			return false
		}
	}
	return true
}

func serveLocalFederationConfig(w http.ResponseWriter, ctx context.Context, store *Store, scope Scope, actor Actor, authorize Authorize, op string, raw []byte) {
	maxFields := 8
	if op == nativeCreateUserPoolClient || op == nativeUpdateUserPoolClient {
		maxFields++ // The bounded complete profile can include LogoutURLs.
	}
	fields := boundedObjectFields(raw, maxFields)
	id := clientString(fields["UserPoolId"])
	if fields == nil || !scope.validPoolID(id) {
		operationError(w, errInvalid)
		return
	}
	if name, present := fields["ProviderName"]; present && !store.acceptsFederationProvider(clientString(name)) {
		operationError(w, errInvalid)
		return
	}
	p, err := newFederationPublisher(store, scope, actor, authorize)
	if err != nil {
		RejectAuthentication(w)
		return
	}
	var body any
	switch op {
	case nativeCreateIdentityProvider, nativeUpdateIdentityProvider:
		creating := op == nativeCreateIdentityProvider
		input, ok := wireFederationProvider(fields, creating)
		if !ok {
			operationError(w, errInvalid)
			return
		}
		var provider federationProvider
		if creating {
			provider, err = p.addProvider(ctx, id, input)
		} else {
			provider, err = p.acknowledgeProvider(ctx, id, input)
		}
		if err == nil {
			body = nativeProviderView(id, provider)
		}
	case nativeDescribeIdentityProvider:
		name := clientString(fields["ProviderName"])
		if !only(fields, "UserPoolId", "ProviderName") || !providerName(name) {
			operationError(w, errInvalid)
			return
		}
		var cfg federationConfig
		cfg, _, err = p.readConfiguration(ctx, id, federationSelection{provider: name})
		if err == nil {
			body = nativeProviderView(id, cfg.Providers[0])
		}
	case nativeCreateUserPoolClient:
		input, ok := wireFederationClient(fields)
		if !ok {
			operationError(w, errInvalid)
			return
		}
		var client federationClient
		client, err = p.addClient(ctx, id, input)
		if err == nil {
			body = nativeClientView(id, client)
		}
	case nativeDescribeUserPoolClient:
		client := clientString(fields["ClientId"])
		if !only(fields, "UserPoolId", "ClientId") || !validFederationClientID(client) {
			operationError(w, errInvalid)
			return
		}
		var cfg federationConfig
		cfg, _, err = p.readConfiguration(ctx, id, federationSelection{client: client})
		if err == nil {
			body = nativeClientView(id, cfg.Clients[0])
		}
	case nativeUpdateUserPoolClient:
		clientID := clientString(fields["ClientId"])
		if !only(fields, "UserPoolId", "ClientId", "ClientName", "CallbackURLs", "LogoutURLs", "SupportedIdentityProviders",
			"AllowedOAuthFlows", "AllowedOAuthScopes", "AllowedOAuthFlowsUserPoolClient") || !validFederationClientID(clientID) {
			operationError(w, errInvalid)
			return
		}
		// AWS Update is not a PATCH. Missing OAuth settings can reset them to
		// defaults that this local hosted profile cannot represent. Require a
		// complete profile with providers; an explicit empty list is Create-only.
		input, ok := wireFederationClientProfile(fields)
		if !ok || len(input.Providers) == 0 {
			operationError(w, errInvalid)
			return
		}
		var client federationClient
		client, err = p.updateClient(ctx, id, clientID, input)
		if err == nil {
			body = nativeClientView(id, client)
		}
	default:
		operationError(w, errInvalid)
		return
	}
	if err != nil {
		switch {
		case errors.Is(err, errFederationDenied):
			writeError(w, http.StatusForbidden, "AccessDeniedException", "Local IAM policy does not allow this user pool operation.")
		case errors.Is(err, errFederationNotFound):
			writeError(w, http.StatusBadRequest, "ResourceNotFoundException", "Configuration not found in the local user pool.")
		case errors.Is(err, errFederationDuplicate) && op == nativeCreateIdentityProvider:
			writeError(w, http.StatusBadRequest, "DuplicateProviderException", "Identity provider is already configured in the local user pool.")
		case errors.Is(err, errFederationLimit):
			writeError(w, http.StatusBadRequest, "LimitExceededException", "Local federation configuration limit reached.")
		default:
			operationError(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func wireFederationProvider(fields map[string]json.RawMessage, creating bool) (federationProviderInput, bool) {
	allowed := []string{"UserPoolId", "ProviderName", "ProviderDetails", "AttributeMapping"}
	if creating {
		allowed = append(allowed, "ProviderType")
		if clientString(fields["ProviderType"]) != "SAML" {
			return federationProviderInput{}, false
		}
	} else if fields["AttributeMapping"] == nil {
		// The local Update is a complete exact-profile acknowledgment, not
		// AWS's partial trust update. Even an empty mapping must be explicit.
		return federationProviderInput{}, false
	}
	details := boundedObjectFields(fields["ProviderDetails"], 3)
	metadata := clientString(details["MetadataFile"])
	if !only(fields, allowed...) || !only(details, "MetadataFile", "IDPInit", "IDPSignout") || metadata == "" {
		return federationProviderInput{}, false
	}
	if initiation, present := details["IDPInit"]; present && clientString(initiation) != "false" {
		return federationProviderInput{}, false
	}
	var signout bool
	if raw, present := details["IDPSignout"]; present {
		switch clientString(raw) {
		case "true":
			signout = true
		case "false":
		default:
			return federationProviderInput{}, false
		}
	}
	mapping, valid := wireFederationMappings(fields)
	return federationProviderInput{
		Name: clientString(fields["ProviderName"]), MetadataFile: metadata, Mapping: mapping, SignoutEnabled: signout,
	}, valid
}

func wireFederationMappings(fields map[string]json.RawMessage) (map[string]string, bool) {
	raw, present := fields["AttributeMapping"]
	if !present {
		return nil, true
	}
	object := boundedObjectFields(raw, maxFederationMapping)
	if object == nil {
		return nil, false
	}
	mapping := make(map[string]string, len(object))
	for key, raw := range object {
		if value := clientString(raw); value != "" {
			mapping[key] = value
		} else {
			return nil, false
		}
	}
	return mapping, validFederationMapping(mapping)
}

func wireFederationClient(fields map[string]json.RawMessage) (federationClientInput, bool) {
	if !only(fields, "UserPoolId", "ClientName", "CallbackURLs", "LogoutURLs", "SupportedIdentityProviders", "AllowedOAuthFlows",
		"AllowedOAuthScopes", "AllowedOAuthFlowsUserPoolClient", "GenerateSecret") {
		return federationClientInput{}, false
	}
	if secret, present := fields["GenerateSecret"]; present && string(secret) != "false" {
		return federationClientInput{}, false
	}
	return wireFederationClientProfile(fields)
}

func wireFederationClientProfile(fields map[string]json.RawMessage) (federationClientInput, bool) {
	if string(fields["AllowedOAuthFlowsUserPoolClient"]) != "true" {
		return federationClientInput{}, false
	}
	var flow []string
	input := federationClientInput{Name: clientString(fields["ClientName"])}
	for _, row := range []struct {
		field string
		dst   *[]string
	}{{"AllowedOAuthFlows", &flow}, {"CallbackURLs", &input.Callbacks},
		{"SupportedIdentityProviders", &input.Providers}, {"AllowedOAuthScopes", &input.Scopes}} {
		if json.Unmarshal(fields[row.field], row.dst) != nil {
			return federationClientInput{}, false
		}
	}
	if raw, present := fields["LogoutURLs"]; present {
		if json.Unmarshal(raw, &input.LogoutURLs) != nil || len(input.LogoutURLs) == 0 {
			return federationClientInput{}, false
		}
	}
	return input, len(flow) == 1 && flow[0] == "code" && input.valid()
}

// Only the fields supported by this bounded local profile are projected. Do
// not echo the raw XML, stored certificate bytes or internal revision values.
func nativeProviderView(id string, provider federationProvider) any {
	details := map[string]string{"SSORedirectBindingURI": provider.RedirectURL, "IDPInit": "false", "IDPSignout": "false"}
	if provider.SignoutURL != "" {
		details["IDPSignout"] = "true"
		details["SLORedirectBindingURI"] = provider.SignoutURL
	}
	view := map[string]any{"UserPoolId": id, "ProviderName": provider.Name, "ProviderType": "SAML", "ProviderDetails": details}
	if len(provider.Mapping) != 0 {
		view["AttributeMapping"] = provider.Mapping
	}
	return map[string]any{"IdentityProvider": view}
}

func nativeClientView(id string, client federationClient) any {
	view := map[string]any{
		"UserPoolId": id, "ClientName": client.Name, "ClientId": client.ID,
		"CallbackURLs": client.Callbacks, "SupportedIdentityProviders": client.Providers,
		"AllowedOAuthFlowsUserPoolClient": true, "AllowedOAuthFlows": []string{"code"},
		"AllowedOAuthScopes": client.Scopes,
	}
	if len(client.LogoutURLs) != 0 {
		view["LogoutURLs"] = client.LogoutURLs
	}
	return map[string]any{"UserPoolClient": view}
}
