package aws

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// SDKIdentity is established only by verified local SigV4 credentials. These
// credentials have no authority in real AWS or in a different simulator process.
type SDKIdentity struct {
	Principal, ARN, Account, UserID string
	Expires                         time.Time
}

type STSSessionRequest struct {
	Principal, RoleARN, RoleID, SessionName string
	Duration                                time.Duration
	Validate                                func(context.Context) error
	Snapshot                                func(context.Context) (core.Policy, error)
}

type STSCredentials struct {
	AccessKeyID, SecretAccessKey, SessionToken string
	Expiration                                 time.Time
}

type sdkSession struct {
	credentials STSCredentials
	identity    SDKIdentity
	validate    func(context.Context) error
	snapshot    func(context.Context) (core.Policy, error)
}

// STSAuthority owns ephemeral credentials. It never persists or logs secrets.
// Restart invalidates sessions; the operator's existing private token file can
// be configured as AWS_SECRET_ACCESS_KEY with AWS_ACCESS_KEY_ID=TCSIMOPERATOR.
type STSAuthority struct {
	mu       sync.Mutex
	operator string
	sessions map[string]sdkSession
	registry map[[32]byte]registryGrant
	now      func() time.Time
}

func NewSTSAuthority(operatorToken string) *STSAuthority {
	return NewSTSAuthorityWithClock(operatorToken, time.Now)
}

// NewSTSAuthorityWithClock uses the same clock for SDK sessions and registry passwords.
func NewSTSAuthorityWithClock(operatorToken string, now func() time.Time) *STSAuthority {
	return &STSAuthority{operator: operatorToken, sessions: map[string]sdkSession{}, now: now}
}

type stsAuthorityContextKey struct{}
type sdkIdentityContextKey struct{}
type sdkPolicyContextKey struct{}
type sdkSessionKeyContextKey struct{}
type consoleParameterBoundaryKey struct{}
type consoleParameterBoundary struct {
	name, region, arn string
}

func SDKPolicyFromContext(ctx context.Context) (core.Policy, bool) {
	p, ok := ctx.Value(sdkPolicyContextKey{}).(core.Policy)
	return p, ok
}

// boundConsole reports whether a browser session is bound to one SSM parameter,
// one instance or CloudShell. It may reach no other service.
func boundConsole(ctx context.Context) bool {
	_, parameter := ctx.Value(consoleParameterBoundaryKey{}).(consoleParameterBoundary)
	_, instance := ctx.Value(consoleInstanceBoundaryKey{}).(consoleInstanceBoundary)
	shell, _ := ctx.Value(consoleShellBoundaryKey{}).(bool)
	return parameter || instance || shell
}

// sdkDecision consumes the policy from the same snapshot as role-generation validation.
func (g *Gateway) sdkDecision(r *http.Request, principal, action, resource string) (string, error) {
	return g.sdkDecisionKnown(r, principal, action, resource, nil)
}

// sdkDecisionKnown is for a handler that knows condition keys of the request, or
// that the request does not have them. See core.EvaluateKnown.
func (g *Gateway) sdkDecisionKnown(r *http.Request, principal, action, resource string, values core.PolicyContext, absent ...string) (string, error) {
	// An instance console session reaches EC2 discovery and the terminal store
	// through their own checks; it never obtains a generic native decision.
	if _, ok := r.Context().Value(consoleInstanceBoundaryKey{}).(consoleInstanceBoundary); ok {
		return "implicitDeny", nil
	}
	if shell, _ := r.Context().Value(consoleShellBoundaryKey{}).(bool); shell {
		return "implicitDeny", nil
	}
	if resourceLimit, ok := r.Context().Value(consoleParameterBoundaryKey{}).(consoleParameterBoundary); ok {
		if resource != resourceLimit.arn || (action != "ssm:GetParameter" && action != "ssm:PutParameter") {
			return "implicitDeny", nil
		}
	}
	values = withCaller(r.Context(), values)
	if p, ok := SDKPolicyFromContext(r.Context()); ok {
		return core.EvaluateKnown(p, action, resource, values, absent...), nil
	}
	return g.Identities.DecisionKnown(r.Context(), principal, action, resource, values, absent...)
}

