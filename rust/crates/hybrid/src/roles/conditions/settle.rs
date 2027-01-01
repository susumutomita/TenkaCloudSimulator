//! What the conditional statements of a policy come down to for a change of a stack.
use super::{
    names::other_names,
    requests::Requests,
    statement::{Field, PASS_ROLE, Statement, has_default, names_action},
    verbs::{Kind, Operations},
    view::REGION,
};
use crate::{
    provision::json::{self, Html},
    roles::{
        context::{Entries, Entry},
        policy::{Name, text},
    },
};
use anyhow::{Context, Result, ensure};
use std::collections::{BTreeMap, BTreeSet};

/// A statement that the role gets without a condition.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub struct Grant {
    pub allow: bool,
    pub field: Field,
    /// The JSON text of that element.
    pub resources: String,
    pub pattern: String,
}

pub type Granted = BTreeSet<Grant>;

/// Evaluates conditions, each a JSON text, against one request.
pub type Judge<'a> = &'a dyn Fn(&Entries, &[&str]) -> Result<Vec<bool>>;

/// The calls that start from a stack whose resources its template names. That is not so
/// for RollbackStack and ContinueUpdateRollback.
pub const EVALUATED_CALLS: [&str; 4] = [
    "CreateStack",
    "UpdateStack",
    "DeleteStack",
    "ExecuteChangeSet",
];

fn judged(judge: Judge<'_>, entries: &Entries, conditions: &[&str]) -> Result<Vec<bool>> {
    let holds = judge(entries, conditions)?;
    ensure!(
        holds.len() == conditions.len(),
        "incomplete evaluation of the conditions"
    );
    Ok(holds)
}

/// Evaluates the outer call separately from the operations on resources. Only the
/// verified Region of the request is known here. A wildcard never becomes a grant for
/// another action, and the scope of the resources stays.
fn settle_call(
    action: &str,
    region: &str,
    statements: &[Statement],
    judge: Judge<'_>,
    granted: &mut Granted,
) -> Result<()> {
    if !EVALUATED_CALLS.contains(&action) || region.is_empty() {
        return Ok(());
    }
    let name = format!("cloudformation:{action}");
    let (mut found, mut conditions) = (Vec::new(), Vec::new());
    let mut blocked = false;
    for one in statements {
        if !Name::Action.applies(&one.actions, &one.except, &[&name]) {
            continue;
        }
        if one.plain() {
            // The original policy already covers this call.
            blocked |= one.names_all();
            continue;
        }
        let about_region = one.keys.len() == 1 && one.keys.contains(REGION);
        let clear = !one.literal
            && one.variables.is_empty()
            && about_region
            && !(one.actions.is_empty() && one.allow);
        let Some(condition) = one.condition.as_deref().filter(|_| clear) else {
            // If a Deny might apply, no Allow is added for the call.
            blocked |= !one.allow;
            continue;
        };
        found.push(Grant {
            allow: one.allow,
            field: one.field,
            resources: one.resources.clone(),
            pattern: name.clone(),
        });
        conditions.push(condition);
    }
    if found.is_empty() {
        return Ok(());
    }
    let entries = Entries::from([(REGION.to_owned(), Entry::text(region))]);
    let holds = judged(judge, &entries, &conditions)?;
    let held = found.into_iter().zip(holds).filter(|(_, holds)| *holds);
    let held: Vec<_> = held.map(|(grant, _)| grant).collect();
    blocked |= held.iter().any(|one| {
        !one.allow && one.field == Field::Resource && one.resources == super::statement::ALL
    });
    granted.extend(held.into_iter().filter(|one| !one.allow || !blocked));
    Ok(())
}

/// The policy with what the conditional statements come down to. There is none if they
/// come down to nothing that the emulator does not find itself.
pub fn settled_statements(
    statements: &[Statement],
    services: &BTreeMap<String, Requests>,
    action: &str,
    region: &str,
    account: &str,
    judge: Judge<'_>,
) -> Result<Option<String>> {
    let mut granted = Granted::new();
    settle_call(action, region, statements, judge, &mut granted)?;
    for (name, service) in services {
        if settle(service, name, statements, &mut granted, judge)? {
            continue;
        }
        for other in other_names(name, &service.paths, region, account) {
            other.repeat(statements, &mut granted);
        }
    }
    granted_policy(&granted)
}

/// Whether a statement applies to a view, if that is known.
type Applies = Vec<BTreeMap<usize, bool>>;

fn applies(
    service: &Requests,
    name: &str,
    statements: &[Statement],
    judge: Judge<'_>,
) -> Result<Applies> {
    let action = match name {
        PASS_ROLE => name.to_owned(),
        _ => format!("{name}:"),
    };
    let mut applies = vec![BTreeMap::new(); statements.len()];
    for (j, view) in service.views.iter().enumerate() {
        let (mut asked, mut conditions) = (Vec::new(), Vec::new());
        for (i, one) in statements.iter().enumerate() {
            let Some(condition) = one.condition.as_deref().filter(|_| !one.literal) else {
                continue;
            };
            let (named, all) = one.of(name);
            if (!named.is_empty() || !all) && one.keys.iter().all(|key| view.tells(key, &action)) {
                asked.push(i);
                conditions.push(condition);
            }
        }
        if asked.is_empty() {
            continue;
        }
        let holds = judged(judge, &view.entries, &conditions)?;
        for (i, holds) in asked.into_iter().zip(holds) {
            let one = &statements[i];
            // Nobody knows which resources a variable names. Without its value, the
            // emulator finds none, or those of its default value. So only an Allow with
            // Resource and without such a value gives less.
            let less = one.allow && one.field == Field::Resource && !has_default(&one.resources);
            if !holds || one.variables.is_empty() || less {
                applies[i].insert(j, holds);
            }
        }
    }
    Ok(applies)
}

