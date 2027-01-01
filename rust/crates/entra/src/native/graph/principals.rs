//! Service principals and the assignments of both directions.
use super::{
    Names, State,
    answer::{ABSENT, Fields, INVALID, Outcome, ok, page},
    applications::{App, Permit, selectable},
    query::{Options, Selection},
    users::USER_NAME,
};

const SELECTABLE: [&str; 7] = [
    "keyCredentials",
    "preferredSingleSignOnMode",
    "appRoleAssignmentRequired",
    "preferredTokenSigningKeyThumbprint",
    "replyUrls",
    "loginUrl",
    "servicePrincipalNames",
];

/// Only directory attributes. Neither credentials nor the object ID of the
/// registration belong on the service principal.
pub(super) fn fields(app: &App, selected: Option<&Selection>) -> Fields {
    let mut fields = app.directory_fields(app.principal.as_deref().unwrap_or_default());
    if app.role.is_some() || selected.is_some() {
        super::settings::principal_fields(&app.settings, &app.client, &mut fields);
    }
    if app.saml {
        fields.insert("preferredSingleSignOnMode", "saml".into());
    }
    if app.required {
        fields.insert("appRoleAssignmentRequired", true.into());
    }
    app.project(fields, selected)
}

/// A permission of Graph that the principal holds.
pub(super) fn permit(principal: &str, permit: &Permit, names: &Names) -> Fields {
    Fields::from([
        ("id", (&permit.id).into()),
        ("appRoleId", permit.permission.id().into()),
        ("resourceId", (&names.graph).into()),
        ("principalId", principal.into()),
    ])
}

/// The assignment of the user to an application, if there is one.
pub(super) fn user_assignment(app: &App, user: &str) -> Option<Fields> {
    Some(Fields::from([
        ("id", app.assignment.as_ref()?.into()),
        ("resourceId", app.principal.as_ref()?.into()),
        ("resourceDisplayName", (&app.name).into()),
        ("appRoleId", app.role.as_ref()?.into()),
        ("principalId", user.into()),
        ("principalDisplayName", USER_NAME.into()),
        ("principalType", "User".into()),
    ]))
}

impl State {
    pub(super) fn principal(&self, id: &str) -> Option<&App> {
        self.apps
            .values()
            .find(|app| app.principal.as_deref() == Some(id))
    }
    pub(super) fn principal_mut(&mut self, id: &str) -> Option<&mut App> {
        self.apps
            .values_mut()
            .find(|app| app.principal.as_deref() == Some(id))
    }

    /// `parts` follow the name of the collection in the path.
    pub(super) fn read_principals(&self, parts: &[&str], query: &str) -> Outcome {
        let options =
            |collection| Options::parse(query, collection, &selectable(&SELECTABLE)).ok_or(INVALID);
        match parts {
            [] => self.list_principals(&options(true)?),
            ["", ..] => Err(ABSENT),
            [id] => {
                let options = options(false)?;
                let app = self.principal(id).ok_or(ABSENT)?;
                ok(principal(app, options.selected.as_ref(), true))
            }
            [id, list @ ("appRoleAssignedTo" | "appRoleAssignments")] => {
                if !query.is_empty() {
                    return Err(INVALID);
                }
                let app = self.principal(id).ok_or(ABSENT)?;
                page(if *list == "appRoleAssignedTo" {
                    user_assignment(app, &self.names.user).into_iter().collect()
                } else {
                    let held = app.permits.values();
                    held.map(|held| permit(id, held, &self.names)).collect()
                })
            }
            _ => Err(ABSENT),
        }
    }

    fn list_principals(&self, options: &Options) -> Outcome {
        let mut found: Vec<_> = self
            .apps
            .values()
            .filter(|app| app.principal.is_some() && options.matches(&app.client, &app.name))
            .collect();
        found.sort_by_key(|app| &app.principal);
        let rows = found.into_iter();
        page(
            rows.map(|app| principal(app, options.selected.as_ref(), false))
                .collect(),
        )
    }
}

/// The public data of a certificate appears only on a single object.
fn principal(app: &App, selected: Option<&Selection>, single: bool) -> Fields {
    let mut fields = fields(app, selected);
    if selected.is_some_and(|fields| fields.contains("keyCredentials")) {
        let keys = app
            .certificates
            .iter()
            .flat_map(|c| [c.fields(false, false), c.fields(true, single)]);
        fields.insert("keyCredentials", keys.collect());
    }
    fields
}
