//! `entra-graph register-application`: a client of the directory with exactly
//! the permissions that the operator names, and its secret in a private file.
use super::{
    Result, Stop, also,
    client::{Connection, Input, is_name, private_directory},
    is_id, json_line,
    private::{PrivateDirectory, is_exact, split},
};
use serde::Deserialize;
use serde_json::json;
use std::collections::BTreeMap;
use tenka_sim_entra::graph;
use tenkacloud_simulator::Options;

/// The application roles to grant, in the order of the grants.
fn roles(options: &Options) -> Result<Vec<&'static str>> {
    let mut roles = Vec::new();
    // Each option takes the permissions of one kind.
    for (option, known, refused) in [
        (
            "policy-permission",
            &[
                ("Policy.Read.All", graph::POLICY_READ_ALL),
                (
                    "Policy.ReadWrite.ApplicationConfiguration",
                    graph::POLICY_READ_WRITE_APPLICATION_CONFIGURATION,
                ),
            ][..],
            "unsupported policy permission",
        ),
        (
            "user-permission",
            &[
                ("User.Read.All", graph::USER_READ_ALL),
                ("User.Invite.All", graph::USER_INVITE_ALL),
            ],
            "unsupported user permission",
        ),
        (
            "organization-permission",
            &[("Organization.Read.All", graph::ORGANIZATION_READ_ALL)],
            "unsupported organization permission",
        ),
        (
            "group-permission",
            &[("Group.ReadWrite.All", graph::GROUP_READ_WRITE_ALL)],
            "unsupported group permission",
        ),
    ] {
        for value in options.values(option) {
            let role = known.iter().find(|(name, _)| name == value);
            roles.push(role.ok_or(refused)?.1);
        }
    }
    let assignment = options.values("assignment-permission").first();
    if assignment.is_some() {
        roles.insert(0, graph::APP_ROLE_ASSIGNMENT_READ_WRITE_ALL);
    }
    let tenant = options.values("tenant-id").first();
    if roles.is_empty() == tenant.is_some()
        || tenant.is_some_and(|id| !is_id(id))
        || assignment.is_some_and(|name| name != "AppRoleAssignment.ReadWrite.All")
    {
        return Err("additional permissions require the matching directory tenant ID".into());
    }
    Ok(roles)
}

pub(super) async fn run(options: &Options, stop: &Stop) -> Result {
    let mut roles = roles(options)?;
    let name = options.get("display-name").unwrap_or_default();
    let output = options.get("output").unwrap_or_default();
    let permission = options.get("permission").unwrap_or_default();
    let role = graph::application_role_id(permission)
        .filter(|_| !options.malformed() && is_name(name, 256) && is_exact(output))
        .ok_or("expected a display name, an explicit supported application permission and absolute directory and output paths")?;
    roles.insert(0, role);
    stop.check()?;
    let (folder, file) = split(output);
    let folder = private_directory(folder)?;
    if !folder.is_free(file) {
        return Err("registration output must be a new file".into());
    }
    let directory = Connection::open(options.get("directory").unwrap_or_default(), stop)?;
    if options
        .values("tenant-id")
        .first()
        .is_some_and(|tenant| *tenant != directory.tenant)
    {
        return Err("registration tenant mismatch".into());
    }
    let created = json!({"displayName": name});
    let application: Application = directory
        .read(
            "POST",
            "/v1.0/applications",
            &directory.operator,
            Input::Json(created),
            201,
        )
        .await
        .filter(|application: &Application| is_id(&application.id))
        .ok_or("could not create synthetic Entra application")?;
    let registration = Registration {
        directory: &directory,
        application: &application,
        stop,
    };
    let result = registration.complete(name, &roles, &folder, file).await;
    if result.is_err() && !directory.remove_application(&application.id).await {
        return also(
            result,
            Err("synthetic Entra application cleanup failed".into()),
        );
    }
    result
}

