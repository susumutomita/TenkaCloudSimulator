//! The sign-on settings of an application: updates, their refusals and the
//! members that show them.
use super::{
    answer::{Fields, Item, Refusal, correct},
    json::{Members, field, members, strings},
};
use tenka_sim_rules::entra::{
    address,
    directory::{self, Settings},
};

pub(super) type Change = Result<(), Refusal>;

/// A message repeats a name only if that cannot confuse its reader.
pub(super) fn unsupported(name: &str) -> Refusal {
    let plain = name.bytes().all(|b| b.is_ascii_alphabetic() || b == b'.');
    correct(if name.len() <= 64 && plain {
        format!("Property '{name}' is not supported by this directory.")
    } else {
        "The request has a property that this directory does not support.".into()
    })
}

pub(super) fn invalid(name: &str) -> Refusal {
    correct(format!(
        "Invalid value specified for property '{name}' of resource."
    ))
}

/// The members of an update, which has at least one.
pub(super) fn update(body: &str) -> Result<Members, Refusal> {
    members(body)
        .filter(|values| !values.is_empty())
        .ok_or_else(|| correct("A JSON object with at least one property is required."))
}

/// Applies an update of an application to copies of its name and its settings.
/// A member that is absent keeps its value, also inside api and web.
/// https://learn.microsoft.com/graph/api/application-update
pub(super) fn patch_application(body: &str, name: &mut String, settings: &mut Settings) -> Change {
    for (key, value) in update(body)?.iter() {
        let wrong = || invalid(key);
        match key {
            "displayName" => {
                *name = field(value);
                if name.is_empty() {
                    return Err(wrong());
                }
            }
            "identifierUris" => {
                settings.identifiers = addresses(value, address::identifier).ok_or_else(wrong)?;
            }
            "groupMembershipClaims" => {
                settings.group_claims =
                    optional(value, directory::group_claims).ok_or_else(wrong)?;
            }
            "api" => patch_api(&members(value).ok_or_else(wrong)?, settings)?,
            "web" => patch_web(&members(value).ok_or_else(wrong)?, settings)?,
            _ => return Err(unsupported(key)),
        }
    }
    Ok(())
}

fn patch_api(api: &Members, settings: &mut Settings) -> Change {
    for (key, value) in api.iter() {
        let name = format!("api.{key}");
        if key != "requestedAccessTokenVersion" {
            return Err(unsupported(&name));
        }
        settings.token_version = match value {
            "null" => 0,
            "1" => 1,
            "2" => 2,
            _ => return Err(invalid(&name)),
        };
    }
    Ok(())
}

fn patch_web(web: &Members, settings: &mut Settings) -> Change {
    for (key, value) in web.iter() {
        let name = format!("web.{key}");
        let wrong = || invalid(&name);
        match key {
            "redirectUris" => {
                settings.redirects = addresses(value, address::redirect).ok_or_else(wrong)?;
            }
            "homePageUrl" => {
                settings.home_page = optional(value, address::web).ok_or_else(wrong)?;
            }
            _ => return Err(unsupported(&name)),
        }
    }
    Ok(())
}

/// The sign-in address of the service principal.
pub(super) fn patch_login(value: &str, settings: &mut Settings) -> Change {
    settings.login = optional(value, address::web).ok_or_else(|| invalid("loginUrl"))?;
    Ok(())
}

/// The reply URLs belong to the application object. The service principal
/// repeats them and cannot hold different ones.
pub(super) fn check_replies(value: &str, settings: &Settings) -> Change {
    let replies = addresses(value, address::redirect).ok_or_else(|| invalid("replyUrls"))?;
    if !directory::same_addresses(&replies, &settings.redirects) {
        return Err(correct(
            "One or more properties on the service principal does not match the application object.",
        ));
    }
    Ok(())
}

/// A text that null clears.
fn optional(json: &str, valid: fn(&str) -> bool) -> Option<String> {
    if json == "null" {
        return Some(String::new());
    }
    let value = field(json);
    (!value.is_empty() && valid(&value)).then_some(value)
}

fn addresses(json: &str, valid: fn(&str) -> bool) -> Option<Vec<String>> {
    strings(json).filter(|list| directory::distinct(list, valid))
}

pub(super) fn application_fields(settings: &Settings, fields: &mut Fields) {
    let version = match settings.token_version {
        0 => Item::Null,
        version => Item::Number(version.into()),
    };
    let web = Fields::from([
        ("homePageUrl", Item::optional(&settings.home_page)),
        ("redirectUris", settings.redirects.iter().collect()),
    ]);
    fields.extend([
        ("identifierUris", settings.identifiers.iter().collect()),
        (
            "groupMembershipClaims",
            Item::optional(&settings.group_claims),
        ),
        (
            "api",
            Fields::from([("requestedAccessTokenVersion", version)]).into(),
        ),
        ("web", web.into()),
    ]);
}

pub(super) fn principal_fields(settings: &Settings, client: &String, fields: &mut Fields) {
    let names = [client].into_iter().chain(&settings.identifiers);
    fields.extend([
        ("replyUrls", settings.redirects.iter().collect()),
        ("loginUrl", Item::optional(&settings.login)),
        ("servicePrincipalNames", names.collect()),
    ]);
}