// SessionDecision decides for handlers that know only a principal name, such as
// the catalog services. A verified role session keeps the policy that was read
// together with its role generation, so a role that is replaced under the same
// name while the request runs cannot decide it.
func SessionDecision(identities *core.Identities) func(ctx context.Context, principal, action, resource string) (string, error) {
	return func(ctx context.Context, principal, action, resource string) (string, error) {
		if caller, ok := SDKIdentityFromContext(ctx); ok && caller.Principal == principal {
			if policy, ok := SDKPolicyFromContext(ctx); ok {
				return core.Evaluate(policy, action, resource), nil
			}
		}
		return identities.DecisionContext(ctx, principal, action, resource)
	}
}

// TaggedDecision is SessionDecision for a resource whose tags are known.
func TaggedDecision(identities *core.Identities) func(ctx context.Context, principal, action, resource string, tags map[string]string) (string, error) {
	return func(ctx context.Context, principal, action, resource string, tags map[string]string) (string, error) {
		service, _, _ := strings.Cut(action, ":")
		values := core.PolicyContext{}
		for key, value := range tags {
			values["aws:ResourceTag/"+key] = value
			values[service+":ResourceTag/"+key] = value
		}
		absent := []string{"aws:ResourceTag/", service + ":ResourceTag/"}
		if caller, ok := SDKIdentityFromContext(ctx); ok && caller.Principal == principal {
			if policy, ok := SDKPolicyFromContext(ctx); ok {
				return core.EvaluateKnown(policy, action, resource, withCaller(ctx, values), absent...), nil
			}
		}
		return identities.DecisionKnown(ctx, principal, action, resource, values, absent...)
	}
}

func STSAuthorityFromContext(ctx context.Context) (*STSAuthority, bool) {
	a, ok := ctx.Value(stsAuthorityContextKey{}).(*STSAuthority)
	return a, ok && a != nil
}

func SDKIdentityFromContext(ctx context.Context) (SDKIdentity, bool) {
	i, ok := ctx.Value(sdkIdentityContextKey{}).(SDKIdentity)
	return i, ok && i.Principal != ""
}

