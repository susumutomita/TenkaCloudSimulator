package entraidp

import (
	"crypto/sha256"
	"errors"
	"time"
)

// InteractiveLifetime caps a development run. Requests, assertions and
// sign-out sessions retain their normal, much shorter validity periods.
const InteractiveLifetime = 8 * time.Hour

type interactiveLogin struct {
	publish  func(string) error
	requests map[string]time.Time
}

// NewInteractive keeps one local directory and one enrolled SP for repeated
// sign-ins. The launcher publishes each fresh code privately before the form
// is served. The callback runs under the fixture lock and must not re-enter it.
func NewInteractive(config Config, publish func(string) error) (*Fixture, error) {
	if config.ServiceProvider.LogoutACS == "" || publish == nil {
		return nil, errors.New("interactive sign-in requires an enrolled logout endpoint and a private code publisher")
	}
	f, _, err := newFixture(config, &interactiveLogin{publish: publish, requests: make(map[string]time.Time)})
	return f, err
}

// beginInteractive is called under f.mu after validating the signed request.
// A new form retires an abandoned one. A live session must first sign out.
func (f *Fixture) beginInteractive(id string, expires, now time.Time) bool {
	if f.attempts >= maxCodeAttempts || f.logoutSession != nil && now.Before(f.logoutSession.until) {
		return false
	}
	mode := f.interactive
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
