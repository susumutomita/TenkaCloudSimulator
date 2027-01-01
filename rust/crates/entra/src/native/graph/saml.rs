//! Single sign-on: the settings of a service principal, the assignment of the
//! user, and what the identity provider gets from the directory.
use super::{
    Directory, State,
    answer::{ABSENT, Answer, DENIED, INVALID, Outcome, Refusal, UNAVAILABLE, correct, created},
    applications::App,
    certificates::{self, Certificate},
    json::{field, members, object},
    operations::Caller,
    principals::user_assignment,
    settings::{check_replies, invalid, patch_login, unsupported, update},
    wire::{Call, JSON},
};
use crate::{
    Application, Applications, Certified, DirectoryAccess, Signer, claims::Mapping,
    signing::Unavailable,
};
use std::sync::Arc;
use tenka_sim_rules::{
    entra::{directory, permissions::Permission},
    policy::equal_fold,
};

/// A change of a service principal.
enum Change {
    Certificate,
    Settings,
    Assign,
    Revoke(String),
}

impl State {
    /// Whether the user signs in to an application.
    fn assigned(&self, app: &App) -> bool {
        directory::signs_in(app.saml, app.required, app.assignment.is_some()) && self.current()
    }

    /// The claims of the attached policy. Nobody signs in with the claims of a
    /// policy that does not exist.
    fn mapping(&self, app: &App) -> Option<Mapping> {
        match &app.policy {
            Some(id) => self.policies.get(id).map(|policy| policy.mapping),
            None => Some(Mapping::default()),
        }
    }

    /// Changes one enterprise application. An outgoing assignment of a
    /// permission of Graph stays with the operator.
    pub(super) fn service_operation(&mut self, call: &Call, caller: Caller) -> Option<Outcome> {
        let (id, change) = self.change(call)?;
        Some(self.change_principal(&id, change, call, caller))
    }

    fn change(&self, call: &Call) -> Option<(String, Change)> {
        let parts: Vec<_> = call.path.split('/').collect();
        let ["servicePrincipals", id, ref rest @ ..] = parts[..] else {
            return None;
        };
        let change = match (call.method.as_str(), rest) {
            ("POST", ["addTokenSigningCertificate"]) => Change::Certificate,
            ("PATCH", []) => Change::Settings,
            ("POST", ["appRoleAssignedTo"]) => Change::Assign,
            ("POST", ["appRoleAssignments"]) if self.assigns_user(call.body) => Change::Assign,
            ("DELETE", ["appRoleAssignedTo", assignment]) => Change::Revoke((*assignment).into()),
            _ => return None,
        };
        (!id.is_empty()).then(|| (id.into(), change))
    }

    /// Tells an assignment of the user from a permission of Graph for the
    /// service principal itself.
    fn assigns_user(&self, body: &str) -> bool {
        members(body).is_some_and(|values| {
            values.field("principalType") == "User"
                || values.field("principalId") == self.names.user
        })
    }

    fn change_principal(
        &mut self,
        id: &str,
        change: Change,
        call: &Call,
        caller: Caller,
    ) -> Outcome {
        let revoke = matches!(change, Change::Revoke(_));
        let needed = match change {
            Change::Certificate | Change::Settings => Permission::WriteApplications,
            Change::Assign | Change::Revoke(_) => Permission::AssignRoles,
        };
        if !caller.may(needed) {
            return Err(DENIED);
        }
        if !call.query.is_empty()
            || !revoke && call.media != JSON
            || revoke && !call.body.is_empty()
        {
            return Err(INVALID);
        }
        let app = self.principal(id).filter(|app| app.role.is_some());
        let mut app = app.ok_or(ABSENT)?.clone();
        let mut answer = Answer::DONE;
        match change {
            Change::Certificate => return self.issue_certificate(id, call.body),
            Change::Settings => patch_principal(&mut app, call.body, self.now())?,
            Change::Assign => {
                self.check_assignment(&app, call.body)?;
                app.assignment = Some(self.id()?);
                let fields = user_assignment(&app, &self.names.user).ok_or(UNAVAILABLE)?;
                answer = created(fields)?;
            }
            Change::Revoke(assignment) => {
                if app.assignment.as_ref() != Some(&assignment) {
                    return Err(ABSENT);
                }
                app.assignment = None;
            }
        }
        self.save(app)?;
        Ok(answer)
    }

    fn check_assignment(&self, app: &App, body: &str) -> Result<(), Refusal> {
        let values = object(body, &["principalId", "resourceId", "appRoleId"]).or_else(|| {
            object(
                body,
                &["principalId", "principalType", "resourceId", "appRoleId"],
            )
            .filter(|values| values.field("principalType") == "User")
        });
        values
            .filter(|values| {
                values.field("principalId") == self.names.user
                    && Some(values.field("resourceId")) == app.principal
                    && Some(values.field("appRoleId")) == app.role
            })
            .ok_or(INVALID)?;
        if app.assignment.is_some() {
            return Err(correct(
                "Permission being assigned already exists on the object",
            ));
        }
        Ok(())
    }
}

