package provider

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CredentialRole describes how the local host authenticated a request. It is not
// a provider data-plane permission or an authenticated cloud IAM role.
type CredentialRole string

const (
	CredentialOperator    CredentialRole = "operator"
	CredentialParticipant CredentialRole = "participant"
)

// Actor separates the authenticated local identity from the selected exercise
// identity. It contains no credential, token fingerprint or tenant assertion.
// A trusted provider adapter must separately bind its configured environment.
type Actor struct {
	CredentialIdentity string
	ExerciseIdentity   string
	CredentialRole     CredentialRole
}

type actorContextKey struct{}

func validActor(a Actor) bool {
	identity := func(value string) bool {
		return value != "" && utf8.ValidString(value) && len(value) <= 1024 && strings.TrimSpace(value) == value &&
			!strings.ContainsFunc(value, unicode.IsControl)
	}
	if !identity(a.CredentialIdentity) || !identity(a.ExerciseIdentity) {
		return false
	}
	switch a.CredentialRole {
	case CredentialOperator:
		return true
	case CredentialParticipant:
		return a.CredentialIdentity == a.ExerciseIdentity
	default:
		return false
	}
}

// WithActor is a trusted in-process adapter seam, never an HTTP authentication
// mechanism. The value is copied. Invalid input shadows any previous actor so a
// caller cannot accidentally retain an earlier authority after failed mapping.
// Like context.WithValue, it requires a non-nil parent context.
func WithActor(ctx context.Context, actor Actor) context.Context {
	return context.WithValue(ctx, actorContextKey{}, actor)
}

// ActorFromContext fails closed for missing, malformed or unsupported actors.
// It never reads headers, applies an administrator default or grants permissions.
func ActorFromContext(ctx context.Context) (Actor, bool) {
	if ctx == nil {
		return Actor{}, false
	}
	actor, ok := ctx.Value(actorContextKey{}).(Actor)
	if !ok || !validActor(actor) {
		return Actor{}, false
	}
	return actor, true
}

type liveCredentialKey struct{}

// WithLiveCredential attaches the check that a connection outliving its request
// repeats before each use. The check returns the context to use the credential
// with now, or an error once it expired or was revoked. Like WithActor it is a
// trusted in-process seam and carries no credential.
func WithLiveCredential(ctx context.Context, check func(context.Context) (context.Context, error)) context.Context {
	return context.WithValue(ctx, liveCredentialKey{}, check)
}

// LiveCredential repeats the check attached to ctx. A request without one was
// admitted without a credential, so nothing of it can expire.
func LiveCredential(ctx context.Context) (context.Context, error) {
	if check, ok := ctx.Value(liveCredentialKey{}).(func(context.Context) (context.Context, error)); ok {
		return check(ctx)
	}
	return ctx, nil
}
