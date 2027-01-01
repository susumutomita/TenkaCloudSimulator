//! The ingress rules of the application.
use super::{
    admin::{Call, Members, fields, masked, string},
    store::{self, State},
};
use crate::PROJECT;
use crate::front::{Result, exhausted, exists, missing, precondition, wrong};
use rusqlite::{Connection, params};
use serde_json::{Value, json};
use tenka_sim_rules::gcp::appengine::firewall::{
    Address, DEFAULT, MOST, Rule, TOO_MANY, batch, check_priority,
};

fn resource(rule: &Rule) -> Value {
    let mut out =
        json!({"priority":rule.priority,"action":rule.action,"sourceRange":rule.source_range});
    if !rule.description.is_empty() {
        out["description"] = rule.description.as_str().into();
    }
    out
}

/// The rule in a body. Only a batch may name the default one.
fn read(body: Members<'_>, in_batch: bool) -> Result<Rule> {
    let known = &["priority", "action", "sourceRange", "description"];
    let body = fields(body, "FirewallRule", known)?;
    let priority = body
        .get("priority")
        .and_then(|raw| raw.get().parse().ok())
        .ok_or_else(|| wrong("priority is required: an integer from 1 through 2147483646."))?;
    check_priority(priority, in_batch).map_err(wrong)?;
    Rule {
        priority,
        action: string(&body, "action")?,
        source_range: string(&body, "sourceRange")?,
        description: string(&body, "description")?,
    }
    .check()
    .map_err(wrong)
}

fn find(db: &Connection, call: &Call<'_>, priority: i64) -> Result<Rule> {
    store::application(db)?;
    let found = store::rules(db)?
        .into_iter()
        .find(|rule| rule.priority == priority);
    found.ok_or_else(|| {
        let id = call.id("ingressRulesId");
        missing(format!("Firewall rule {id} was not found."))
    })
}

fn priority(call: &Call<'_>) -> Result<i64> {
    call.id("ingressRulesId")
        .parse()
        .ok()
        .filter(|priority| (1..=DEFAULT).contains(priority))
        .ok_or_else(|| {
            wrong("The ingress rule ID is its priority, an integer from 1 through 2147483647.")
        })
}

pub fn create(state: State<'_>, body: Members<'_>) -> Result<Value> {
    let rule = read(body, false)?;
    state.write(|tx| {
        store::application(tx)?;
        let rules = store::rules(tx)?;
        if rules.iter().any(|r| r.priority == rule.priority) {
            return Err(exists(format!(
                "A firewall rule with priority {} already exists.",
                rule.priority
            )));
        }
        if rules.len() > MOST {
            return Err(exhausted(TOO_MANY));
        }
        store::add_rule(tx, &rule)?;
        Ok(resource(&rule))
    })
}

pub fn list(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let page = call.page()?;
    let address = match call.parameter("matchingAddress") {
        "" => None,
        raw => Some(
            Address::parse(raw).ok_or_else(|| wrong("matchingAddress must be an IP address."))?,
        ),
    };
    let mut rules = state.read(|db| {
        store::application(db)?;
        store::rules(db)
    })?;
    let key = |rule: &Rule| format!("{:010}", rule.priority);
    rules.retain(|rule| address.is_none_or(|a| rule.matches(a)) && page.wants(&key(rule)));
    Ok(page.reply("ingressRules", rules, key, resource))
}

pub fn get(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let priority = priority(call)?;
    state.read(|db| Ok(resource(&find(db, call, priority)?)))
}

pub fn patch(state: State<'_>, call: &Call<'_>, body: Members<'_>) -> Result<Value> {
    let priority = priority(call)?;
    let mask = call.mask(&["action", "sourceRange", "description"])?;
    let body = masked(body, "FirewallRule", &mask)?;
    state.write(|tx| {
        let mut rule = find(tx, call, priority)?;
        for name in mask {
            // A field of the mask without a value is emptied.
            let value = string(&body, name)?;
            match name {
                "action" => rule.action = value,
                "sourceRange" => rule.source_range = value,
                _ => rule.description = value,
            }
        }
        let rule = rule.check().map_err(wrong)?;
        tx.execute(
            "UPDATE gcp_appengine_firewall SET action=?, source_range=?, description=? WHERE project=? AND priority=?",
            params![rule.action, rule.source_range, rule.description, PROJECT, priority],
        )?;
        Ok(resource(&rule))
    })
}

pub fn delete(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let priority = priority(call)?;
    state.write(|tx| {
        find(tx, call, priority)?;
        if priority == DEFAULT {
            return Err(precondition(
                "The default firewall rule cannot be deleted; change its action instead.",
            ));
        }
        tx.execute(
            "DELETE FROM gcp_appengine_firewall WHERE project=? AND priority=?",
            params![PROJECT, priority],
        )?;
        Ok(json!({}))
    })
}

/// Replaces all rules.
pub fn batch_update(state: State<'_>, body: Members<'_>) -> Result<Value> {
    let body = fields(body, "BatchUpdateIngressRulesRequest", &["ingressRules"])?;
    let given: Vec<Option<Members<'_>>> = match body.get("ingressRules") {
        Some(raw) => serde_json::from_str(raw.get())
            .map_err(|_| wrong("ingressRules must be a list of FirewallRule objects."))?,
        None => Vec::new(),
    };
    if given.len() > MOST + 1 {
        return Err(wrong(TOO_MANY));
    }
    let given = given
        .into_iter()
        .map(|rule| {
            let rule = rule.ok_or_else(|| wrong("ingressRules must not contain null."))?;
            read(rule, true)
        })
        .collect::<Result<Vec<_>>>()?;
    let (rules, default) = batch(given).map_err(wrong)?;
    state.write(|tx| {
        store::application(tx)?;
        tx.execute(
            "DELETE FROM gcp_appengine_firewall WHERE project=? AND priority<>?",
            params![PROJECT, DEFAULT],
        )?;
        tx.execute(
            "UPDATE gcp_appengine_firewall SET action=? WHERE project=? AND priority=?",
            params![default, PROJECT, DEFAULT],
        )?;
        for rule in &rules {
            store::add_rule(tx, rule)?;
        }
        let all: Vec<Value> = store::rules(tx)?.iter().map(resource).collect();
        Ok(json!({"ingressRules":all}))
    })
}
