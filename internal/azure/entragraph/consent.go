package entragraph

import "net/http"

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
	{"Group.ReadWrite.All", func(g *grant) { g.groups = true }, func(a *application) { a.groupGrant = id() }},
	{"Policy.ReadWrite.ApplicationConfiguration", func(g *grant) { g.policy = PolicyReadWriteApplicationConfiguration }, func(a *application) {
		a.policyGrant, a.policyPermission = id(), PolicyReadWriteApplicationConfiguration
	}},
}

// withConsent finds the fewest permissions with which the directory does not
// refuse the request. A refused request has changed nothing, so it can be
// repeated. No request needs more than two permissions.
func (d *Directory) withConsent(w http.ResponseWriter, r *http.Request, path, media string, body []byte, g grant) {
	serve := func(w http.ResponseWriter, g grant) { d.operate(w, r, path, media, body, g, false) }
	first := &answer{header: http.Header{}}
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
				second := &answer{header: http.Header{}}
				if serve(second, trial); second.status == http.StatusForbidden {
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
				second.send(w)
				return
			}
		}
	}
	first.send(w)
}