/// Applies an update of a service principal to a copy. This directory supports
/// only SAML with a required assignment. It never accepts another mode or a
/// sign-in without the check.
/// https://learn.microsoft.com/graph/api/serviceprincipal-update
fn patch_principal(app: &mut App, body: &str, now: i128) -> Result<(), Refusal> {
    for (name, value) in update(body)?.iter() {
        let valid = match name {
            "preferredSingleSignOnMode" => {
                app.saml = true;
                field(value) == "saml"
            }
            "appRoleAssignmentRequired" => {
                app.required = true;
                value == "true"
            }
            "preferredTokenSigningKeyThumbprint" => certificates::select(app, &field(value), now),
            "replyUrls" => {
                check_replies(value, &app.settings)?;
                true
            }
            "loginUrl" => {
                patch_login(value, &mut app.settings)?;
                true
            }
            _ => return Err(unsupported(name)),
        };
        if !valid {
            return Err(invalid(name));
        }
    }
    Ok(())
}

impl Directory {
    /// Binds the identity provider to one enterprise application, named by its
    /// service principal.
    pub fn bind_saml(self: &Arc<Self>, principal: &str) -> Result<SamlAccess, String> {
        let state = self.lock();
        let app = state.principal(principal).filter(|app| app.role.is_some());
        match app {
            Some(app) if state.current() => Ok(SamlAccess {
                directory: self.clone(),
                object: app.id.clone(),
                principal: principal.into(),
            }),
            _ => Err("unknown synthetic SAML application".into()),
        }
    }

    fn application(self: &Arc<Self>, matches: impl Fn(&App) -> bool) -> Option<Application> {
        let state = self.lock();
        let app = state
            .apps
            .values()
            .find(|app| app.role.is_some() && matches(app))?;
        if !state.current() {
            return None;
        }
        let mapping = state.mapping(app);
        let access = SamlAccess {
            directory: self.clone(),
            object: app.id.clone(),
            principal: app.principal.clone()?,
        };
        Some(Application {
            app_id: app.client.clone(),
            name: app.name.clone(),
            reply_urls: app.settings.redirects.clone(),
            assigned: mapping.is_some() && state.assigned(app),
            mapping: mapping.unwrap_or_default(),
            signing: access.certified(&state, app),
        })
    }
}

/// A read-only decision of the directory for one identity provider. It cannot
/// issue credentials or change the registration.
#[derive(Clone)]
pub struct SamlAccess {
    directory: Arc<Directory>,
    object: String,
    principal: String,
}

impl SamlAccess {
    fn app<'a>(&self, state: &'a State) -> Option<&'a App> {
        state
            .apps
            .get(&self.object)
            .filter(|app| app.principal.as_ref() == Some(&self.principal))
    }

    fn certified(&self, state: &State, app: &App) -> Option<Certified> {
        let pin = app.preferred.as_ref()?;
        (pin.valid(state.now()) && state.current()).then(|| Certified {
            certificate: pin.der.clone(),
            signer: Arc::new(BoundSigner {
                access: self.clone(),
                pin: pin.clone(),
            }),
        })
    }
}

impl DirectoryAccess for SamlAccess {
    fn subject(&self) -> (String, String) {
        self.directory.subject()
    }

    fn assertion_mapping(&self, tenant: &str, user: &str) -> Option<Mapping> {
        let state = self.directory.lock();
        let names = &state.names;
        let app = self
            .app(&state)
            .filter(|_| tenant == names.tenant && user == names.user)?;
        state.mapping(app).filter(|_| state.assigned(app))
    }

    fn signing_certificate(&self) -> Result<Certified, Unavailable> {
        let state = self.directory.lock();
        self.app(&state)
            .and_then(|app| self.certified(&state, app))
            .ok_or(Unavailable::Authority)
    }
}

/// Asks the directory again before every signature. A change of the
/// certificate or of the access of the user retires it. The private key never
/// leaves it.
struct BoundSigner {
    access: SamlAccess,
    pin: Arc<Certificate>,
}

impl Signer for BoundSigner {
    fn public(&self) -> Vec<u8> {
        self.pin.key.public_der()
    }

    fn sign(&self, message: &[u8]) -> Result<Vec<u8>, Unavailable> {
        let state = self.access.directory.lock();
        let selected = |app: &&App| {
            let preferred = app.preferred.as_ref();
            preferred.is_some_and(|preferred| Arc::ptr_eq(preferred, &self.pin))
        };
        self.access
            .app(&state)
            .filter(selected)
            .filter(|app| self.pin.valid(state.now()) && state.assigned(app))
            .ok_or(Unavailable::Authority)?;
        self.pin.key.sign_sha256(message)
    }
}

/// Every enterprise application of a directory.
pub struct Enterprise(pub Arc<Directory>);

impl Applications for Enterprise {
    fn subject(&self) -> (String, String) {
        self.0.subject()
    }
    fn by_client(&self, app_id: &str) -> Option<Application> {
        self.0.application(|app| equal_fold(&app.client, app_id))
    }
    fn by_identifier(&self, entity_id: &str) -> Option<Application> {
        self.0.application(|app| {
            let identifiers = &app.settings.identifiers;
            identifiers.iter().any(|uri| uri == entity_id)
        })
    }
}