#[derive(Default, Deserialize, PartialEq)]
#[serde(default, rename_all = "camelCase")]
struct Application {
    id: String,
    app_id: String,
    display_name: String,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Password {
    key_id: String,
    secret_text: String,
}

#[derive(Default, Deserialize)]
#[serde(default)]
struct Token {
    access_token: String,
    token_type: String,
}

#[derive(Deserialize)]
struct Grants {
    value: Vec<Grant>,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Grant {
    principal_id: String,
    resource_id: String,
    app_role_id: String,
}

struct Registration<'a> {
    directory: &'a Connection,
    application: &'a Application,
    stop: &'a Stop,
}

impl Registration<'_> {
    // The secret is only published after the client itself has used it.
    async fn complete(
        &self,
        name: &str,
        roles: &[&str],
        folder: &PrivateDirectory,
        file: &str,
    ) -> Result {
        let (directory, application) = (self.directory, self.application);
        if application.display_name != name || !is_id(&application.app_id) {
            return Err("invalid synthetic Entra application".into());
        }
        let principal = self.principal().await?;
        let assignments = format!("/v1.0/servicePrincipals/{principal}/appRoleAssignments");
        for role in roles {
            let grant =
                json!({"principalId": principal, "resourceId": directory.graph, "appRoleId": role});
            if !directory
                .done("POST", &assignments, Input::Json(grant), 201)
                .await
            {
                return Err("could not grant the requested application permission".into());
            }
        }
        let path = format!("/v1.0/applications/{}", application.id);
        let secret = self.password(&path, name).await?;
        let token = self.sign_in(&secret).await?;
        let current: Option<Application> = directory
            .read("GET", &path, &token, Input::Nothing, 200)
            .await;
        if current.as_ref() != Some(application) {
            return Err("synthetic Entra application read-back failed".into());
        }
        self.stop.check()?;
        if roles.len() > 1 {
            self.check_grants(&principal, &assignments, &token, roles)
                .await?;
        }
        let result = json_line(&BTreeMap::from([
            ("tenantId", &directory.tenant),
            ("clientId", &application.app_id),
            ("clientSecret", &secret),
        ]))?;
        match folder.create(file, result.as_bytes()) {
            Ok(()) => Ok(()),
            Err(None) => Err("could not create private registration file".into()),
            Err(Some(_)) => {
                let _ = folder.remove_file(file);
                Err("could not save private registration file".into())
            }
        }
    }

    async fn principal(&self) -> Result<String> {
        let input = json!({"appId": self.application.app_id});
        self.directory
            .read(
                "POST",
                "/v1.0/servicePrincipals",
                &self.directory.operator,
                Input::Json(input),
                201,
            )
            .await
            .filter(|principal: &Application| {
                is_id(&principal.id) && principal.app_id == self.application.app_id
            })
            .map(|principal| principal.id)
            .ok_or_else(|| "could not create synthetic Entra service principal".into())
    }

    async fn password(&self, application: &str, name: &str) -> Result<String> {
        let path = format!("{application}/addPassword");
        let input = json!({"passwordCredential": {"displayName": name}});
        let operator = &self.directory.operator;
        self.directory
            .read("POST", &path, operator, Input::Json(input), 200)
            .await
            .filter(|password: &Password| {
                is_id(&password.key_id)
                    && !password.secret_text.trim().is_empty()
                    && password.secret_text != *operator
            })
            .map(|password| password.secret_text)
            .ok_or_else(|| "could not issue synthetic Entra password".into())
    }

    async fn sign_in(&self, secret: &str) -> Result<String> {
        let form = [
            ("client_id", self.application.app_id.as_str()),
            ("client_secret", secret),
            ("grant_type", "client_credentials"),
            ("scope", "https://graph.microsoft.com/.default"),
        ];
        let path = format!("/{}/oauth2/v2.0/token", self.directory.tenant);
        self.directory
            .read("POST", &path, "", Input::Form(&form), 200)
            .await
            .filter(|token: &Token| {
                !token.access_token.trim().is_empty()
                    && token.access_token != self.directory.operator
                    && (token.token_type.is_empty()
                        || token.token_type.eq_ignore_ascii_case("Bearer"))
            })
            .map(|token| token.access_token)
            .ok_or_else(|| "synthetic Entra client credentials rejected".into())
    }

    // The client sees exactly the grants that the operator asked for.
    async fn check_grants(
        &self,
        principal: &str,
        assignments: &str,
        token: &str,
        roles: &[&str],
    ) -> Result {
        let grants = self
            .directory
            .read("GET", assignments, token, Input::Nothing, 200)
            .await
            .filter(|grants: &Grants| grants.value.len() == roles.len())
            .ok_or("synthetic Entra permissions read-back failed")?;
        let mut missing = roles.to_vec();
        for grant in grants.value {
            let role = missing.iter().position(|role| *role == grant.app_role_id);
            match role {
                Some(index)
                    if grant.principal_id == principal
                        && grant.resource_id == self.directory.graph =>
                {
                    missing.swap_remove(index)
                }
                _ => return Err("unexpected synthetic Entra grant".into()),
            };
        }
        Ok(())
    }
}
