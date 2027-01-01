//! Evaluates the statements that the emulator cannot, for one missing permission.
use super::{Asked, log_groups::has_streams, refusal::Need, resource, tags};
use crate::{
    clock::{self, Ctx},
    provision::Tags,
    roles::{
        conditions::{
            statement::{ALL, Field, Statement},
            view::{OWNER, REGION, RESOURCE_TAG, View},
        },
        context::{Entry, caller_context},
        policy::Name,
        stand_in::{Caller, applies},
    },
};
use anyhow::Result;

/// The fields of an ARN, or nothing for any other text.
fn parts(arn: &str) -> Option<[&str; 6]> {
    let parts: Vec<_> = arn.splitn(6, ':').collect();
    parts.try_into().ok()
}

/// Whether this is an ARN whose name the emulator leaves out.
fn nameless(arn: &str) -> bool {
    parts(arn).is_some_and(|[.., name]| {
        !name.contains('\n') && (name.contains("::") || name.ends_with([':', '/']))
            || name.is_empty()
    })
}

/// Whether the caller's role may do this. `told` tells that its holder says itself what
/// the emulator refused.
pub fn allows(
    ctx: &Ctx,
    asked: &Asked<'_>,
    caller: &Caller,
    told: bool,
    need: Need,
) -> Result<bool> {
    let region = asked.region();
    // A function can also name everything of one kind, such as all functions.
    let nameless = nameless(&need.resource);
    let unnamed = need.resource.is_empty() || told && need.resource.ends_with('*') || nameless;
    let (action, resource) = (need.action.as_str(), need.named());
    let group = has_streams(&need);
    let mut names = vec![resource.to_owned()];
    if group {
        names.push(format!("{resource}:*"));
    } else if resource.ends_with('*') {
        // An operation such as ListStacks has no resource. A policy allows it only for
        // "*", but the emulator names all resources of the service or of one kind.
        names.push("*".into());
    }
    let about = |statement: &&Statement| {
        // The emulator has evaluated the others.
        let open = !statement.plain() || group || !statement.allow && nameless;
        let named = !statement.actions.is_empty() || !statement.allow;
        open && named && Name::Action.applies(&statement.actions, &statement.except, &[action])
    };
    let statements: Vec<_> = caller.statements.iter().filter(about).collect();
    let now = clock::now();
    let mut entries = caller_context(region, &caller.principal, &caller.role, now);
    let arn = parts(resource);
    if arn.is_some() || told {
        entries.remove(OWNER); // Not every ARN tells the account.
    }
    if let Some([_, _, _, _, account, _]) = arn.filter(|arn| !arn[4].is_empty()) {
        entries.insert(OWNER.into(), Entry::text(account));
    }
    let own = action.split(':').next() == Some(asked.service());
    let sent = if own {
        tags::Sent::read(asked)
    } else {
        // The service has sent another request for the caller, with tags of its own. It
        // can have sent it to another Region. Whether the caller may pass a role is a
        // question of the first request.
        entries.remove("aws:viaawsservice");
        if action != "iam:PassRole" && arn.is_none_or(|arn| arn[3] != region) {
            entries.remove(REGION);
        }
        tags::Sent::default()
    };
    let view = sent.add_to(&View::of(&entries, &[]));
    let tagged = |one: &&Statement| one.keys.iter().any(|key| key.starts_with(RESOURCE_TAG));
    let tags = if statements.iter().any(tagged) {
        resource::tags(asked.emulator, ctx, region, resource)
    } else {
        Tags::default()
    };
    let view = tags::with_member(asked, view.with_tags(RESOURCE_TAG, &tags));
    let mut allowed = false;
    for statement in statements {
        let plain = statement.field == Field::Resource;
        let unknown = statement.keys.iter().any(|key| !view.tells(key, action))
            || statement.variables.iter().any(|key| !view.names(key));
        if unknown || statement.literal {
            if !statement.allow {
                return Ok(false); // It can deny the request.
            }
            continue;
        }
        if !statement.allow && unnamed && (!plain || statement.resources != ALL) {
            // The refusal does not show that this denial is about another resource.
            return Ok(false);
        }
        if told && unnamed && (!plain || statement.resources.contains('?')) {
            // Nor does it show that this permission is about the resource of the request.
            continue;
        }
        let mut holds = false;
        for (i, name) in names.iter().enumerate() {
            if i > 0 && name == "*" && statement.allow && !plain {
                continue; // It is about all resources but some.
            }
            let asked_for = (action, name.as_str());
            holds |= applies(
                asked.emulator,
                ctx,
                region,
                &view.entries,
                statement,
                asked_for,
            )?;
        }
        if holds && !statement.allow {
            return Ok(false);
        }
        allowed |= holds;
    }
    Ok(allowed)
}

#[test]
fn an_arn_without_a_name_is_known() {
    for (arn, want) in [
        ("arn:aws:logs:us-east-1:1:log-group::log-stream:", true),
        ("arn:aws:lambda:us-east-1:1:function:", true),
        ("arn:aws:iam::1:role/", true),
        ("arn:aws:sns:us-east-1:1:", true),
        ("arn:aws:lambda:us-east-1:1:function:f", false),
        ("arn:aws:lambda:us-east-1:1:function:*", false),
        ("*", false),
        ("", false),
    ] {
        assert_eq!(nameless(arn), want, "{arn}");
    }
}
