package entragraph

import (
	"bytes"
	"net/http"
)

// ConsentTo lets an application use a permission that its registration did not
// ask for. A real tenant answers 403 until an administrator consents. Here the
// directory consents itself when a request needs it, and calls report with the
// name of the application and of the permission. Without this call, the
// directory refuses such requests, too.
func (d *Directory) ConsentTo(report func(application, permission string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.consent = report
}

// furtherPermissions are the ones that an operator can add to a registration.
var furtherPermissions = []struct {
	name   string
	give   func(*grant)
	record func(*application)
}{
	{"Application.ReadWrite.All", func(g *grant) { g.permission = writeApplications }, func(a *application) { a.permission = writeApplications }},
	{"AppRoleAssignment.ReadWrite.All", func(g *grant) { g.assign = true }, func(a *application) { a.assignmentGrant = id() }},
	{"User.Read.All", func(g *grant) { g.users = true }, func(a *application) { a.userGrant = id() }},
	{"User.Invite.All", func(g *grant) { g.invite = true }, func(a *application) { a.inviteGrant = id() }},
	{"Organization.Read.All", func(g *grant) { g.organization = true }, func(a *application) { a.organizationGrant = id() }},
	{"Policy.ReadWrite.ApplicationConfiguration", func(g *grant) { g.policy = PolicyReadWriteApplicationConfiguration }, func(a *application) {
		a.policyGrant, a.policyPermission = id(), PolicyReadWriteApplicationConfiguration
	}},
}

// withConsent finds the fewest permissions with which the directory does not
// refuse the request. A refused request has changed nothing, so it can be
// repeated. No request needs more than two permissions.
func (d *Directory) withConsent(w http.ResponseWriter, r *http.Request, path, media string, body []byte, g grant) {
	serve := func(w http.ResponseWriter, g grant) { d.operate(w, r, path, media, body, g, false) }
	first := &heldAnswer{header: w.Header()}
	serve(first, g)
	app := d.apps[g.client]
	if first.status != http.StatusForbidden || app == nil {
		first.send(w)
		return
	}
	for _, two := range []bool{false, true} {
		for i, one := range furtherPermissions {
			for j, other := range furtherPermissions {
				if two != (i < j) || !two && i != j {
					continue
				}
				trial := g
				one.give(&trial)
				other.give(&trial)
				answer := &heldAnswer{header: http.Header{}}
				if serve(answer, trial); answer.status == http.StatusForbidden {
					continue
				}
				one.record(app)
				d.consent(app.Name, one.name)
				if two {
					other.record(app)
					d.consent(app.Name, other.name)
				}
				for key, held := range d.grants {
					if held.client == g.client {
						one.give(&held)
						other.give(&held)
						d.grants[key] = held
					}
				}
				clear(w.Header())
				for name, values := range answer.header {
					w.Header()[name] = values
				}
				answer.send(w)
				return
			}
		}
	}
	first.send(w)
}

// heldAnswer keeps an answer until it is certain.
type heldAnswer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (h *heldAnswer) Header() http.Header { return h.header }

func (h *heldAnswer) WriteHeader(status int) {
	if h.status == 0 {
		h.status = status
	}
}

func (h *heldAnswer) Write(data []byte) (int, error) {
	h.WriteHeader(http.StatusOK)
	return h.body.Write(data)
}

func (h *heldAnswer) send(w http.ResponseWriter) {
	if h.status != 0 {
		w.WriteHeader(h.status)
	}
	_, _ = w.Write(h.body.Bytes())
}
