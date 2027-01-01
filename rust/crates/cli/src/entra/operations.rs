//! Separate operator actions on the enterprise applications of a directory. None
//! of them changes the permissions of a client.
use super::{
    Result, Stop, also,
    client::{Connection, Input, is_name},
    is_id, json_line, publish,
};
use serde::Deserialize;
use serde_json::json;
use std::collections::BTreeMap;
use tenkacloud_simulator::Options;

/// The template of an application that is in no gallery.
const TEMPLATE: &str = "8adf8e6e-67b2-4cf2-a259-e3dc5476c621";
const INVALID: &str = "invalid directory operation, see entra-graph --help";

pub(super) async fn run(operation: &str, options: &Options, stop: &Stop) -> Result {
    let needed: &[&str] = match operation {
        "entra-graph create-saml-application" => &["display-name"],
        "entra-graph rename-saml-application" => &[
            "application-object-id",
            "app-id",
            "principal-id",
            "display-name",
        ],
        _ => &["principal-id", "app-role-id", "subject"],
    };
    let value = |name: &str| match options.values(name) {
        [value] if matches!(name, "directory" | "display-name") || is_id(value) => {
            Some(value.as_str()).filter(|value| !value.is_empty())
        }
        _ => None,
    };
    let (Some(path), Some(tenant)) = (value("directory"), value("tenant-id")) else {
        return Err(INVALID.into());
    };
    let values: Option<Vec<&str>> = needed.iter().map(|name| value(name)).collect();
    let values = values.ok_or(INVALID)?;
    let directory = Connection::open(path, stop)?;
    if directory.tenant != tenant {
        return Err("directory tenant mismatch".into());
    }
    match values[..] {
        [name] if is_name(name, 128) => create(&directory, name).await,
        [object, application, principal, name] if is_name(name, 128) => {
            rename(&directory, [object, application, principal], name).await
        }
        [resource, role, subject] => assign(&directory, resource, role, subject).await,
        _ => Err(INVALID.into()),
    }
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Assignment {
    id: String,
    principal_id: String,
    resource_id: String,
    app_role_id: String,
}

async fn assign(directory: &Connection, resource: &str, role: &str, subject: &str) -> Result {
    let path = format!("/v1.0/servicePrincipals/{resource}/appRoleAssignedTo");
    let grant = json!({"principalId": subject, "resourceId": resource, "appRoleId": role});
    let assignment = directory
        .read("POST", &path, &directory.operator, Input::Json(grant), 201)
        .await
        .filter(|made: &Assignment| {
            is_id(&made.id)
                && made.principal_id == subject
                && made.resource_id == resource
                && made.app_role_id == role
        })
        .ok_or("directory user assignment failed")?;
    publish(&json_line(&BTreeMap::from([(
        "assignmentId",
        assignment.id,
    )]))?)
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Created {
    application: Resource,
    service_principal: Resource,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Resource {
    id: String,
    app_id: String,
    display_name: String,
    application_template_id: Option<String>,
    app_roles: Vec<Role>,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Role {
    id: String,
    is_enabled: bool,
}

#[derive(Deserialize)]
struct Found {
    value: Vec<Resource>,
}

async fn create(directory: &Connection, name: &str) -> Result {
    let path = format!("/v1.0/applicationTemplates/{TEMPLATE}/instantiate");
    let input = Input::Json(json!({"displayName": name}));
    let created = directory
        .read("POST", &path, &directory.operator, input, 201)
        .await
        .filter(|created: &Created| is_id(&created.application.id))
        .ok_or("directory template creation failed")?;
    let result = configure(directory, &created, name).await;
    // Nobody learns the ID of an application without a receipt.
    if result.is_err() && !directory.remove_application(&created.application.id).await {
        return also(result, Err("directory application cleanup failed".into()));
    }
    result
}

async fn configure(directory: &Connection, created: &Created, name: &str) -> Result {
    let principal = &created.service_principal;
    let role = match &principal.app_roles[..] {
        [role]
            if role.is_enabled
                && is_id(&role.id)
                && is_id(&principal.id)
                && is_id(&principal.app_id)
                && principal.app_id == created.application.app_id =>
        {
            role
        }
        _ => return Err("unexpected directory template response".into()),
    };
    if !sign_in_works(directory, &principal.id, name).await {
        return Err("directory SAML configuration or readback failed".into());
    }
    publish(&json_line(&BTreeMap::from([
        ("tenantId", &directory.tenant),
        ("applicationObjectId", &created.application.id),
        ("appId", &principal.app_id),
        ("principalId", &principal.id),
        ("appRoleId", &role.id),
    ]))?)
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct SignIn {
    thumbprint: String,
    preferred_token_signing_key_thumbprint: Option<String>,
    preferred_single_sign_on_mode: Option<String>,
    app_role_assignment_required: bool,
}

// Turns SAML on with a certificate of the directory, and reads it back.
async fn sign_in_works(directory: &Connection, principal: &str, name: &str) -> bool {
    let operator = &directory.operator;
    let path = format!("/v1.0/servicePrincipals/{principal}");
    let mode = json!({"preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true});
    if !directory.done("PATCH", &path, Input::Json(mode), 204).await {
        return false;
    }
    let certificate = Input::Json(json!({"displayName": format!("CN={name}")}));
    let issue = format!("{path}/addTokenSigningCertificate");
    let Some(made): Option<SignIn> = directory
        .read("POST", &issue, operator, certificate, 200)
        .await
    else {
        return false;
    };
    let select = Input::Json(json!({"preferredTokenSigningKeyThumbprint": made.thumbprint}));
    if made.thumbprint.is_empty() || !directory.done("PATCH", &path, select, 204).await {
        return false;
    }
    let view = format!(
        "{path}?$select=preferredTokenSigningKeyThumbprint,preferredSingleSignOnMode,appRoleAssignmentRequired"
    );
    directory
        .read("GET", &view, operator, Input::Nothing, 200)
        .await
        .is_some_and(|current: SignIn| {
            current.preferred_token_signing_key_thumbprint == Some(made.thumbprint)
                && current.preferred_single_sign_on_mode.as_deref() == Some("saml")
                && current.app_role_assignment_required
        })
}

fn escaped(filter: &str) -> String {
    form_urlencoded::byte_serialize(filter.as_bytes()).collect()
}

// The target comes only from the receipt of the operator. Names are not unique
// in Graph, so the first match of a name never selects an application.
async fn rename(
    directory: &Connection,
    [object, application, principal]: [&str; 3],
    name: &str,
) -> Result {
    let operator = &directory.operator;
    let path = format!("/v1.0/applications/{object}");
    let view = format!("{path}?$select=id,appId,applicationTemplateId,displayName");
    let current = directory
        .read("GET", &view, operator, Input::Nothing, 200)
        .await
        .filter(|found: &Resource| {
            found.id == object
                && found.app_id == application
                && found.application_template_id.as_deref() == Some(TEMPLATE)
        });
    let filter = escaped(&format!("appId eq '{application}'"));
    let owner = format!("/v1.0/servicePrincipals?$filter={filter}&$select=id,appId");
    let same = match current {
        None => None,
        Some(current) => directory
            .read("GET", &owner, operator, Input::Nothing, 200)
            .await
            .filter(|found: &Found| {
                matches!(&found.value[..], [one] if one.id == principal && one.app_id == application)
            })
            .map(|_| current.display_name == name),
    };
    let same = same.ok_or("directory application identity mismatch")?;
    let change = Input::Json(json!({"displayName": name}));
    if is_known_as(directory, [object, application], name, !same).await
        && (same || directory.done("PATCH", &path, change, 204).await)
        && is_known_as(directory, [object, application], name, false).await
    {
        return Ok(());
    }
    Err("directory application name is ambiguous or could not be verified".into())
}

// Whether a search for the name finds this application alone, or nothing if the
// name may still be free.
async fn is_known_as(
    directory: &Connection,
    [object, application]: [&str; 2],
    name: &str,
    may_be_free: bool,
) -> bool {
    let filter = escaped(&format!("displayName eq '{}'", name.replace('\'', "''")));
    let path = format!("/v1.0/applications?$filter={filter}&$select=id,appId,displayName");
    let found: Option<Found> = directory
        .read("GET", &path, &directory.operator, Input::Nothing, 200)
        .await;
    match found.as_ref().map(|found| &found.value[..]) {
        Some([]) => may_be_free,
        Some([one]) => one.id == object && one.app_id == application && one.display_name == name,
        _ => false,
    }
}
