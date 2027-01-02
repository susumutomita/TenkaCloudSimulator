//! Application registrations, their passwords and their Graph permissions.
use super::{
    Hash, State,
    answer::{
        ABSENT, Answer, CONFLICT, FULL, Fields, INVALID, Item, Outcome, UNAVAILABLE, created, ok,
        page,
    },
    certificates::Certificate,
    credential,
    json::object,
    principals,
    query::{Options, Selection},
    templates::role,
};
use regex::Regex;
use std::{
    collections::BTreeMap,
    sync::{Arc, LazyLock},
};
use tenka_sim_rules::entra::{
    directory::{self, MAX_APPLICATIONS, Settings},
    permissions::{Kind, Permission, grantable},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// A permission of Graph with the ID of its assignment.
#[derive(Clone)]
pub(super) struct Permit {
    pub permission: Permission,
    pub id: String,
}

impl Permit {
    pub fn renew(&mut self, permission: Permission, id: &str) {
        self.permission = permission;
        if permission.kind() != Kind::Applications {
            self.id = id.into();
        }
    }
}

#[derive(Clone)]
pub(super) struct Password {
    pub hash: Hash,
    /// What a reader sees of it.
    shown: Fields,
}

/// An application with its service principal. They share one ID for clients.
#[derive(Clone, Default)]
pub(super) struct App {
    pub id: String,
    pub client: String,
    pub name: String,
    /// The role for users. Only an application from the template has one.
    pub role: Option<String>,
    pub settings: Settings,
    pub saml: bool,
    /// Only assigned users sign in.
    pub required: bool,
    /// The ID of the user's assignment.
    pub assignment: Option<String>,
    pub certificates: Vec<Arc<Certificate>>,
    /// Every new selection has its own value, also of an earlier certificate.
    pub preferred: Option<Arc<Certificate>>,
    pub policy: Option<String>,
    pub principal: Option<String>,
    pub permits: BTreeMap<Kind, Permit>,
    pub password: Option<Password>,
}

const SHARED: [&str; 5] = [
    "id",
    "appId",
    "displayName",
    "applicationTemplateId",
    "appRoles",
];
const SELECTABLE: [&str; 5] = [
    "identifierUris",
    "groupMembershipClaims",
    "api",
    "web",
    "passwordCredentials",
];

impl App {
    /// What both objects of an application show. The caller chooses the object
    /// ID to expose.
    pub fn directory_fields(&self, id: &str) -> Fields {
        let mut fields = Fields::from([
            ("id", id.into()),
            ("appId", (&self.client).into()),
            ("displayName", (&self.name).into()),
        ]);
        if let Some(id) = &self.role {
            fields.insert("applicationTemplateId", directory::TEMPLATE.into());
            fields.insert("appRoles", Item::List(vec![Item::Role(role(id))]));
        }
        fields
    }

    /// The sign-on settings of a plain registration appear only when the
    /// caller selects them.
    pub fn application_fields(&self, selected: Option<&Selection>) -> Fields {
        let mut fields = self.directory_fields(&self.id);
        if self.role.is_some() || selected.is_some() {
            super::settings::application_fields(&self.settings, &mut fields);
        }
        if selected.is_some_and(|fields| fields.contains("passwordCredentials")) {
            let shown = self.password.iter().map(|password| password.shown.clone());
            fields.insert("passwordCredentials", shown.collect());
        }
        self.project(fields, selected)
    }

    /// Leaves the selected fields. One without a value is then visible, too.
    pub fn project(&self, mut fields: Fields, selected: Option<&Selection>) -> Fields {
        let Some(selected) = selected else {
            return fields;
        };
        let thumbprint = self.preferred.as_ref().map(|c| (&c.thumbprint).into());
        for (name, value) in [
            ("applicationTemplateId", Item::Null),
            ("appRoles", Item::List(Vec::new())),
            ("preferredSingleSignOnMode", Item::Null),
            ("appRoleAssignmentRequired", self.required.into()),
            (
                "preferredTokenSigningKeyThumbprint",
                thumbprint.unwrap_or(Item::Null),
            ),
        ] {
            fields.entry(name).or_insert(value);
        }
        fields.retain(|name, _| selected.contains(*name));
        fields
    }
}

/// Fields that one read can select.
pub(super) fn selectable(own: &[&'static str]) -> Vec<&'static str> {
    SHARED.iter().chain(own).copied().collect()
}

/// A time in whole seconds since 1970.
pub(super) fn timestamp(seconds: i128) -> Result<String, super::Refusal> {
    i64::try_from(seconds)
        .ok()
        .and_then(|seconds| OffsetDateTime::from_unix_timestamp(seconds).ok())
        .and_then(|time| time.format(&Rfc3339).ok())
        .ok_or(UNAVAILABLE)
}

/// The same time some years later. February 29 becomes March 1.
pub(super) fn years_later(nanos: i128, years: i32) -> Result<i128, super::Refusal> {
    let time = OffsetDateTime::from_unix_timestamp_nanos(nanos).map_err(|_| UNAVAILABLE)?;
    let year = time.year() + years;
    time.replace_year(year)
        .or_else(|_| (time + time::Duration::DAY).replace_year(year))
        .map(OffsetDateTime::unix_timestamp_nanos)
        .map_err(|_| UNAVAILABLE)
}

impl State {
    fn by_client(&self, client: &str) -> Option<&App> {
        self.apps.values().find(|app| app.client == client)
    }

    /// Reads applications and service principals. Both have a second name, the
    /// client ID.
    pub(super) fn read(&self, path: &str, query: &str) -> Outcome {
        static CLIENT: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^(applications|servicePrincipals)\(appId='([0-9a-fA-F-]{36})'\)(/.*)?$")
                .expect("valid pattern")
        });
        let mut path = path.to_owned();
        if let Some(named) = CLIENT.captures(&path) {
            let app = self
                .by_client(&named[2].to_ascii_lowercase())
                .ok_or(ABSENT)?;
            let key = match &named[1] {
                "servicePrincipals" => app.principal.as_ref().ok_or(ABSENT)?,
                _ => &app.id,
            };
            let rest = named.get(3).map_or("", |rest| rest.as_str());
            path = format!("{}/{key}{rest}", &named[1]);
        }
        let (collection, rest) = match path.split_once('/') {
            Some((collection, rest)) => (collection, Some(rest)),
            None => (path.as_str(), None),
        };
        match collection {
            "servicePrincipals" => {
                let parts: Vec<_> = path.split('/').skip(1).collect();
                self.read_principals(&parts, query)
            }
            "applications" => self.read_applications(rest, query),
            _ => Err(ABSENT),
        }
    }

    fn read_applications(&self, object: Option<&str>, query: &str) -> Outcome {
        let options =
            Options::parse(query, object.is_none(), &selectable(&SELECTABLE)).ok_or(INVALID)?;
        let fields = |app: &App| app.application_fields(options.selected.as_ref());
        match object {
            Some(id) => ok(fields(self.apps.get(id).ok_or(ABSENT)?)),
            None => page(
                self.apps
                    .values()
                    .filter(|app| options.matches(&app.client, &app.name))
                    .map(fields)
                    .collect(),
            ),
        }
    }

    pub(super) fn create(&mut self, path: &str, body: &str) -> Outcome {
        let parts: Vec<_> = path.split('/').collect();
        match parts[..] {
            ["applications"] => self.create_application(body),
            ["servicePrincipals"] => self.create_principal(body),
            ["applications", id, "addPassword"] if !id.is_empty() => self.add_password(id, body),
            ["servicePrincipals", id, "appRoleAssignments"] if !id.is_empty() => {
                self.grant_permission(id, body)
            }
            _ => Err(ABSENT),
        }
    }

    fn create_application(&mut self, body: &str) -> Outcome {
        let name = object(body, &["displayName"])
            .map(|values| values.field("displayName"))
            .filter(|name| !name.is_empty())
            .ok_or(INVALID)?;
        if self.apps.len() >= MAX_APPLICATIONS {
            return Err(FULL);
        }
        let app = App {
            id: self.id()?,
            client: self.id()?,
            name,
            ..App::default()
        };
        let fields = app.application_fields(None);
        self.apps.insert(app.id.clone(), app);
        created(fields)
    }

    fn create_principal(&mut self, body: &str) -> Outcome {
        let client = object(body, &["appId"]).ok_or(INVALID)?.field("appId");
        let id = self.id()?;
        let app = self
            .apps
            .values_mut()
            .find(|app| app.client == client)
            .ok_or(INVALID)?;
        if app.principal.is_some() {
            return Err(CONFLICT);
        }
        app.principal = Some(id);
        created(principals::fields(app, None))
    }

    fn add_password(&mut self, object_id: &str, body: &str) -> Outcome {
        let id = self.id()?;
        let now = self.now();
        let app = self.apps.get_mut(object_id).ok_or(ABSENT)?;
        let name = object(body, &["passwordCredential"])
            .and_then(|values| object(values.get("passwordCredential"), &["displayName"]))
            .map(|credential| credential.field("displayName"))
            .filter(|name| !name.is_empty())
            .ok_or(INVALID)?;
        if app.password.is_some() {
            return Err(CONFLICT);
        }
        let seconds = |nanos: i128| timestamp(nanos.div_euclid(1_000_000_000));
        let (secret, hash) = credential(&self.host)?;
        let shown = Fields::from([
            ("customKeyIdentifier", Item::Null),
            ("displayName", name.into()),
            ("hint", secret[..3].into()),
            ("keyId", id.into()),
            ("secretText", Item::Null),
            ("startDateTime", seconds(now)?.into()),
            ("endDateTime", seconds(years_later(now, 2)?)?.into()),
        ]);
        // Graph shows the secret only now.
        let mut fields = shown.clone();
        fields.insert("secretText", secret.into());
        app.password = Some(Password { hash, shown });
        ok(fields)
    }

    /// Grants a permission of Graph to a service principal.
    fn grant_permission(&mut self, principal: &str, body: &str) -> Outcome {
        let id = self.id()?;
        let permission = object(body, &["principalId", "resourceId", "appRoleId"])
            .filter(|values| {
                values.field("principalId") == principal
                    && values.field("resourceId") == self.names.graph
            })
            .and_then(|values| Permission::from_id(&values.field("appRoleId")))
            .ok_or(INVALID)?;
        let names = self.names.clone();
        let app = self.principal_mut(principal).ok_or(ABSENT)?;
        let held: Vec<_> = app.permits.keys().copied().collect();
        if !grantable(&held, permission) {
            return Err(CONFLICT);
        }
        let permit = Permit { permission, id };
        let fields = principals::permit(principal, &permit, &names);
        app.permits.insert(permission.kind(), permit);
        created(fields)
    }

    pub(super) fn delete_application(&mut self, object: &str) -> Outcome {
        let app = self.apps.get(object).ok_or(ABSENT)?;
        if app.role.is_some()
            && let Some(store) = &self.store
            && !store.erase(object, &self.names.tenant)
        {
            return Err(UNAVAILABLE);
        }
        self.apps.remove(object);
        self.sessions
            .retain(|_, session| session.application != object);
        Ok(Answer::DONE)
    }
}
