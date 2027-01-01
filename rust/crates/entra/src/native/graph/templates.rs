//! Enterprise applications from the template for applications that are not in
//! the gallery. It is the only template of this directory.
use super::{
    State,
    answer::{ABSENT, Answer, FULL, Fields, INVALID, Outcome, Role, UNAVAILABLE, correct, created},
    applications::App,
    json::object,
    principals,
    settings::patch_application,
};
use tenka_sim_rules::{
    entra::directory::{MAX_APPLICATIONS, TEMPLATE},
    policy::equal_fold,
};

pub(super) fn role(id: &str) -> Role {
    Role {
        id: id.into(),
        display_name: "msiam_access",
        description: "msiam_access",
        origin: "Application",
        allowed_member_types: ["User"],
        is_enabled: true,
        value: None,
    }
}

impl State {
    /// Creates both objects at once. The template gives neither credentials nor
    /// a permission of Graph.
    pub(super) fn instantiate(&mut self, path: &str, body: &str) -> Outcome {
        let parts: Vec<_> = path.split('/').collect();
        if !matches!(parts[..], [_, template, _] if equal_fold(template, TEMPLATE)) {
            return Err(ABSENT);
        }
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
            principal: Some(self.id()?),
            role: Some(self.id()?),
            ..App::default()
        };
        let fields = Fields::from([
            ("application", app.application_fields(None).into()),
            ("servicePrincipal", principals::fields(&app, None).into()),
        ]);
        self.save(app)?;
        created(fields)
    }

    /// Keeps the same object, assignment, policy and signing key across a
    /// change.
    pub(super) fn update_application(&mut self, object: &str, body: &str) -> Outcome {
        let app = self.apps.get(object).filter(|app| app.role.is_some());
        let mut app = app.ok_or(ABSENT)?.clone();
        patch_application(body, &mut app.name, &mut app.settings)?;
        if self.identifier_taken(&app) {
            return Err(correct(
                "Another object with the same value for property identifierUris already exists.",
            ));
        }
        self.save(app)?;
        Ok(Answer::DONE)
    }

    /// An identifier URI names one application of the directory.
    pub(super) fn identifier_taken(&self, candidate: &App) -> bool {
        self.apps.values().any(|app| {
            let taken = &app.settings.identifiers;
            let wanted = &candidate.settings.identifiers;
            app.id != candidate.id && wanted.iter().any(|uri| taken.contains(uri))
        })
    }

    /// Readers see a change only after the database has accepted it for this
    /// owner.
    pub(super) fn save(&mut self, app: App) -> Result<(), super::Refusal> {
        if let Some(store) = &self.store
            && !store.save(&app, &self.names.tenant)
        {
            return Err(UNAVAILABLE);
        }
        self.apps.insert(app.id.clone(), app);
        Ok(())
    }
}
