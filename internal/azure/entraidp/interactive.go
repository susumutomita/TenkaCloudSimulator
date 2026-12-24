package entraidp

import (
	"crypto/sha256"
	"errors"
	"time"
)

// InteractiveLifetime caps a development run. Requests, assertions and
// sign-out sessions retain their normal, much shorter validity periods.
const InteractiveLifetime = 8 * time.Hour

const maxInteractiveSessions = 8

// InteractiveOptions is supplied by the trusted launcher. The application
// origin is only used for a link back to the registered application's home.
type InteractiveOptions struct {
	ApplicationOrigin string
	ParallelSignIns   bool
}

type interactiveLogin struct {
	publish  func(string) error
	requests map[string]time.Time
	sessions map[string]*logoutSession
}

// NewInteractive keeps one local directory and one enrolled SP for repeated
// sign-ins. The launcher publishes each fresh code privately before the form
// is served. The callback runs under the fixture lock and must not re-enter it.
func NewInteractive(config Config, publish func(string) error) (*Fixture, error) {
	return NewInteractiveWithOptions(config, publish, InteractiveOptions{})
}

// NewInteractiveWithOptions keeps the ordinary single-session behavior
// unless the launcher explicitly enables independent signed sign-ins.
func NewInteractiveWithOptions(config Config, publish func(string) error, options InteractiveOptions) (*Fixture, error) {
	if config.ServiceProvider.LogoutACS == "" || publish == nil {
		return nil, errors.New("interactive sign-in requires an enrolled logout endpoint and a private code publisher")
	}
	if options.ApplicationOrigin != "" {
		if _, err := exactLoopbackURL(options.ApplicationOrigin, false); err != nil || options.ApplicationOrigin == config.Origin {
			return nil, errors.New("interactive application requires a separate local HTTPS origin")
		}
	}
	mode := &interactiveLogin{publish: publish, requests: make(map[string]time.Time)}
	if options.ParallelSignIns {
		mode.sessions = make(map[string]*logoutSession)
	}
	f, _, err := newFixture(config, mode)
	if err != nil {
		return nil, err
	}
	f.view = f.newInteractiveView(config.ServiceProvider, options)
	return f, nil
}

// beginInteractive is called under f.mu after validating the signed request.
// A new form retires an abandoned one. Issued sessions stay independent.
func (f *Fixture) beginInteractive(id string, expires, now time.Time) bool {
	if f.attempts >= maxCodeAttempts || f.logoutSession != nil && now.Before(f.logoutSession.until) {
		return false
	}
	mode := f.interactive
	for index, session := range mode.sessions {
		if !now.Before(session.until) {
			delete(mode.sessions, index)
		}
	}
	if len(mode.sessions) >= maxInteractiveSessions {
		return false
	}
	for request, until := range mode.requests {
		if !now.Before(until) {
			delete(mode.requests, request)
		}
	}
	if _, duplicate := mode.requests[id]; duplicate || len(mode.requests) >= 64 {
		return false
	}
	mode.requests[id] = expires
	clear(f.pending)
	f.logoutSession = nil
	f.used = true
	f.bootstrapDigest = [sha256.Size]byte{}
	code := randomOpaque()
	if mode.publish(code) != nil {
		return false
	}
	f.bootstrapDigest = sha256.Sum256([]byte(code))
	f.used = false
	return true
}

// PrepareInteractive publishes the signing pin before the SP is provisioned.
// Only the holder of the returned function can bind the SP, exactly once.
// Until enrollment even a correctly signed request cannot start a flow.
func PrepareInteractive(origin string, publish func(string) error) (*Fixture, func(ServiceProvider) error, error) {
	return prepareInteractive(origin, publish, nil)
}

// PrepareInteractiveUser serves the user of a local directory, so that a person
// has one address in every local application. The fixture keeps its own issuer
// and signing key.
func PrepareInteractiveUser(origin string, publish func(string) error, tenant, user string) (*Fixture, func(ServiceProvider) error, error) {
	return prepareInteractive(origin, publish, knownUser{tenant, user})
}

// knownUser names the user of a fixture that has no access to a directory.
type knownUser struct{ tenant, user string }

// PrepareDirectoryInteractive requires a live, explicitly bound resource.
// No standalone signing material is generated if the directory is unavailable.
func PrepareDirectoryInteractive(origin string, publish func(string) error, access DirectoryAccess) (*Fixture, func(ServiceProvider) error, error) {
	if access == nil {
		return nil, nil, errors.New("missing directory access")
	}
	return prepareInteractive(origin, publish, access)
}

func prepareInteractive(origin string, publish func(string) error, subject any) (*Fixture, func(ServiceProvider) error, error) {
	if publish == nil {
		return nil, nil, errors.New("missing private login code publisher")
	}
	mode := &interactiveLogin{publish: publish, requests: make(map[string]time.Time), sessions: make(map[string]*logoutSession)}
	access, _ := subject.(DirectoryAccess)
	known, _ := subject.(knownUser)
	f, _, err := prepareFixture(origin, true, true, mode, access, known)
	if err != nil {
		return nil, nil, err
	}
	enroll := func(sp ServiceProvider) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.current(time.Now()) || f.acs != "" || sp.LogoutACS == "" {
			return errors.New("registration requires an active unbound identity provider and signed logout")
		}
		if err := f.bind(sp); err != nil {
			return err
		}
		f.view = f.newInteractiveView(sp, InteractiveOptions{ParallelSignIns: true})
		return nil
	}
	return f, enroll, nil
}
