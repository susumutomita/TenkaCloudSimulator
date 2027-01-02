//! Sends a request of a role once more that the emulator refused only because it
//! cannot evaluate a condition. Another role sends it then, which has the policies of
//! the caller's role and exactly the permission that was missing.
mod allows;
mod log_groups;
mod members;
mod refusal;
mod resource;
mod tags;

use super::{
    conditions::{
        settle::{Grant as Permission, Granted, granted_policy},
        statement::Field,
    },
    stand_in::{Caller, Made, StandIns},
};
use crate::{
    Input, Reply,
    clock::{self, Ctx},
    emulator::Emulator,
    form::Form,
    grants::Grant,
    ports::StandIn,
    provision::json::{Html, write_string},
    say,
    sign::{Signature, payload_hash},
};
use anyhow::{Context, Result};
use http::header::TRANSFER_ENCODING;
use refusal::{Need, missing};

/// The largest request that can be sent again.
const MOST: usize = 1 << 20;

/// How often one request is sent again. Each time, the emulator can ask for one more
/// permission.
const PERMISSIONS: usize = 4;

/// Services that need the caller's own role or do not need another one. AWS STS names
/// it in the session that it issues, and the emulator evaluates the conditions of
/// Amazon S3 itself.
const NEVER: [&str; 2] = ["s3", "sts"];

/// A request of a role that the emulator has answered.
pub(super) struct Asked<'a> {
    pub emulator: &'a Emulator,
    pub request: &'a Input,
    pub signature: &'a Signature,
    pub caller: &'a Grant,
    pub body: &'a [u8],
}

pub(super) fn repeatable(request: &Input, signature: &Signature, caller: &Grant) -> bool {
    !caller.limited
        && !NEVER.contains(&signature.service.as_str())
        && !request.headers().contains_key(TRANSFER_ENCODING)
        && request.body().len() <= MOST
}

impl Asked<'_> {
    fn service(&self) -> &str {
        &self.signature.service
    }

    fn region(&self) -> &str {
        &self.signature.region
    }

    fn query(&self) -> &str {
        self.request.uri().query().unwrap_or_default()
    }

    /// Whether a request to CloudFormation only reads. For any other one, CloudFormation
    /// goes on with the role after its answer.
    fn reads_stacks(&self) -> bool {
        let form = std::str::from_utf8(self.body).ok().and_then(Form::parse);
        form.is_some_and(|form| {
            let [action] = form.all("Action") else {
                return false;
            };
            let reads = |verb| {
                let rest = action.strip_prefix(verb);
                rest.is_some_and(|rest: &str| {
                    rest.starts_with(|next: char| next.is_ascii_uppercase())
                })
            };
            self.query().is_empty() && ["Describe", "Get", "List"].into_iter().any(reads)
        })
    }
}

/// The last answer. It is the one that came in if nothing was sent again.
pub(super) fn repeat(
    owner: &StandIns,
    ctx: &Ctx,
    asked: &Asked<'_>,
    mut answer: Reply,
) -> Result<Reply> {
    if asked.service() == "cloudformation" && !asked.reads_stacks() {
        return Ok(answer);
    }
    let mut needs = Vec::<Need>::new();
    let mut sender = None; // the other role, if it sent the request
    for _ in 0..PERMISSIONS {
        let Some((need, who)) = missing(&answer).filter(|(need, _)| !needs.contains(need)) else {
            break;
        };
        let action = need.action.clone();
        needs.push(need);
        let role = match for_request(owner, ctx, asked, &needs, &who, sender.as_deref()) {
            Ok(role) => role,
            Err(error) => {
                say(format_args!(
                    "cannot evaluate the conditions of a role for {action}: {error:#}"
                ));
                None
            }
        };
        // The session can have ended while Tenka made the role.
        let Some(role) = role.filter(|_| asked.caller.live(clock::now())) else {
            break;
        };
        let next = asked.emulator.relay(
            ctx,
            asked.request,
            asked.signature,
            Some(&role.signer),
            &payload_hash(asked.body),
            asked.body.to_vec(),
        );
        role.sent(true);
        answer = next?;
        sender = Some(role.name.clone());
    }
    Ok(answer)
}

/// A role with the last of these permissions, if the conditions of the caller's role
/// allow it. The others have been checked before. `who` misses the permission, and
/// `sender` is the role that sent the request, if it was not the caller's. Another
/// session can be refused for something that the request has started. Then it must not
/// run again.
fn for_request(
    owner: &StandIns,
    ctx: &Ctx,
    asked: &Asked<'_>,
    needs: &[Need],
    who: &str,
    sender: Option<&str>,
) -> Result<Option<Made>> {
    let region = asked.region();
    let caller = Caller::read(asked.emulator, ctx, region, asked.caller, false)?;
    let asks = |caller: &Caller| who == caller.session_of(sender.unwrap_or(caller.role.name()));
    let Some(caller) = caller.filter(asks) else {
        return Ok(None);
    };
    let need = needs.last().context("no permission is missing")?;
    let mut told = asked.caller.told;
    let mut targets = vec![need.resource.clone()];
    if log_groups::unnamed(need) {
        // The request itself tells them.
        targets = log_groups::of(asked, caller.account());
        told = false;
        if targets.is_empty() {
            return Ok(None);
        }
    }
    for resource in targets {
        let need = Need {
            action: need.action.clone(),
            resource,
        };
        if !allows::allows(ctx, asked, &caller, told, need)? {
            return Ok(None);
        }
    }
    let granted: Granted = needs
        .iter()
        .map(|need| {
            let mut resources = String::new();
            write_string(need.named(), Html::Escape, &mut resources);
            Permission {
                allow: true,
                field: Field::Resource,
                resources,
                pattern: need.action.clone(),
            }
        })
        .collect();
    let settled = granted_policy(&granted)?.context("no permission is missing")?;
    let made = owner.create(ctx, region, "", asked.caller, &caller, &settled)?;
    Ok(Some(made))
}
