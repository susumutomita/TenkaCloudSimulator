//! AWS Continuum for software supply chain (preview): deny policies, policy
//! exceptions, and package decisions with their evidence. A decision is computed
//! from them and from the operator's file.
mod decisions;
mod packages;
mod policies;
mod rules;
mod stored;
mod supplied;
#[cfg(test)]
mod tests;

use crate::paged::Cursor;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::Result,
    value::Failure,
};

pub use supplied::{FILE, check};

const MODEL: &str = "continuum";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "continuum.Resources.exception.gone",
        Hook::Gone(stored::gone),
    ),
    (
        "continuum.CreateSupplyChainPolicy.check",
        Hook::Check(policy_input),
    ),
    (
        "continuum.CreateSupplyChainPolicy.handle",
        Hook::Handle(policies::create),
    ),
    (
        "continuum.GetSupplyChainPolicy.handle",
        Hook::Handle(policies::get),
    ),
    (
        "continuum.ListSupplyChainPolicies.handle",
        Hook::Handle(policies::list_policies),
    ),
    (
        "continuum.UpdateSupplyChainPolicy.check",
        Hook::Check(policy_input),
    ),
    (
        "continuum.UpdateSupplyChainPolicy.handle",
        Hook::Handle(policies::update),
    ),
    (
        "continuum.DeleteSupplyChainPolicy.handle",
        Hook::Handle(policies::delete),
    ),
    (
        "continuum.CreateSupplyChainPolicyException.check",
        Hook::Check(exception_input),
    ),
    (
        "continuum.CreateSupplyChainPolicyException.handle",
        Hook::Handle(policies::create),
    ),
    (
        "continuum.GetSupplyChainPolicyException.handle",
        Hook::Handle(policies::get),
    ),
    (
        "continuum.ListSupplyChainPolicyExceptions.handle",
        Hook::Handle(policies::list_exceptions),
    ),
    (
        "continuum.UpdateSupplyChainPolicyException.check",
        Hook::Check(exception_input),
    ),
    (
        "continuum.UpdateSupplyChainPolicyException.handle",
        Hook::Handle(policies::update),
    ),
    (
        "continuum.DeleteSupplyChainPolicyException.handle",
        Hook::Handle(policies::delete),
    ),
    (
        "continuum.GetSupplyChainManagedPolicy.handle",
        Hook::Handle(policies::get_managed),
    ),
    (
        "continuum.CreatePackageDecision.check",
        Hook::Check(decision_input),
    ),
    (
        "continuum.CreatePackageDecision.handle",
        Hook::Handle(decisions::decide),
    ),
    (
        "continuum.GetPackageDecision.handle",
        Hook::Handle(decisions::get),
    ),
    (
        "continuum.ListPackageDecisions.handle",
        Hook::Handle(decisions::list),
    ),
    (
        "continuum.ListDecisionEvidence.handle",
        Hook::Handle(decisions::evidence),
    ),
    (
        "continuum.GetVulnerability.handle",
        Hook::Handle(decisions::vulnerability),
    ),
];

fn policy_input(input: &mut Fields) -> Checked {
    rules::Rule::all("policy", fields(input, "policy")).map(|_| ())
}

fn exception_input(input: &mut Fields) -> Checked {
    let exception = fields(input, "exception");
    let rules = texts(exception, "ruleIds").collect::<Vec<_>>();
    if rules
        .iter()
        .enumerate()
        .any(|(at, id)| rules[..at].contains(id))
    {
        return Err(invalid("exception/ruleIds", "A rule ID is listed twice."));
    }
    packages::Identity::read("exception/package", fields(exception, "package")).map(|_| ())
}

fn decision_input(input: &mut Fields) -> Checked {
    if !input.contains_key("clientToken") {
        return Err(invalid("clientToken", "clientToken is required."));
    }
    packages::Package::read(text(input, "purl")).map(|_| ())
}

/// The members of an object, or none.
fn fields<'a>(holder: &'a Fields, member: &str) -> &'a Fields {
    static NONE: Fields = BTreeMap::new();
    match holder.get(member) {
        Some(Raw::Object(fields)) => fields,
        _ => &NONE,
    }
}

fn items<'a>(holder: &'a Fields, member: &str) -> &'a [Raw] {
    match holder.get(member) {
        Some(Raw::Array(items)) => items,
        _ => &[],
    }
}

fn texts<'a>(holder: &'a Fields, member: &str) -> impl Iterator<Item = &'a str> {
    items(holder, member).iter().filter_map(|item| match item {
        Raw::String(text) => Some(text.as_str()),
        _ => None,
    })
}

/// A `ValidationException` that names the field at fault.
fn invalid(path: &str, message: impl Into<String>) -> Failure {
    let message = message.into();
    let named = [("path", path), ("message", &message)]
        .map(|(member, text)| (member.to_owned(), Raw::String(text.into())));
    let list = Raw::Array(vec![Raw::Object(Fields::from(named))]);
    Failure {
        fault: Fault::invalid(format!("1 validation error detected. {message}")),
        code: None,
        fields: Fields::from([("fieldList".into(), list)]),
    }
}

fn missing(id: &str) -> Failure {
    absent(format!(
        "No resource with the ID '{id}' exists in this account and Region."
    ))
}

fn absent(message: String) -> Failure {
    fault("notfound", "ResourceNotFoundException", message)
}

fn conflict(message: impl Into<String>) -> Failure {
    fault("conflict", "ConflictException", message)
}

fn cursor(q: &Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Cursor> {
    Cursor::or(q, input, || {
        Fault::invalid("The next token does not match this request.").into()
    })
}

/// The page that the request asks for of items whose places increase.
fn page(
    q: &Lookup<'_, '_, '_, '_>,
    input: &Input,
    member: &str,
    items: Vec<(i64, Fields)>,
) -> Result<Fields> {
    let cursor = cursor(q, input)?;
    let after = cursor.after.unwrap_or(0);
    let (mut page, mut last, mut out) = (Vec::new(), 0, Fields::new());
    for (place, item) in items {
        if place <= after {
            continue;
        }
        if page.len() == cursor.limit {
            cursor.next(q, &mut out, last);
            break;
        }
        page.push(Raw::Object(item));
        last = place;
    }
    out.insert(member.into(), Raw::Array(page));
    attach::output(q, out)
}
