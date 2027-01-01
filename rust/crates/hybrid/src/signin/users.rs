//! The users of a federated sign-in: who they are in the pool, and what may change
//! them. One sign-in at a time works on a user.
use super::{
    Service, Unfinished,
    binding::{Client, Pool},
    claims::{Known, unaccepted},
    import::MARK,
    links,
    mfa::retry,
    pools::{Pools, Reserved, code, conflict, nullable, part, refuse},
    triggers::{Question, Triggers},
};
use crate::{clock::Ctx, form::Form};
use anyhow::{Result, anyhow, bail};
use serde::Deserialize;
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::Arc, time::Duration};

pub type Attributes = BTreeMap<String, String>;

/// Who an assertion names.
#[derive(Clone, Debug)]
pub struct Identity {
    pub provider: String,
    pub subject: String,
    pub attributes: Attributes,
}

/// The sign-in of one user at one client.
#[derive(Clone, Debug)]
pub struct Attempt {
    pub pool: String,
    pub client: String,
    pub user: String,
}

/// What proves that a user is the one of this attempt: their `sub`, or the mark of
/// their import. A name can go to somebody else.
#[derive(Clone, Debug)]
pub struct Mark {
    pub name: String,
    pub value: String,
}

impl Mark {
    pub fn sub(attributes: &Attributes) -> Self {
        Self {
            name: "sub".into(),
            value: attributes.get("sub").cloned().unwrap_or_default(),
        }
    }
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Attribute {
    pub name: String,
    #[serde(deserialize_with = "nullable")]
    pub value: String,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct User {
    pub name: String,
    pub attributes: Attributes,
    pub enabled: bool,
}

impl User {
    pub fn has(&self, name: &str) -> bool {
        !self.get(name).is_empty()
    }

    pub fn get(&self, name: &str) -> &str {
        self.attributes.get(name).map_or("", String::as_str)
    }

    pub fn linked_to(&self, who: &Identity) -> bool {
        let identities: Value = serde_json::from_str(self.get("identities")).unwrap_or_default();
        let member = |identity: &Value, name: &str| {
            let members = identity.as_object().into_iter().flatten();
            let mut found = members.filter(|(key, _)| key.eq_ignore_ascii_case(name));
            found
                .next_back()
                .and_then(|(_, v)| v.as_str().map(str::to_owned))
        };
        identities.as_array().into_iter().flatten().any(|identity| {
            member(identity, "userId").as_ref() == Some(&who.subject)
                && member(identity, "providerName").as_ref() == Some(&who.provider)
        })
    }
}

fn listed(values: &Attributes) -> Vec<Value> {
    let set = values.iter().filter(|(_, value)| !value.is_empty());
    set.map(|(name, value)| json!({"Name": name, "Value": value}))
        .collect()
}

fn undescribed() -> anyhow::Error {
    anyhow!("the user pool did not describe the user")
}

/// Nothing when the pool has no such user. The user has another name if somebody has
/// linked the identity that the name stands for.
pub fn find(ctx: &Ctx, pools: &dyn Pools, pool: &str, name: &str) -> Result<Option<User>> {
    #[derive(Default, Deserialize)]
    #[serde(default, rename_all = "PascalCase")]
    struct Found {
        #[serde(deserialize_with = "nullable")]
        username: String,
        #[serde(deserialize_with = "nullable")]
        user_attributes: Vec<Attribute>,
        enabled: Option<bool>,
    }
    let question = json!({"UserPoolId": pool, "Username": name});
    let answer = match pools.call(ctx, "AdminGetUser", question) {
        Err(error) if code(&error) == "UserNotFoundException" => return Ok(None),
        answer => answer?,
    };
    let found: Found = part(answer, "")?;
    let attributes = found.user_attributes.into_iter();
    let user = User {
        name: found.username,
        attributes: attributes.map(|a| (a.name, a.value)).collect(),
        enabled: found.enabled.ok_or_else(undescribed)?,
    };
    if user.name.is_empty() || !user.has("sub") {
        bail!(undescribed());
    }
    Ok(Some(user))
}

const REPLACED: &str = "Somebody has replaced or removed this user during the sign-in. Tenka leaves the user pool as it is now. Start the sign-in again.";

pub fn replaced() -> anyhow::Error {
    conflict(REPLACED)
}

pub fn is_replaced(error: &anyhow::Error) -> bool {
    let refusal = error.downcast_ref::<super::pools::Refusal>();
    refusal.is_some_and(|refusal| refusal.text == REPLACED)
}

/// The user of an attempt if the pool still has them. Every write, link and removal
/// needs this look in the same reservation.
pub fn own(ctx: &Ctx, pools: &Reserved, attempt: &Attempt, mark: &Mark) -> Result<User> {
    let user = find(ctx, pools, &attempt.pool, &attempt.user)?;
    if user.as_ref().is_some_and(|user| user.name != attempt.user) {
        bail!(undescribed());
    }
    user.filter(|user| user.get(&mark.name) == mark.value)
        .ok_or_else(replaced)
}

/// The values that turn `before` into `after`. An attribute that goes away has an
/// empty one.
pub fn difference(before: &Attributes, after: &Attributes) -> Attributes {
    let mut changed = after.clone();
    for (name, value) in before {
        match after.get(name) {
            Some(new) if new == value => {
                changed.remove(name);
            }
            Some(_) => {}
            None if value.is_empty() => {}
            None => {
                changed.insert(name.clone(), String::new());
            }
        }
    }
    changed
}

const UNMAPPED: &str = "The user pool did not accept a mapped attribute of the federated user.";

/// Changes attributes of a user, who loses the ones without a value. `text` is the
/// answer if the pool does not allow a change.
pub fn set_attributes(
    ctx: &Ctx,
    pools: &Reserved,
    attempt: &Attempt,
    values: &Attributes,
    text: &str,
) -> Result<()> {
    let target = json!({"UserPoolId": attempt.pool, "Username": attempt.user});
    let send = |operation: &str, name: &str, value: Value| {
        let mut input = target.clone();
        input[name] = value;
        pools
            .call(ctx, operation, input)
            .map(drop)
            .map_err(|error| {
                if unaccepted(&error) {
                    refuse(text)
                } else {
                    error
                }
            })
    };
    let changed = listed(values);
    if !changed.is_empty() {
        send(
            "AdminUpdateUserAttributes",
            "UserAttributes",
            changed.into(),
        )?;
    }
    let removed = values.iter().filter(|(_, value)| value.is_empty());
    let removed: Vec<_> = removed.map(|(name, _)| name.as_str()).collect();
    if !removed.is_empty() {
        send(
            "AdminDeleteUserAttributes",
            "UserAttributeNames",
            json!(removed),
        )?;
    }
    Ok(())
}

pub fn external(attributes: &Attributes) -> Attributes {
    let mut result = attributes.clone();
    result.insert("cognito:user_status".into(), "EXTERNAL_PROVIDER".into());
    result
}

/// Adds the user to the group that Cognito gives to the users of a provider, and
/// records the identity. The identity comes last: a user who has it is a returning one,
/// also if the simulator stops right after it.
fn enroll(ctx: &Ctx, pools: &Reserved, attempt: &Attempt, who: &Identity) -> Result<()> {
    let group = format!("{}_{}", attempt.pool, who.provider);
    let create = json!({
        "UserPoolId": attempt.pool,
        "GroupName": group,
        "Description": format!("Autogenerated group for users who sign in using {}", who.provider),
    });
    match pools.call(ctx, "CreateGroup", create) {
        Err(error) if code(&error) != "GroupExistsException" => return Err(error),
        _ => {}
    }
    let add = json!({"UserPoolId": attempt.pool, "GroupName": group, "Username": attempt.user});
    pools.call(ctx, "AdminAddUserToGroup", add)?;
    links::link(ctx, pools, attempt, who)
}

/// The names of the users that one sign-in works on: of the one that its identity
/// names, and of the one to whom the identity is linked.
pub struct Turn {
    service: Arc<Service>,
    pool: String,
    same_case: bool,
    names: Vec<String>,
}

impl Turn {
    pub fn take(&mut self, ctx: &Ctx, name: &str) -> Result<()> {
        let name = if self.same_case {
            name.to_owned()
        } else {
            name.to_lowercase()
        };
        if self.names.contains(&name) {
            return Ok(());
        }
        let held = self
            .service
            .busy
            .hold(ctx, &format!("{} {name}", self.pool));
        if let Err(ended) = held {
            return Err(anyhow::Error::from(ended).context(super::pools::Refusal {
                status: 503,
                text: "An earlier sign-in of this user has not finished. Retry later.".into(),
            }));
        }
        self.names.push(name);
        Ok(())
    }
}

impl Drop for Turn {
    fn drop(&mut self) {
        for name in &self.names {
            self.service.busy.release(&format!("{} {name}", self.pool));
        }
    }
}

impl Service {
    /// Reserves the pools for writes to the user of an attempt. No trigger, job or
    /// browser may keep it waiting.
    pub(super) fn change<T>(
        &self,
        ctx: &Ctx,
        attempt: &Attempt,
        mark: &Mark,
        writes: impl FnOnce(&Ctx, &Reserved, User) -> Result<T>,
    ) -> Result<T> {
        let pools = self.owner.reserve(ctx)?;
        // If the browser leaves, a write must not arrive after the release.
        let ctx = Ctx::lasting(ctx.left().max(Duration::ZERO).max(SHORT)).within(SHORT);
        let user = own(&ctx, &pools, attempt, mark)?;
        writes(&ctx, &pools, user)
    }

    /// Records the user, runs the triggers of the pool and returns the callback with a
    /// code of the emulator.
    pub(super) fn sign_in(
        self: &Arc<Self>,
        ctx: &Ctx,
        pool: &Pool,
        domain: &str,
        asked: &Form,
        client: &Client,
        who: &Identity,
    ) -> Result<String> {
        let triggers = pool.triggers()?;
        let mut user = format!("{}_{}", who.provider, who.subject);
        if !pool.same_case() {
            user = user.to_lowercase();
        }
        let mut turn = Turn {
            service: self.clone(),
            pool: pool.id.clone(),
            same_case: pool.same_case(),
            names: Vec::new(),
        };
        turn.take(ctx, &user)?;
        let attempt = Attempt {
            pool: pool.id.clone(),
            client: asked.get("client_id").into(),
            user,
        };
        let result = self
            .admit(ctx, &mut turn, pool, &triggers, attempt, client, who)
            .and_then(|(attempt, mark)| self.code(ctx, &attempt, &mark, domain, asked));
        // The turn lasts until nothing is left of a user that was not finished.
        if let Err(error) = &result
            && let Some(open) = error.downcast_ref::<Unfinished>().cloned()
        {
            let service = self.clone();
            self.repair(move |ctx| {
                let _turn = turn;
                retry(ctx, |ctx| {
                    match service.remove(&ctx.within(MINUTE), &open) {
                        Err(error) if !is_replaced(&error) => Err(error),
                        _ => Ok(()), // Nothing of this sign-in is left.
                    }
                });
            });
        }
        result
    }

    /// Registers a new user or recognizes a known one, then applies the claims of the
    /// token trigger. It returns the attempt with the name of the user, and their sub.
    #[expect(clippy::too_many_arguments, reason = "the parts of one sign-in")]
    fn admit(
        &self,
        ctx: &Ctx,
        turn: &mut Turn,
        pool: &Pool,
        triggers: &Triggers,
        mut attempt: Attempt,
        client: &Client,
        who: &Identity,
    ) -> Result<(Attempt, Mark)> {
        let mut user = find(ctx, &self.owner, &attempt.pool, &attempt.user)?;
        let other = user.as_ref().filter(|user| user.name != attempt.user);
        if let Some(other) = other {
            if !other.linked_to(who) {
                bail!(undescribed());
            }
            attempt.user = other.name.clone();
            user = Some(self.linked_user(ctx, turn, &attempt, who)?);
        } else if user.is_none() || self.linked.is_some() {
            self.welcome(ctx, turn, triggers, &mut attempt, who, &mut user)?;
        }
        let now = match user {
            None => self.register(ctx, pool, triggers, &attempt, who)?,
            Some(user) => self.recognize(ctx, triggers, &attempt, who, &user)?,
        };
        let mark = Mark::sub(&now.stored);
        self.apply_claims(ctx, &triggers.token, &attempt, &mark, client, &now)?;
        Ok((attempt, mark))
    }

    /// Creates the user of a first sign-in.
    fn register(
        &self,
        ctx: &Ctx,
        pool: &Pool,
        triggers: &Triggers,
        attempt: &Attempt,
        who: &Identity,
    ) -> Result<Known> {
        self.allow_sign_up(ctx, &triggers.sign_up, attempt, who)?;
        let mut mark = self.create(ctx, pool, !triggers.sign_up.is_empty(), attempt, who)?;
        // The pool shows the user with their identity, or loses them again.
        let made = mark.clone();
        let enrolled = self.change(ctx, attempt, &made, |ctx, pools, user| {
            mark = Mark::sub(&user.attributes);
            if made.name == MARK {
                let value = who.attributes.get(MARK).cloned().unwrap_or_default();
                let original = Attributes::from([(MARK.into(), value)]);
                set_attributes(ctx, pools, attempt, &original, UNMAPPED)?;
            }
            enroll(ctx, pools, attempt, who)?;
            let user = own(ctx, pools, attempt, &mark)?;
            if !user.linked_to(who) {
                bail!("the user pool did not keep the identity of the federated user");
            }
            Ok(user)
        });
        let enrolled = enrolled.map_err(|failure| self.undo(failure, attempt, &mark))?;
        let question = Question {
            function: &triggers.confirmed,
            trigger: "PostConfirmation",
            source: "PostConfirmation_ConfirmSignUp",
            request: json!({}),
            response: json!({}),
        };
        self.run(ctx, question, attempt, &external(&enrolled.attributes))?;
        Ok(Known {
            stored: enrolled.attributes.clone(),
            unclaimed: enrolled.attributes,
        })
    }

    /// The attributes of a known user after a sign-in. It refuses a user who may not
    /// sign in.
    fn signed_in(&self, pool: &str, user: &User, who: &Identity) -> Result<Known> {
        if !user.has("identities") {
            bail!(refuse(
                "The user pool has a user with the name of this federated user, but without its identity. Delete that user if an interrupted first sign-in has left it, and start the sign-in again."
            ));
        }
        if !user.linked_to(who) {
            bail!(refuse(
                "The user pool has another user with the name of this federated user."
            ));
        }
        if !user.enabled {
            bail!(refuse("The user is disabled."));
        }
        let mut now = Known {
            stored: user.attributes.clone(),
            unclaimed: self.without_claims(pool, &user.attributes),
        };
        for attributes in [&mut now.stored, &mut now.unclaimed] {
            attributes.extend(who.attributes.clone());
            attributes
                .retain(|name, value| !(value.is_empty() && who.attributes.contains_key(name)));
        }
        Ok(now)
    }

    /// Lets a known user sign in again and brings the mapped attributes up to date. The
    /// functions see the values of this assertion, and none that the token trigger
    /// supplied before. Others can change the user during the first function, so the user
    /// is looked at again after it.
    fn recognize(
        &self,
        ctx: &Ctx,
        triggers: &Triggers,
        attempt: &Attempt,
        who: &Identity,
        user: &User,
    ) -> Result<Known> {
        let now = self.signed_in(&attempt.pool, user, who)?;
        let question = Question {
            function: &triggers.before,
            trigger: "PreAuthentication",
            source: "PreAuthentication_Authentication",
            request: json!({"validationData": {}}),
            response: json!({}),
        };
        self.run(ctx, question, attempt, &external(&now.unclaimed))?;
        let mark = Mark::sub(&user.attributes);
        let now = self.change(ctx, attempt, &mark, |ctx, pools, current| {
            let now = self.signed_in(&attempt.pool, &current, who)?;
            let changed = difference(&current.attributes, &now.stored);
            set_attributes(ctx, pools, attempt, &changed, UNMAPPED)?;
            Ok(now)
        })?;
        let question = Question {
            function: &triggers.after,
            trigger: "PostAuthentication",
            source: "PostAuthentication_Authentication",
            request: json!({"newDeviceUsed": false}),
            response: json!({}),
        };
        self.run(ctx, question, attempt, &external(&now.unclaimed))?;
        Ok(now)
    }

    /// Removes the user that this sign-in made, and leaves any other one.
    pub(super) fn discard(&self, ctx: &Ctx, attempt: &Attempt, mark: &Mark) -> Result<()> {
        let removed = self.change(ctx, attempt, mark, |ctx, pools, _| {
            let user = json!({"UserPoolId": attempt.pool, "Username": attempt.user});
            pools.call(ctx, "AdminDeleteUser", user).map(drop)
        });
        match removed {
            // Somebody has deleted the pool.
            Err(error) if code(&error) == "ResourceNotFoundException" => Ok(()),
            removed => removed,
        }
    }

    /// Removes the user of a failed first sign-in, also if the browser has left. The
    /// answer is the failure, or that somebody has replaced or removed this user.
    fn undo(&self, failure: anyhow::Error, attempt: &Attempt, mark: &Mark) -> anyhow::Error {
        match self.discard(&Ctx::lasting(SHORT), attempt, mark) {
            Ok(()) => failure,
            Err(error) if is_replaced(&error) => error,
            Err(_) => failure.context(Unfinished {
                attempt: attempt.clone(),
                mark: mark.clone(),
                job: None,
            }),
        }
    }
}

pub const SHORT: Duration = Duration::from_secs(10);
pub const MINUTE: Duration = Duration::from_secs(60);

#[test]
fn a_difference_removes_sets_and_keeps() {
    let of = |pairs: &[(&str, &str)]| -> Attributes {
        pairs
            .iter()
            .map(|(a, b)| ((*a).into(), (*b).into()))
            .collect()
    };
    let before = of(&[("a", "1"), ("b", "1"), ("c", "1")]);
    let after = of(&[("a", "1"), ("b", "2"), ("d", "3")]);
    let expected = of(&[("b", "2"), ("c", ""), ("d", "3")]);
    assert_eq!(difference(&before, &after), expected);
}