func randomCredential(bytes int) string {
	b := make([]byte, bytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (a *STSAuthority) Issue(input STSSessionRequest) (STSCredentials, error) {
	return a.IssueContext(context.Background(), input)
}

func (a *STSAuthority) IssueContext(ctx context.Context, input STSSessionRequest) (STSCredentials, error) {
	if err := ctx.Err(); err != nil {
		return STSCredentials{}, err
	}
	if input.Principal == "" || input.Principal == core.Administrator || input.RoleID == "" || input.RoleARN == "" || input.SessionName == "" || input.Validate == nil || input.Snapshot == nil || input.Duration < 15*time.Minute || input.Duration > 12*time.Hour {
		return STSCredentials{}, fmt.Errorf("invalid local role session")
	}
	if err := input.Validate(ctx); err != nil {
		return STSCredentials{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if err := a.room(now); err != nil {
		return STSCredentials{}, err
	}
	credentials := newSTSCredentials(now.Add(input.Duration))
	identity := SDKIdentity{Principal: input.Principal, ARN: "arn:aws:sts::000000000000:assumed-role/" + input.Principal + "/" + input.SessionName, Account: "000000000000", UserID: input.RoleID + ":" + input.SessionName, Expires: credentials.Expiration}
	// This check under the lock is the issuance decision. Later cancellation does not revoke an issued session.
	if err := ctx.Err(); err != nil {
		return STSCredentials{}, err
	}
	a.sessions[credentials.AccessKeyID] = sdkSession{credentials, identity, input.Validate, input.Snapshot}
	return credentials, nil
}

func newSTSCredentials(expires time.Time) STSCredentials {
	return STSCredentials{"TCSIMASIA" + randomCredential(16), randomCredential(32), randomCredential(32), expires}
}

// room forgets the sessions that expired and refuses one more than the limit. The
// caller holds a.mu.
func (a *STSAuthority) room(now time.Time) error {
	for key, session := range a.sessions {
		if !now.Before(session.credentials.Expiration) {
			delete(a.sessions, key)
		}
	}
	if len(a.sessions) >= 1000 {
		return fmt.Errorf("local STS session limit reached")
	}
	return nil
}

// lookup returns the live session of a local access key, or the operator's own
// credentials, when token is the session token that belongs to the key.
func (a *STSAuthority) lookup(key, token string) (sdkSession, time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if key == "TCSIMOPERATOR" {
		if token != "" {
			return sdkSession{}, now, fmt.Errorf("%w: operator credentials cannot carry a session token", errLocalKey)
		}
		// A synthetic operator account is deliberately distinct from the fixed local
		// resource account, matching the host's cross-account deployment boundary.
		return sdkSession{credentials: STSCredentials{SecretAccessKey: a.operator}, identity: SDKIdentity{Principal: core.Administrator, ARN: "arn:aws:iam::999999999999:root", Account: "999999999999", UserID: core.Administrator}}, now, nil
	}
	session, ok := a.sessions[key]
	if !ok || !now.Before(session.credentials.Expiration) {
		delete(a.sessions, key)
		return sdkSession{}, now, errLocalKey
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(session.credentials.SessionToken)) != 1 {
		return sdkSession{}, now, fmt.Errorf("%w: invalid local session token", errLocalKey)
	}
	return session, now, nil
}

// AuthenticateMQTT verifies the query signature of an MQTT over WebSocket
// upgrade, the one request AWS documents a presigned URL for that this
// simulator accepts. The connection outlives the request, so its context
// carries the check that repeats expiry, role generation and policy.
func (a *STSAuthority) AuthenticateMQTT(r *http.Request) (*http.Request, SDKIdentity, error) {
	signature, query, err := parseMQTTSignature(r)
	if err != nil {
		return nil, SDKIdentity{}, err
	}
	session, now, err := a.lookup(signature.key, query.Get("X-Amz-Security-Token"))
	if err != nil {
		return nil, SDKIdentity{}, err
	}
	if err := verifyMQTTSignature(r, signature, query, session.credentials.SecretAccessKey, now); err != nil {
		return nil, SDKIdentity{}, err
	}
	ctx, err := a.live(r.Context(), signature.key, session.identity)
	if err != nil {
		return nil, SDKIdentity{}, err
	}
	return r.Clone(ctx), session.identity, nil
}

// live returns the context of a connection that a verified key opened. It
// carries the check that repeats expiry, role generation and policy.
func (a *STSAuthority) live(ctx context.Context, key string, identity SDKIdentity) (context.Context, error) {
	check := func(ctx context.Context) (context.Context, error) { return ctx, nil }
	if key != "TCSIMOPERATOR" {
		caller := ssmSessionCaller{authority: a, key: key, identity: identity}
		check = func(ctx context.Context) (context.Context, error) {
			policy, err := caller.snapshot(ctx)
			return context.WithValue(ctx, sdkPolicyContextKey{}, policy), err
		}
	}
	ctx, err := check(context.WithValue(ctx, sdkIdentityContextKey{}, identity))
	if err != nil {
		return nil, err
	}
	return provider.WithLiveCredential(ctx, check), nil
}

// Authenticate verifies a header-signed native request, then binds its immutable
// credential identity. Query/presigned authentication is intentionally refused;
// AuthenticateMQTT and AuthenticateKubernetes hold the exceptions.
// The returned cloned request omits the now-verified session token so legacy
// service adapters cannot misinterpret it as an unverified real AWS credential.
func (a *STSAuthority) Authenticate(r *http.Request) (*http.Request, SDKIdentity, error) {
	return a.AuthenticateRouted(r, nil)
}

func (a *STSAuthority) AuthenticateRouted(r *http.Request, routes *ServiceRoutes) (*http.Request, SDKIdentity, error) {
	signature, err := parseRequestSignature(r, routes)
	if err != nil {
		return nil, SDKIdentity{}, err
	}
	session, now, err := a.lookup(signature.key, r.Header.Get("X-Amz-Security-Token"))
	if err != nil {
		return nil, SDKIdentity{}, err
	}
	identity, validate, snapshot := session.identity, session.validate, session.snapshot
	if err := verifyRequestSignature(r, signature, session.credentials.SecretAccessKey, now, routes); err != nil {
		return nil, SDKIdentity{}, err
	}
	if validate != nil {
		if err := validate(r.Context()); err != nil {
			return nil, SDKIdentity{}, roleSessionError(err)
		}
	}
	ctx := context.WithValue(r.Context(), stsAuthorityContextKey{}, a)
	if routes.enabled(signature.service) {
		if routes.delegated(signature.service) && signature.key != "TCSIMOPERATOR" {
			return nil, SDKIdentity{}, errRoleDelegated
		}
		ctx = context.WithValue(ctx, routedSignatureKey{}, signature)
	}
	ctx = context.WithValue(ctx, sdkSessionKeyContextKey{}, signature.key)
	ctx = context.WithValue(ctx, sdkIdentityContextKey{}, identity)
	if snapshot != nil {
		policy, err := snapshot(r.Context())
		if err != nil {
			return nil, SDKIdentity{}, roleSessionError(err)
		}
		ctx = context.WithValue(ctx, sdkPolicyContextKey{}, policy)
	}
	// Receiving the signed body and reading state can span the credential deadline.
	finished := a.now()
	stamp, _ := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if stamp.Before(finished.Add(-5*time.Minute)) || stamp.After(finished.Add(5*time.Minute)) {
		return nil, SDKIdentity{}, fmt.Errorf("%w: local signature expired during authentication", errStaleSigned)
	}
	if !identity.Expires.IsZero() && !finished.Before(identity.Expires) {
		return nil, SDKIdentity{}, fmt.Errorf("%w: local session expired", errLocalKey)
	}
	clone := s3PathStyle(r.Clone(ctx))
	clone.Header.Del("X-Amz-Security-Token")
	return clone, identity, nil
}

// roleSessionError keeps a role that was deleted or replaced, which ends its
// sessions, apart from stored state that could not be read. That cause goes to
// the log here and into no answer.
func roleSessionError(err error) error {
	if refused := (ssmFailure{}); errors.As(err, &refused) || errors.Is(err, errRoleReplaced) {
		return fmt.Errorf("%w: local role session is no longer valid", errLocalKey)
	}
	slog.Error("the role of a local session could not be read", "error", err)
	return errSessionState
}

// ConsoleBinding retains only an internal session reference, never an operator
// credential. Every use repeats expiry, role generation and policy validation.
func (a *STSAuthority) ConsoleBinding(r *http.Request, region, parameter string) (func(*http.Request) (*http.Request, SDKIdentity, error), error) {
	key, ok := r.Context().Value(sdkSessionKeyContextKey{}).(string)
	authority, _ := STSAuthorityFromContext(r.Context())
	if !ok || key == "TCSIMOPERATOR" || authority != a {
		return nil, fmt.Errorf("participant STS session required")
	}
	return func(request *http.Request) (*http.Request, SDKIdentity, error) {
		a.mu.Lock()
		session, exists := a.sessions[key]
		valid := exists && a.now().Before(session.credentials.Expiration)
		a.mu.Unlock()
		if !valid {
			return nil, SDKIdentity{}, fmt.Errorf("session expired")
		}
		if err := session.validate(request.Context()); err != nil {
			return nil, SDKIdentity{}, err
		}
		policy, err := session.snapshot(request.Context())
		if err != nil {
			return nil, SDKIdentity{}, err
		}
		if !a.now().Before(session.credentials.Expiration) {
			return nil, SDKIdentity{}, fmt.Errorf("session expired")
		}
		ctx := context.WithValue(request.Context(), sdkIdentityContextKey{}, session.identity)
		ctx = context.WithValue(ctx, sdkPolicyContextKey{}, policy)
		ctx = context.WithValue(ctx, consoleParameterBoundaryKey{}, consoleParameterBoundary{name: parameter, region: region, arn: "arn:aws:ssm:" + region + ":000000000000:parameter/" + strings.TrimPrefix(parameter, "/")})
		// No STS authority or native signing key is granted to a browser.
		return request.Clone(ctx), session.identity, nil
	}, nil
}
