//! The MFA requirement of a pool, which one sign-in lifts for one request. Cognito asks
//! a federated user for no MFA, but the page of the emulator asks every user of a pool
//! that requires it.
//!
//! The mark is the only permission to change the requirement. It is in the pool before
//! the requirement is lifted and until it is back. If the simulator stops in between,
//! the next one restores the requirement. A pool without the mark, or with another
//! value, is as its owner wants it. The emulator has no conditional change, so a direct
//! writer can still act between the last description and the change.
use super::{
    pools::{Pools, Reserved, code, conflict, nullable, part},
    users::MINUTE,
};
use crate::clock::Ctx;
use anyhow::{Result, anyhow, bail};
use serde::Deserialize;
use serde_json::{Map, Value, json};
use std::{
    collections::{BTreeMap, BTreeSet},
    time::Duration,
};

const TAG: &str = "tenka:mfa-required";
const MARK: &str = "true";

/// Repeats an attempt until it succeeds or `ctx` ends.
pub fn retry(ctx: &Ctx, mut attempt: impl FnMut(&Ctx) -> Result<()>) {
    let mut wait = Duration::from_millis(250);
    while !ctx.ended() && attempt(ctx).is_err() {
        let _ = ctx.pause(wait);
        wait = (wait * 2).min(Duration::from_secs(10));
    }
}

fn settings(ctx: &Ctx, pools: &Reserved, pool: &str) -> Result<Map<String, Value>> {
    let answer = pools.call(ctx, "GetUserPoolMfaConfig", json!({"UserPoolId": pool}))?;
    part(answer, "")
}

fn apply(
    ctx: &Ctx,
    pools: &Reserved,
    pool: &str,
    mut settings: Map<String, Value>,
    mode: &str,
) -> Result<()> {
    settings.insert("UserPoolId".into(), pool.into());
    settings.insert("MfaConfiguration".into(), mode.into());
    pools
        .call(ctx, "SetUserPoolMfaConfig", settings.into())
        .map(drop)
}

/// What one description of a pool shows at the same moment.
#[derive(Clone, Debug, PartialEq, Eq)]
struct Seen {
    arn: String,
    mode: String,
    mark: Option<String>,
}

impl Seen {
    fn lifted(&self) -> bool {
        self.mark.as_deref() == Some(MARK)
    }
}

fn look(ctx: &Ctx, pools: &Reserved, pool: &str) -> Result<Seen> {
    #[derive(Default, Deserialize)]
    #[serde(default, rename_all = "PascalCase")]
    struct Described {
        id: String,
        arn: String,
        mfa_configuration: String,
        #[serde(deserialize_with = "nullable")]
        user_pool_tags: BTreeMap<String, String>,
    }
    let answer = pools.call(ctx, "DescribeUserPool", json!({"UserPoolId": pool}))?;
    let mut found: Described = part(answer, "UserPool")?;
    let known = ["ON", "OPTIONAL", "OFF"].contains(&found.mfa_configuration.as_str());
    if found.id != pool || found.arn.is_empty() || !known {
        bail!("the owner did not describe the user pool");
    }
    Ok(Seen {
        mark: found.user_pool_tags.remove(TAG),
        arn: found.arn,
        mode: found.mfa_configuration,
    })
}

/// What a sign-in still has to put back.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Undo {
    /// The requirement and the mark.
    Restore,
    /// Only the mark: the requirement was not lifted.
    RemoveMark,
}

/// Makes MFA optional in a pool that requires it. The first part is what has to be put
/// back, also after an error.
pub fn lift(ctx: &Ctx, pools: &Reserved, pool: &str) -> (Option<Undo>, Result<()>) {
    let seen = match look(ctx, pools, pool) {
        Ok(seen) if seen.mode == "ON" => seen,
        seen => return (None, seen.map(drop)),
    };
    if seen.mark.is_some() && !seen.lifted() {
        let text = format!(
            "The user pool has the tag {TAG} with a value that Tenka does not use. Remove the tag and start the sign-in again."
        );
        return (None, Err(conflict(text)));
    }
    let tag = json!({"ResourceArn": seen.arn, "Tags": {TAG: MARK}});
    if let Err(error) = pools.call(ctx, "TagResource", tag) {
        return (Some(Undo::RemoveMark), Err(error));
    }
    // The pool can have changed while it got its mark.
    let read = settings(ctx, pools, pool).and_then(|s| Ok((s, look(ctx, pools, pool)?)));
    let (settings, seen) = match read {
        Ok(read) => read,
        Err(error) => return (Some(Undo::RemoveMark), Err(error)),
    };
    if seen.mode != "ON" {
        return (Some(Undo::RemoveMark), Ok(()));
    }
    // Without the mark, nobody would restore the requirement after a crash.
    if !seen.lifted() || settings.get("MfaConfiguration") != Some(&Value::from("ON")) {
        let text = "the user pool changed while it got the mark of its MFA requirement";
        return (Some(Undo::RemoveMark), Err(anyhow!(text)));
    }
    let applied = apply(ctx, pools, pool, settings, "OPTIONAL");
    (Some(Undo::Restore), applied)
}

