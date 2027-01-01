//! The synthetic member of the directory. Reading it neither enrolls it in an
//! application nor authorizes a sign-in.
use super::{
    Names, State,
    answer::{ABSENT, DENIED, Fields, INVALID, Item, Outcome, UNAVAILABLE, ok, page},
    filter,
    operations::Caller,
    principals::user_assignment,
    query::{FILTER, SELECT, pick},
    wire::{Call, parameters},
};
use crate::claims;
use tenka_sim_rules::{entra::permissions::Permission, policy::equal_fold};

pub(super) const USER_NAME: &str = "Synthetic user";
const DEFAULTS: [&str; 4] = ["id", "displayName", "mail", "userPrincipalName"];

/// The address of the member is also its user principal name.
pub(super) fn address(names: &Names) -> Option<String> {
    claims::synthetic_email(&names.tenant, &names.user)
}

/// The primary proxy address of a user is the one of mail.
/// https://learn.microsoft.com/graph/api/resources/user#mail-and-proxyaddresses-properties
fn member(id: &str, address: &String) -> Fields {
    Fields::from([
        ("id", id.into()),
        ("displayName", USER_NAME.into()),
        ("mail", address.into()),
        ("userPrincipalName", address.into()),
        ("otherMails", Item::List(Vec::new())),
        (
            "proxyAddresses",
            [format!("SMTP:{address}")].into_iter().collect(),
        ),
        ("userType", "Member".into()),
        ("accountEnabled", true.into()),
    ])
}

/// A page size from 1 to 999. Every page has room for the only user.
fn page_size(size: &[u8]) -> bool {
    let digits = size.trim_ascii_start();
    let significant = digits.iter().skip_while(|b| **b == b'0').count();
    digits.len() == size.len()
        && size.iter().all(u8::is_ascii_digit)
        && (1..=3).contains(&significant)
}

impl State {
    /// Answers the reads of the member and the organization. They need a client
    /// with its own permission.
    pub(super) fn read_tenant(&self, call: &Call, caller: Caller) -> Option<Outcome> {
        let scope = caller.client()?;
        let (collection, key) = match call.path.split_once('/') {
            Some((collection, key)) => (collection, Some(key)),
            None => (call.path.as_str(), None),
        };
        let owner = key.and_then(|key| key.strip_suffix("/appRoleAssignments"));
        let needed = match collection {
            "organization" => Permission::ReadOrganization,
            "users" if owner.is_some() => Permission::AssignRoles,
            "users" => Permission::ReadUsers,
            _ => return None,
        };
        if !scope.has(needed) || owner.is_some() && !scope.has(Permission::AssignRoles) {
            return Some(Err(DENIED));
        }
        let Some(address) = address(&self.names) else {
            return Some(Err(UNAVAILABLE));
        };
        if collection == "organization" {
            return Some(self.read_organization(key, &address, call.query));
        }
        let known = |key: &str| key == self.names.user || equal_fold(key, &address);
        Some(match (key, owner) {
            (None, _) => self.list_users(call, &address),
            (_, Some(owner)) if known(owner) => self.list_assignments(call.query),
            (Some(key), None) if known(key) => {
                let user = member(&self.names.user, &address);
                select(&user, call.query, &DEFAULTS)
                    .ok_or(INVALID)
                    .and_then(ok)
            }
            _ => Err(ABSENT),
        })
    }

    fn list_users(&self, call: &Call, address: &String) -> Outcome {
        let query = parameters(call.query).ok_or(INVALID)?;
        let plain = |value: &[u8]| {
            std::str::from_utf8(value).is_ok_and(|v| !v.is_empty() && !v.contains(char::is_control))
        };
        let options = ["$count", SELECT, FILTER, "$top"];
        if !query
            .iter()
            .all(|(name, value)| options.contains(&name.as_str()) && plain(value))
        {
            return Err(INVALID);
        }
        let mut levels = call.headers.get_all("consistencylevel").iter();
        let eventual = levels.next().map(|level| level == "eventual");
        if eventual == Some(false) || levels.next().is_some() {
            return Err(INVALID);
        }
        let count = match query.get("$count").map(Vec::as_slice) {
            None => false,
            Some(b"true") if eventual.is_some() => true,
            Some(_) => return Err(INVALID),
        };
        let user = member(&self.names.user, address);
        let row = pick(&user, &query, &DEFAULTS).ok_or(INVALID)?;
        if query.get("$top").is_some_and(|size| !page_size(size)) {
            return Err(INVALID);
        }
        let matches = match query.get(FILTER) {
            Some(filter) => std::str::from_utf8(filter)
                .ok()
                .and_then(|filter| filter::matches(filter, &user))
                .ok_or(INVALID)?,
            None => true,
        };
        let rows = matches.then_some(row);
        let mut result = Fields::new();
        if count {
            result.insert("@odata.count", Item::Number(u64::from(matches)));
        }
        result.insert("value", rows.into_iter().collect());
        ok(result)
    }

    /// https://learn.microsoft.com/graph/api/user-list-approleassignments
    fn list_assignments(&self, query: &str) -> Outcome {
        if !query.is_empty() {
            return Err(INVALID);
        }
        let mut rows: Vec<_> = self
            .apps
            .values()
            .filter_map(|app| Some((app.assignment.as_ref()?, app)))
            .collect();
        rows.sort_by_key(|(assignment, _)| *assignment);
        page(
            rows.into_iter()
                .filter_map(|(_, app)| user_assignment(app, &self.names.user))
                .collect(),
        )
    }
}

/// Projects one object by a query that can only have $select.
pub(super) fn select(object: &Fields, query: &str, defaults: &[&str]) -> Option<Fields> {
    let query = parameters(query)?;
    if query.keys().any(|name| name != SELECT) {
        return None;
    }
    pick(object, &query, defaults)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pages_have_up_to_999_users() {
        for valid in ["1", "01", "0999", "999"] {
            assert!(page_size(valid.as_bytes()), "{valid}");
        }
        for refused in ["", "0", "00", "1000", "01000", " 1", "1x", "-1"] {
            assert!(!page_size(refused.as_bytes()), "{refused}");
        }
    }
}
