//! How a user gets a code: the page of the emulator signs them in with a password that
//! nobody knows.
use super::{
    Service, mfa,
    pools::{Pools, Reserved},
    random,
    users::{Attempt, MINUTE, Mark, SHORT, own},
};
use crate::{clock::Ctx, form::Form};
use anyhow::{Result, bail};
use serde_json::json;
use std::time::Duration;

/// For the change and its reversal, also if the browser leaves.
const LIMIT: Duration = Duration::from_secs(20);

impl Service {
    /// The MFA requirement is lifted for one request, while no other caller of the
    /// simulator reaches the pools.
    pub(super) fn code(
        &self,
        ctx: &Ctx,
        attempt: &Attempt,
        mark: &Mark,
        domain: &str,
        asked: &Form,
    ) -> Result<String> {
        let pools = self.owner.reserve(ctx)?;
        let ctx = Ctx::lasting(LIMIT);
        // The page gives a code only to the user who gets the password here.
        own(&ctx, &pools, attempt, mark)?;
        let once = format!("Aa1!{}{}", random()?, random()?);
        let password = json!({
            "UserPoolId": attempt.pool,
            "Username": attempt.user,
            "Password": once,
            "Permanent": true,
        });
        pools.call(&ctx, "AdminSetUserPassword", password)?;
        let (undo, lifted) = mfa::lift(&ctx, &pools, &attempt.pool);
        let result = lifted.and_then(|()| page(&ctx, &pools, attempt, domain, asked, &once));
        let Some(undo) = undo else {
            return result;
        };
        let restored = mfa::settle(&Ctx::lasting(SHORT), &pools, &attempt.pool, undo);
        let Err(failure) = restored else {
            return result;
        };
        // Nobody else reaches the pool before that is done.
        let pool = attempt.pool.clone();
        self.repair(move |ctx| {
            mfa::retry(ctx, |ctx| {
                mfa::settle(&ctx.within(MINUTE), &pools, &pool, undo)
            });
        });
        Err(match result {
            Ok(_) => failure,
            Err(error) => error,
        })
    }
}

fn page(
    ctx: &Ctx,
    pools: &Reserved,
    attempt: &Attempt,
    domain: &str,
    asked: &Form,
    once: &str,
) -> Result<String> {
    let mut query = asked.clone();
    query.remove("identity_provider");
    let target = pools.enter(ctx, domain, &query, &attempt.user, once)?;
    if !answers(&target, asked) {
        bail!("the owner's sign-in page returned no code");
    }
    Ok(target)
}

/// Accepts only the registered callback with one code and the application's own state.
/// The browser gets the address as it is, so every part of it counts, also a part that a
/// lenient reader would skip.
fn answers(target: &str, asked: &Form) -> bool {
    let (address, query) = target.split_once('?').unwrap_or((target, ""));
    let answer = Form::parse(query).filter(|_| !query.contains('#'));
    answer.is_some_and(|answer| {
        address == asked.get("redirect_uri")
            && answer.all("code").len() == 1
            && !answer.get("code").is_empty()
            && answer.all("state") == asked.all("state")
            && answer.len() == 1 + asked.all("state").len()
    })
}

#[test]
fn a_code_comes_only_with_the_callback_and_the_state() {
    let asked = Form::of([("redirect_uri", "https://a.test/b"), ("state", "s t")]);
    assert!(answers("https://a.test/b?code=c&state=s+t", &asked));
    for wrong in [
        "https://a.test/b?state=s+t",
        "https://a.test/b?code=&state=s+t",
        "https://a.test/b?code=c&code=d&state=s+t",
        "https://a.test/b?code=c",
        "https://a.test/b?code=c&state=s+t&more=1",
        "https://a.test/c?code=c&state=s+t",
        "https://a.test/b?code=c&state=s+t#x",
    ] {
        assert!(!answers(wrong, &asked), "{wrong}");
    }
}