/// Brings a marked pool to its end without the mark. A description of the pool precedes
/// each change. Only one that shows no mark, or a pool that is gone, ends without an
/// error. A pool that no longer allows MFA keeps that setting.
pub fn settle(ctx: &Ctx, pools: &Reserved, pool: &str, undo: Undo) -> Result<()> {
    // Restore the requirement, remove the mark, confirm.
    for _ in 0..3 {
        let seen = match look(ctx, pools, pool) {
            Err(error) if code(&error) == "ResourceNotFoundException" => return Ok(()),
            seen => seen?,
        };
        if !seen.lifted() {
            return Ok(());
        }
        if undo == Undo::RemoveMark || seen.mode != "OPTIONAL" {
            let tag = json!({"ResourceArn": seen.arn, "TagKeys": [TAG]});
            pools.call(ctx, "UntagResource", tag)?;
            continue;
        }
        let settings = settings(ctx, pools, pool)?;
        let again = look(ctx, pools, pool)?;
        if again != seen || settings.get("MfaConfiguration") != Some(&Value::from(seen.mode)) {
            continue; // The pool changed during the look, so look again.
        }
        apply(ctx, pools, pool, settings, "ON")?;
    }
    bail!("the user pool did not keep the end of its lifted MFA requirement")
}

/// Repairs the pools that an earlier process left while a sign-in had lifted their
/// requirement. Until it has seen every pool, requests to the user pools wait.
pub fn restore(ctx: &Ctx, pools: &Reserved) {
    let mut restored = BTreeSet::new();
    retry(ctx, |ctx| restore_all(ctx, pools, &mut restored));
}

/// Looks at every pool that is not in `restored`, and adds the ones that need nothing
/// more. An answer that leaves a pool out, or that could, is a failure: that pool can
/// still need its requirement back.
fn restore_all(ctx: &Ctx, pools: &Reserved, restored: &mut BTreeSet<String>) -> Result<()> {
    #[derive(Deserialize)]
    #[serde(rename_all = "PascalCase")]
    struct Listed {
        #[serde(default)]
        id: String,
    }
    #[derive(Default, Deserialize)]
    #[serde(default, rename_all = "PascalCase")]
    struct Page {
        user_pools: Option<Vec<Listed>>,
        #[serde(deserialize_with = "nullable")]
        next_token: String,
    }
    let mut failure = None;
    let mut seen = BTreeSet::new();
    let mut question = json!({"MaxResults": 60});
    loop {
        let limited = ctx.within(MINUTE);
        let page: Page = part(pools.call(&limited, "ListUserPools", question.clone())?, "")?;
        let Some(listed) = page.user_pools else {
            bail!("the AWS Emulator did not list its user pools");
        };
        for pool in listed {
            if pool.id.is_empty() {
                failure = Some(anyhow!("the AWS Emulator did not name a user pool"));
                continue;
            }
            if restored.contains(&pool.id) {
                continue;
            }
            // One pool that cannot be repaired leaves no other one waiting.
            match settle(&ctx.within(MINUTE), pools, &pool.id, Undo::Restore) {
                Ok(()) => {
                    restored.insert(pool.id);
                }
                Err(error) => failure = Some(error),
            }
        }
        if page.next_token.is_empty() {
            return failure.map_or(Ok(()), Err);
        }
        if !seen.insert(page.next_token.clone()) {
            bail!("the AWS Emulator repeated a part of its list of user pools");
        }
        question["NextToken"] = page.next_token.into();
    }
}
