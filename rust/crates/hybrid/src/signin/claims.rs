//! The claims of the token trigger. The emulator issues the tokens and does not run
//! that trigger for this sign-in. So a claim that it adds becomes an attribute of the
//! user, which the emulator puts into the ID token.
use super::{
    Service,
    binding::Client,
    pools::{Pools, code, nullable, part, refuse},
    triggers::{Question, unreadable},
    users::{Attempt, Attributes, Mark, difference, external, set_attributes},
};
use crate::clock::Ctx;
use anyhow::{Result, bail};
use regex::Regex;
use serde::Deserialize;
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::LazyLock};

const TRIGGER: &str = "PreTokenGeneration";
/// The longest value of an attribute.
pub const LONGEST: usize = 2048;
static CUSTOM: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^custom:[A-Za-z0-9_][A-Za-z0-9_-]{0,19}$").expect("a constant pattern")
});

/// The attributes that the pool stores for a user, and those that the user has
/// without the claims of the token trigger.
#[derive(Clone, Debug, Default)]
pub struct Known {
    pub stored: Attributes,
    pub unclaimed: Attributes,
}

/// An attribute that holds a claim, and what it held before. While a change of the
/// claim runs or has failed, either value can be there.
#[derive(Clone, Debug, Default)]
pub struct Supplied {
    values: Vec<String>,
    before: String,
}

/// The pool and the `sub` of a user.
pub type Claimed = (String, String);

fn of(attributes: &Attributes, name: &str) -> String {
    attributes.get(name).cloned().unwrap_or_default()
}

impl Service {
    /// The attributes as they were without the claims. One that somebody else has
    /// changed since then is no claim.
    pub(super) fn without_claims(&self, pool: &str, attributes: &Attributes) -> Attributes {
        let mut result = attributes.clone();
        let state = self.state();
        let claims = state.claims.get(&(pool.into(), of(attributes, "sub")));
        for (name, claim) in claims.into_iter().flatten() {
            if !claim.values.contains(&of(&result, name)) {
                continue;
            }
            if claim.before.is_empty() {
                result.remove(name);
            } else {
                result.insert(name.clone(), claim.before.clone());
            }
        }
        result
    }

    fn remember(&self, user: &Claimed, claims: BTreeMap<String, Supplied>) {
        let mut state = self.state();
        if claims.is_empty() {
            state.claims.remove(user);
        } else {
            state.claims.insert(user.clone(), claims);
        }
    }

    /// Runs the token trigger and stores its claims. An answer that attributes cannot
    /// express changes nothing.
    pub(super) fn apply_claims(
        &self,
        ctx: &Ctx,
        function: &str,
        attempt: &Attempt,
        own: &Mark,
        client: &Client,
        now: &Known,
    ) -> Result<()> {
        let mut claims = Attributes::new();
        if !function.is_empty() {
            let question = Question {
                function,
                trigger: TRIGGER,
                source: "TokenGeneration_HostedAuth",
                request: json!({"groupConfiguration": self.groups(ctx, attempt)?}),
                response: json!({"claimsOverrideDetails": null}),
            };
            let answer = self.ask(ctx, question, attempt, &external(&now.unclaimed))?;
            claims = added(answer.get("response"), &client.read_attributes)?;
        }
        let user = (attempt.pool.clone(), own.value.clone());
        if claims.is_empty() && now.stored == now.unclaimed {
            self.remember(&user, BTreeMap::new());
            return Ok(());
        }
        self.change(ctx, attempt, own, |ctx, pools, current| {
            // What a function or somebody else has changed since then is no claim.
            let mut unclaimed = now.unclaimed.clone();
            unclaimed.extend(difference(&now.stored, &current.attributes));
            unclaimed.retain(|_, value| !value.is_empty());
            let mut wanted = unclaimed.clone();
            wanted.extend(claims.clone());
            let mut supplied = BTreeMap::new();
            let mut possible = BTreeMap::<String, Supplied>::new();
            let claim = |name: &str| possible_claim(&unclaimed, name);
            for (name, value) in &current.attributes {
                if *value != of(&unclaimed, name) {
                    possible.entry(name.clone()).or_insert_with(|| claim(name));
                    possible.entry(name.clone()).and_modify(|c| c.values.push(value.clone()));
                }
            }
            for (name, value) in &claims {
                let mut only = claim(name);
                only.values.push(value.clone());
                supplied.insert(name.clone(), only);
                let either = possible.entry(name.clone()).or_insert_with(|| claim(name));
                either.values.push(value.clone());
            }
            self.remember(&user, possible);
            let changed = difference(&current.attributes, &wanted);
            set_attributes(ctx, pools, attempt, &changed, "The user pool did not accept a claim of its pre token generation trigger. The claim must be a mutable custom attribute of the pool.")?;
            self.remember(&user, supplied);
            Ok(())
        })
    }

