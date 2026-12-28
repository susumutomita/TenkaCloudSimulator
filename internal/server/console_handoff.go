package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

type consoleScopeKey struct{}

type managedInventoryHandler struct {
	http.Handler
	commands *aws.SSMCommandAPI
}
type consoleScope struct {
	ParameterName       string `json:"parameterName,omitempty"`
	InventoryInstanceID string `json:"inventoryInstanceId,omitempty"`
	InstanceID          string `json:"instanceId,omitempty"`
	CloudShell          bool   `json:"cloudShell,omitempty"`
	Region              string `json:"region"`
}

var consoleInstancePattern = regexp.MustCompile(`^i-[a-f0-9]{8,32}$`)
var consoleParameterPattern = regexp.MustCompile(`^/?[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)

func consoleScopeFromRequest(r *http.Request) any { return r.Context().Value(consoleScopeKey{}) }

// Only the Access wrapper sets this response marker. Request headers cannot
// make an unauthenticated embedding advertise an authority it does not provide.
func addConsoleHandoffCapabilities(w http.ResponseWriter, r *http.Request, inventory, shell bool, capabilities map[string]any) map[string]any {
	if w.Header().Get("X-Simulator-Authentication") == "required" {
		services := []string{"ssm-parameter", "ec2-instance"}
		if inventory {
			services = append(services, "ssm-inventory")
		}
		if shell {
			services = append(services, "cloudshell")
		}
		capabilities["consoleHandoff"] = map[string]any{"version": 1, "services": services}
		// Native SigV4 is verified by the same Access wrapper; an embedding without it has none.
		capabilities["nativeSdk"] = map[string]any{"version": 1, "services": aws.NativeSDKServices}
		if scope := consoleScopeFromRequest(r); scope != nil {
			capabilities["consoleScope"] = scope
			if services, ok := capabilities["services"].(map[string]any); ok && shell {
				services["cloudshell"] = map[string]any{"console": true}
			}
		}
	}
	return capabilities
}

type consoleHandoff struct {
	// ctx ends an open terminal with the sign-in of the browser.
	ctx         context.Context
	cancel      context.CancelFunc
	scope       consoleScope
	expires     time.Time
	destination string
	bind        func(*http.Request) (*http.Request, aws.SDKIdentity, error)
	shell       func(r *http.Request, alive context.Context) *http.Request
}

// A handoff is a short-lived, one-use reference to the original STS session.
// It cannot create an independent credential or choose an operator identity.
func (a *Access) issueConsoleHandoff(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	// Each handoff retains just one explicit service and target.
	var input struct {
		ParameterName, InstanceId, InventoryInstanceId *string
		CloudShell                                     bool
		Region                                         string
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	d.DisallowUnknownFields()
	regionOK := false
	if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF {
		http.Error(w, "Invalid console destination", 400)
		return
	}
	count := 0
	for _, target := range []*string{input.ParameterName, input.InstanceId, input.InventoryInstanceId} {
		if target != nil {
			count++
		}
	}
	if input.CloudShell {
		count++
	}
	if count != 1 {
		http.Error(w, "Invalid console destination", 400)
		return
	}
	for _, region := range aws.Regions {
		regionOK = regionOK || region == input.Region
	}
	var scope consoleScope
	var bind func(*http.Request) (*http.Request, aws.SDKIdentity, error)
	var err error
	if input.CloudShell {
		if !regionOK {
			http.Error(w, "Invalid console destination", 400)
			return
		}
		scope = consoleScope{CloudShell: true, Region: input.Region}
		bind, err = a.sdk.ConsoleShellBinding(r, input.Region)
	} else if input.InventoryInstanceId != nil {
		runtime, ok := a.next.(*managedInventoryHandler)
		if !ok || !regionOK || !consoleInstancePattern.MatchString(*input.InventoryInstanceId) {
			http.Error(w, "Managed inventory destination unavailable", 400)
			return
		}
		scope = consoleScope{InventoryInstanceID: *input.InventoryInstanceId, Region: input.Region}
		bind, err = runtime.commands.InventoryConsoleBinding(r, a.sdk, input.Region, *input.InventoryInstanceId)
	} else if input.InstanceId != nil {
		if !regionOK || !consoleInstancePattern.MatchString(*input.InstanceId) {
			http.Error(w, "Invalid console destination", 400)
			return
		}
		scope = consoleScope{InstanceID: *input.InstanceId, Region: input.Region}
		bind, err = a.sdk.ConsoleInstanceBinding(r, input.Region, *input.InstanceId)
	} else {
		if !regionOK || !consoleParameterPattern.MatchString(*input.ParameterName) || len(*input.ParameterName) > 1011 {
			http.Error(w, "Invalid console destination", 400)
			return
		}
		scope = consoleScope{ParameterName: *input.ParameterName, Region: input.Region}
		bind, err = a.sdk.ConsoleBinding(r, input.Region, *input.ParameterName)
	}
	if err != nil {
		http.Error(w, "Participant STS credentials required", 403)
		return
	}
	_, identity, err := bind(r)
	if err != nil {
		http.Error(w, "Invalid participant session", 401)
		return
	}
	// As on every page of the AWS console, CloudShell is there beside the destination.
	// It acts only as the role that signed this request.
	shell, err := a.sdk.CloudShellBinding(r, input.Region)
	if err != nil {
		http.Error(w, "Participant STS credentials required", 403)
		return
	}
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	code := hex.EncodeToString(random)
	now := a.now()
	expires := now.Add(60 * time.Second)
	if identity.Expires.Before(expires) {
		expires = identity.Expires
	}
	// Sign-in starts at the neutral console home. The scoped resource remains
	// discoverable, but its value is read only after explicit user navigation.
	destination := "/_simulator/console/#/home?" + url.Values{"region": {input.Region}}.Encode()
	if scope.InventoryInstanceID != "" {
		destination = "/_simulator/console/#/ssm-inventory?" + url.Values{"region": {input.Region}}.Encode()
	}
	if scope.CloudShell {
		destination = "/_simulator/console/#/cloudshell?" + url.Values{"region": {input.Region}}.Encode()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneConsoleSessions(now)
	if len(a.handoffs) >= 1000 {
		http.Error(w, "Console-handoff limit reached", 429)
		return
	}
	a.handoffs[sha256.Sum256([]byte(code))] = consoleHandoff{expires: expires, destination: destination, bind: bind, shell: shell, scope: scope}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"Code": code, "ExpiresAt": expires.Format(time.RFC3339)})
}

// Caller holds a.mu.
func (a *Access) pruneConsoleSessions(now time.Time) {
	for key, s := range a.handoffs {
		if !now.Before(s.expires) {
			delete(a.handoffs, key)
		}
	}
	for key, s := range a.boundBrowsers {
		if !now.Before(s.expires) {
			s.cancel() // Also for a longer sign-in that this one replaced.
			delete(a.boundBrowsers, key)
		}
	}
	for key, s := range a.browsers {
		if !now.Before(s.expires) {
			delete(a.browsers, key)
		}
	}
}

func (a *Access) redeemConsoleHandoff(w http.ResponseWriter, r *http.Request) {
	if len(r.PostForm) != 1 || len(r.PostForm["handoff"]) != 1 || r.URL.RawQuery != "" {
		http.Error(w, "Invalid handoff request", 400)
		return
	}
	code := r.PostForm.Get("handoff")
	if len(code) != 64 {
		http.Error(w, "Invalid or expired handoff", 401)
		return
	}
	key := sha256.Sum256([]byte(code))
	a.mu.Lock()
	handoff, ok := a.handoffs[key]
	delete(a.handoffs, key) // Atomic consumption; every failed redemption requires a new handoff.
	a.mu.Unlock()
	if !ok || !a.now().Before(handoff.expires) {
		http.Error(w, "Invalid or expired handoff", 401)
		return
	}
	_, identity, err := handoff.bind(r)
	if err != nil {
		http.Error(w, "Invalid or expired participant session", 401)
		return
	}
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	token := hex.EncodeToString(random)
	// The sign-in lasts as long as the session that issued the code, as a console
	// sign-in of an AWS federation does. Each request checks that session again.
	expires := identity.Expires
	a.mu.Lock()
	a.pruneConsoleSessions(a.now())
	oldHash := [32]byte{}
	if c, e := r.Cookie(a.cookie); e == nil {
		oldHash = sha256.Sum256([]byte(c.Value))
	}
	_, oldLegacy := a.browsers[oldHash]
	_, oldBound := a.boundBrowsers[oldHash]
	if len(a.browsers)+len(a.boundBrowsers) >= 1000 && !oldLegacy && !oldBound {
		a.mu.Unlock()
		http.Error(w, "Browser-session limit reached", 429)
		return
	}
	handoff.expires = expires
	handoff.ctx, handoff.cancel = context.WithDeadline(context.Background(), expires)
	// A new sign-in of the browser leaves a terminal in another tab open. The end of
	// the new one, by sign-out or in time, ends it too.
	if old, ok := a.boundBrowsers[oldHash]; ok {
		context.AfterFunc(handoff.ctx, old.cancel)
	}
	delete(a.browsers, oldHash)
	delete(a.boundBrowsers, oldHash)
	a.boundBrowsers[sha256.Sum256([]byte(token))] = handoff
	a.mu.Unlock()
	http.SetCookie(w, a.browserCookie(r, token, expires))
	if r.Header.Get("Accept") == "application/json" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"Destination": handoff.destination})
		return
	}
	http.Redirect(w, r, handoff.destination, http.StatusSeeOther)
}

func (a *Access) consoleBrowserRequest(r *http.Request, token string) (*http.Request, string, bool, bool) {
	key := sha256.Sum256([]byte(token))
	a.mu.Lock()
	session, exists := a.boundBrowsers[key]
	a.mu.Unlock()
	if !exists {
		return r, "", false, false
	}
	if !a.now().Before(session.expires) {
		session.cancel()
		a.mu.Lock()
		delete(a.boundBrowsers, key)
		a.mu.Unlock()
		return r, "", false, true
	}
	request, identity, err := session.bind(r)
	if err != nil {
		return r, "", false, true
	}
	// Native STS credentials have a deliberately bounded service surface. Browser
	// redemption cannot widen it to legacy identity APIs or other cloud providers.
	// The embedded reference is static documentation, not an API grant. Its
	// same-origin request client still passes through the scoped native checks.
	allowed := r.Method == "GET" && (r.URL.Path == "/_simulator/v1/capabilities" || strings.HasPrefix(r.URL.Path, "/_simulator/console/") || strings.HasPrefix(r.URL.Path, "/_simulator/docs/"))
	if cloudShellRequestAllowed(r) {
		allowed = true
	} else if session.scope.CloudShell {
		// Nothing more: the AWS CLI in the shell signs its own requests.
	} else if session.scope.InventoryInstanceID != "" {
		allowed = allowed || inventoryConsoleRequestAllowed(r, session.scope.Region)
	} else if session.scope.InstanceID != "" {
		allowed = allowed || instanceConsoleRequestAllowed(r)
	} else {
		nativeHeaders := r.Header.Get("Authorization") == "" && r.Header.Get("X-Amz-Security-Token") == "" && (r.Header.Get("X-Simulator-Service") == "" || r.Header.Get("X-Simulator-Service") == "ssm")
		for _, name := range []string{"Content-Type", "X-Amz-Target", "X-Simulator-Service", "X-Simulator-Region", "X-Simulator-Principal"} {
			nativeHeaders = nativeHeaders && len(r.Header.Values(name)) <= 1
		}
		allowed = allowed || (nativeHeaders && r.URL.RawPath == "" && r.Method == "POST" && r.URL.Path == "/" && r.URL.RawQuery == "" && r.Header.Get("Content-Type") == "application/x-amz-json-1.1" && (r.Header.Get("X-Amz-Target") == "AmazonSSM.GetParameter" || r.Header.Get("X-Amz-Target") == "AmazonSSM.PutParameter"))
	}
	if !allowed {
		return r, identity.Principal, false, true
	}
	request = request.WithContext(context.WithValue(request.Context(), consoleScopeKey{}, session.scope))
	shell := strings.HasPrefix(r.URL.Path, cloudShellPath)
	if session.scope.InstanceID != "" || shell {
		ctx, cancel := context.WithCancel(request.Context())
		stop := context.AfterFunc(session.ctx, cancel)
		context.AfterFunc(ctx, func() { stop() }) // The server ends ctx with the request.
		request = request.WithContext(ctx)
	}
	if shell {
		request = session.shell(request, session.ctx)
	}
	if session.scope.InstanceID != "" {
		// The terminal handler accepts only this Access-created target; the
		// original participant session and boundary are enforced again by the store.
		request = request.WithContext(context.WithValue(request.Context(), terminalScopeKey{}, terminalScope{Target: session.scope.InstanceID, Region: session.scope.Region}))
	}
	return request, identity.Principal, true, true
}

// instanceConsoleRequestAllowed lists the only non-static requests an instance
// console session may make: EC2 discovery (filtered server-side to the bound
// instance) and the existing terminal routes.
func instanceConsoleRequestAllowed(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-Amz-Security-Token") != "" || r.URL.RawQuery != "" {
		return false
	}
	for _, name := range []string{"Content-Type", "X-Amz-Target", "X-Simulator-Service", "X-Simulator-Region", "X-Simulator-Principal"} {
		if len(r.Header.Values(name)) > 1 {
			return false
		}
	}
	path := r.URL.Path
	switch {
	case r.Method == "POST" && path == "/":
		return r.URL.RawPath == "" && r.Header.Get("X-Simulator-Service") == "ec2" && r.Header.Get("X-Amz-Target") == "" && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
	case r.Method == "POST" && path == "/_simulator/v1/terminal-control":
		return r.URL.RawPath == ""
	case r.Method == "GET" && path == "/_simulator/v1/terminal-readiness":
		return r.URL.RawPath == ""
	case r.Method == "GET" && strings.HasPrefix(path, "/_simulator/v1/terminal-channel/"):
		return r.Header.Get("Origin") != ""
	}
	return false
}

func inventoryConsoleRequestAllowed(r *http.Request, region string) bool {
	if r.Method != "POST" || r.URL.Path != "/" || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
		return false
	}
	target := r.Header.Get("X-Amz-Target")
	if target != "AmazonSSM.PutInventory" && target != "AmazonSSM.ListInventoryEntries" {
		return false
	}
	for _, k := range []string{"Content-Type", "X-Amz-Target", "X-Simulator-Service", "X-Simulator-Region"} {
		if len(r.Header.Values(k)) > 1 {
			return false
		}
	}
	for _, k := range []string{"Authorization", "X-Amz-Security-Token", "X-Simulator-Token", "X-Simulator-Principal"} {
		if len(r.Header.Values(k)) != 0 {
			return false
		}
	}
	return (r.Header.Get("X-Simulator-Service") == "" || r.Header.Get("X-Simulator-Service") == "ssm") && (r.Header.Get("X-Simulator-Region") == "" || r.Header.Get("X-Simulator-Region") == region)
}