/// Adds the grants for one service. It tells whether a statement that the emulator
/// cannot evaluate can deny what another one allows. A pattern is granted only if that
/// is right for each request that it names, also for those that Tenka does not know. If
/// not, only the operations are granted whose requests are all known.
fn settle(
    service: &Requests,
    name: &str,
    statements: &[Statement],
    granted: &mut Granted,
    judge: Judge<'_>,
) -> Result<bool> {
    let applies = applies(service, name, statements, judge)?;
    // Whether a statement is known to have this effect on all views.
    let every = |i: usize, views: &[usize], effect: bool| {
        views.iter().all(|j| applies[i].get(j) == Some(&effect))
    };
    let foreign = service.kinds.get(&Kind::Other).cloned().unwrap_or_default();
    // The requests for the operations that Tenka knows.
    let familiar = service
        .kinds
        .iter()
        .filter(|(kind, _)| **kind != Kind::Other);
    let familiar: Vec<_> = familiar.flat_map(|(_, views)| views).copied().collect();
    let mut blocked = false;
    let mut refused = false; // whether a Deny can hold for one of the other requests
    // Two statements with the same resources can share the requests.
    let mut covered = BTreeMap::<Grant, BTreeSet<usize>>::new();
    let mut needed = BTreeMap::<Grant, Vec<usize>>::new();
    for (i, one) in statements.iter().enumerate() {
        if one.plain() {
            continue;
        }
        let (mut named, all) = one.of(name);
        if one.allow {
            named.retain(|one| !service.describes(&one.pattern));
            let described = service.described.iter();
            let described = described.filter(|(action, _)| names_action(&one.actions, action));
            named.extend(described.map(|(action, kinds)| Operations {
                pattern: action.clone(),
                kinds: kinds.clone(),
            }));
        } else if !all {
            // Nobody knows which requests it is about.
            blocked |= !every(i, &familiar, false);
            refused |= !every(i, &foreign, false);
        }
        for operations in named {
            let mut views = service.of(&operations);
            if views.is_empty() {
                continue; // CloudFormation sends no such request for this change.
            }
            let described = service.describes(&operations.pattern);
            let grant = Grant {
                allow: one.allow,
                field: one.field,
                resources: one.resources.clone(),
                pattern: operations.pattern,
            };
            if one.allow {
                if !described {
                    views.extend(&foreign);
                }
                let holds = views.iter().filter(|j| applies[i].get(j) == Some(&true));
                covered.entry(grant.clone()).or_default().extend(holds);
                needed.insert(grant, views);
            } else if every(i, &views, true) {
                granted.insert(grant);
            } else if !every(i, &views, false) {
                blocked = true;
            } else {
                refused |= !described && !every(i, &foreign, false);
            }
        }
    }
    for (grant, views) in needed {
        let holds = views.iter().all(|view| covered[&grant].contains(view));
        if !blocked && holds && (!refused || service.describes(&grant.pattern)) {
            granted.insert(grant);
        }
    }
    Ok(blocked)
}

/// Writes the grants with the same resources as one statement.
pub fn granted_policy(granted: &Granted) -> Result<Option<String>> {
    if granted.is_empty() {
        return Ok(None);
    }
    let mut actions = BTreeMap::<_, Vec<String>>::new();
    for one in granted {
        let place = (one.allow, one.field, &one.resources);
        actions.entry(place).or_default().push(one.pattern.clone());
    }
    let mut statements = Vec::new();
    for ((allow, field, resources), mut patterns) in actions {
        // One pattern can say the same as several others. Each one that goes needs one
        // that stays. A question mark also matches the asterisk of another pattern, but
        // not all that this stands for.
        for i in (0..patterns.len()).rev() {
            let said = patterns.iter().enumerate().any(|(j, other)| {
                let other = std::slice::from_ref(other);
                i != j && !other[0].contains('?') && names_action(other, &patterns[i])
            });
            if said {
                patterns.remove(i);
            }
        }
        let effect = if allow { "Allow" } else { "Deny" };
        let field = field.name();
        // Go puts the statements in the order of this text.
        let order = format!(
            "map[Action:[{}] Effect:{effect} {field}:[{}]]",
            patterns.join(" "),
            resources
                .bytes()
                .map(|byte| byte.to_string())
                .collect::<Vec<_>>()
                .join(" ")
        );
        let resources = json::parse(resources.as_bytes())
            .with_context(|| format!("a statement has no {field}"))?;
        let resources = text(&resources.json, Html::Escape);
        let mut all = String::new();
        for pattern in &patterns {
            all.push_str(if all.is_empty() { "" } else { "," });
            json::write_string(pattern, Html::Escape, &mut all);
        }
        statements.push((
            order,
            format!(r#"{{"Action":[{all}],"Effect":"{effect}","{field}":{resources}}}"#),
        ));
    }
    statements.sort();
    let statements: Vec<_> = statements.into_iter().map(|(_, text)| text).collect();
    Ok(Some(format!(
        r#"{{"Statement":[{}],"Version":"2012-10-17"}}"#,
        statements.join(",")
    )))
}