    /// The groups of a user, for the token trigger.
    fn groups(&self, ctx: &Ctx, attempt: &Attempt) -> Result<Value> {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Group {
            group_name: String,
            #[serde(deserialize_with = "nullable")]
            role_arn: String,
        }
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Page {
            #[serde(deserialize_with = "nullable")]
            groups: Vec<Group>,
            #[serde(deserialize_with = "nullable")]
            next_token: String,
        }
        let (mut names, mut roles) = (Vec::new(), Vec::new());
        let mut question = json!({"UserPoolId": attempt.pool, "Username": attempt.user});
        loop {
            let answer = self
                .owner
                .call(ctx, "AdminListGroupsForUser", question.clone())?;
            let page: Page = part(answer, "")?;
            for group in page.groups {
                names.push(group.group_name);
                if !group.role_arn.is_empty() && !roles.contains(&group.role_arn) {
                    roles.push(group.role_arn);
                }
            }
            if page.next_token.is_empty() {
                return Ok(json!({
                    "groupsToOverride": names,
                    "iamRolesToOverride": roles,
                    "preferredRole": null,
                }));
            }
            question["NextToken"] = page.next_token.into();
        }
    }
}

fn possible_claim(unclaimed: &Attributes, name: &str) -> Supplied {
    Supplied {
        values: Vec::new(),
        before: of(unclaimed, name),
    }
}

/// Reads the answer of a version 1 trigger. It accepts only what a custom attribute
/// can carry into the ID token of a client.
fn added(response: Option<&Value>, readable: &[String]) -> Result<Attributes> {
    let details = match response {
        None | Some(Value::Null) => return Ok(Attributes::new()),
        Some(Value::Object(members)) => members.get("claimsOverrideDetails"),
        Some(_) => bail!(unreadable(TRIGGER)),
    };
    let details = match details {
        None | Some(Value::Null) => return Ok(Attributes::new()),
        Some(Value::Object(details)) => details,
        Some(_) => bail!(unreadable(TRIGGER)),
    };
    let suppressed = match details.get("claimsToSuppress") {
        None | Some(Value::Null) => false,
        Some(Value::Array(names)) if names.iter().all(Value::is_string) => !names.is_empty(),
        Some(_) => bail!(unreadable(TRIGGER)),
    };
    let groups = details.get("groupOverrideDetails");
    if suppressed || groups.is_some_and(|g| !g.is_null() && *g != json!({})) {
        bail!(refuse(
            "The pre token generation trigger removes claims or overrides groups, which a delegated sign-in cannot apply."
        ));
    }
    let claims = match details.get("claimsToAddOrOverride") {
        None | Some(Value::Null) => return Ok(Attributes::new()),
        Some(Value::Object(claims)) => claims,
        Some(_) => bail!(unreadable(TRIGGER)),
    };
    let mut result = Attributes::new();
    for (name, value) in claims {
        let Some(value) = value.as_str() else {
            bail!(unreadable(TRIGGER));
        };
        if !CUSTOM.is_match(name)
            || value.is_empty()
            || value.len() > LONGEST
            || !readable.is_empty() && !readable.contains(name)
        {
            bail!(refuse(
                "The pre token generation trigger adds a claim that is not a custom attribute with a value, or one that the client cannot read. A delegated sign-in cannot apply it."
            ));
        }
        result.insert(name.clone(), value.into());
    }
    Ok(result)
}

/// Whether the emulator refused the change of an attribute.
pub fn unaccepted(error: &anyhow::Error) -> bool {
    code(error) == "InvalidParameterException"
}
