//! The resource policy of a cluster. It is stored and returned and never
//! decides about access. The one thing read from it is whether its Deny
//! statements lock the caller out of changing it.
use super::{Call, allowed, change, conflict, find, invalid, missing, once};
use rusqlite::{Connection, OptionalExtension as _, params};
use serde_json::value::RawValue;
use tenka_sim_aws_catalog::{
    attach::{Input, text},
    dispatch::Fields,
    raw::{self, Raw},
    references::Result,
    store::{self, Row},
    value::Failure,
};
use tenka_sim_rules::policy::{Decision, Policy};

type Checked<T> = std::result::Result<T, Failure>;

/// An element that is one string or a list of them, without variables.
fn strings(value: Option<&Raw>) -> Option<Vec<String>> {
    let list = match value? {
        Raw::Array(list) => list.as_slice(),
        one => std::slice::from_ref(one),
    };
    let strings = list.iter().map(|item| match item {
        Raw::String(text) if !text.is_empty() && !text.contains("${") => Some(text.clone()),
        _ => None,
    });
    strings
        .collect::<Option<Vec<_>>>()
        .filter(|strings| !strings.is_empty())
}

/// Who asks: the account and the name of the principal.
pub(super) struct Caller<'a> {
    pub account: &'a str,
    pub name: &'a str,
}
impl Caller<'_> {
    /// Whether a principal of a policy is this caller, its account or one of
    /// the sessions of its role.
    fn is(&self, principal: &str) -> bool {
        let Self { account, name } = self;
        let iam = principal
            .strip_prefix("arn:aws:iam::")
            .and_then(|rest| rest.strip_prefix(account));
        principal == *account
            || iam.is_some_and(|rest| {
                let named = rest.strip_prefix(":role/").or(rest.strip_prefix(":user/"));
                rest == ":root" || named == Some(name)
            })
            || principal.starts_with(&format!(
                "arn:aws:sts::{account}:assumed-role/{name}/"
            ))
    }
}

pub(super) fn check(
    q: &Call<'_, '_, '_, '_>,
    text: &str,
    arn: &str,
    bypass: bool,
) -> Checked<()> {
    let caller = Caller {
        account: q.env.account,
        name: q.call.principal,
    };
    let denied = denials(text, &caller)?;
    if bypass || !locks(denied, arn) {
        return Ok(());
    }
    Err(invalid("The policy denies the caller both dsql:PutClusterPolicy and dsql:DeleteClusterPolicy on this cluster; set bypassPolicyLockoutSafetyCheck to accept that."))
}

/// Whether statements keep the caller from changing and from deleting the
/// policy. A condition counts as met: it is not among the statements.
pub(super) fn locks(denied: Vec<[Vec<String>; 2]>, arn: &str) -> bool {
    let policy = Policy::denying(denied);
    ["dsql:PutClusterPolicy", "dsql:DeleteClusterPolicy"]
        .iter()
        .all(|action| policy.evaluate(action, arn) == Decision::ExplicitDeny)
}

/// The actions and resources that a well-formed policy denies to the caller.
pub(super) fn denials(text: &str, caller: &Caller<'_>) -> Checked<Vec<[Vec<String>; 2]>> {
    let document = serde_json::from_str::<&RawValue>(text)
        .ok()
        .and_then(|document| raw::json_object(document.get().as_bytes()).ok())
        .ok_or_else(|| invalid("The policy must be one JSON object."))?;
    for element in document.keys() {
        if !matches!(element.as_str(), "Version" | "Id" | "Statement") {
            return Err(invalid(format!(
                "The policy element {element} is not supported."
            )));
        }
    }
    if self::text(&document, "Version") != "2012-10-17" {
        return Err(invalid("The policy Version must be 2012-10-17."));
    }
    let statements = match document.get("Statement") {
        Some(Raw::Array(statements)) => statements.as_slice(),
        Some(one @ Raw::Object(_)) => std::slice::from_ref(one),
        _ => &[],
    };
    if statements.is_empty() {
        return Err(invalid("The policy needs at least one statement."));
    }
    let empty = Fields::new();
    let mut denied = Vec::new();
    for (at, statement) in statements.iter().enumerate() {
        let statement = match statement {
            Raw::Object(statement) => statement,
            _ => &empty,
        };
        denied.extend(denial(at + 1, statement, caller)?);
    }
    Ok(denied)
}

/// Check one statement and give what it denies to the caller.
fn denial(
    number: usize,
    statement: &Fields,
    caller: &Caller<'_>,
) -> Checked<Option<[Vec<String>; 2]>> {
    for element in statement.keys() {
        match element.as_str() {
            "Sid" | "Effect" | "Principal" | "Action" | "Resource" | "Condition" => {}
            "NotPrincipal" | "NotResource" => {
                return Err(invalid(format!(
                    "Aurora DSQL does not support {element} in a cluster policy."
                )));
            }
            _ => {
                return Err(invalid(format!(
                    "The simulator does not analyse the statement element {element}."
                )));
            }
        }
    }
    let effect = text(statement, "Effect");
    if !matches!(effect, "Allow" | "Deny") {
        return Err(invalid(format!(
            "Statement {number} needs Effect Allow or Deny."
        )));
    }
    let principals = principals(number, statement.get("Principal"))?;
    let actions = strings(statement.get("Action"));
    let resources = strings(statement.get("Resource"));
    let (Some(actions), Some(resources)) = (actions, resources) else {
        return Err(invalid(format!(
            "Statement {number} needs Action and Resource as plain strings without policy variables."
        )));
    };
    if !matches!(
        statement.get("Condition"),
        None | Some(Raw::Object(_))
    ) {
        return Err(invalid(format!(
            "Statement {number} has a Condition that is not an object."
        )));
    }
    let public = principals.iter().any(|principal| principal == "*");
    if effect == "Allow" {
        // Conditions are not evaluated, so none can narrow the grant.
        if public {
            return Err(invalid(format!(
                "Statement {number} grants public access through a wildcard principal."
            )));
        }
        return Ok(None);
    }
    let own = public || principals.iter().any(|principal| caller.is(principal));
    Ok(own.then_some([actions, resources]))
}

fn principals(number: usize, value: Option<&Raw>) -> Checked<Vec<String>> {
    let named = match value {
        Some(Raw::String(all)) if all == "*" => return Ok(vec![all.clone()]),
        Some(Raw::Object(named)) => Some(named),
        _ => None,
    };
    if named.is_some_and(|named| named.contains_key("Service")) {
        return Err(invalid("A cluster policy cannot name a service principal."));
    }
    named
        .filter(|named| named.len() == 1)
        .and_then(|named| strings(named.get("AWS")))
        .ok_or_else(|| {
            invalid(format!(
                "Statement {number} needs a Principal that is \"*\" or lists AWS principals."
            ))
        })
}

/// The stored policy of a cluster. The record stays when the policy is
/// deleted, so that a later one continues its versions.
#[derive(Default)]
struct Stored {
    policy: String,
    version: i64,
    present: bool,
}

fn stored(db: &Connection, row: &Row) -> store::Result<Stored> {
    let found = db.query_row(
        "SELECT policy,version,present FROM aws_dsql_policies WHERE region=? AND cluster=?",
        [&row.region, &row.id],
        |row| {
            Ok(Stored {
                policy: row.get(0)?,
                version: row.get(1)?,
                present: row.get(2)?,
            })
        },
    );
    Ok(found.optional()?.unwrap_or_default())
}

/// Refuse a change of a policy version that is not the current one.
fn expected(q: &Call<'_, '_, '_, '_>, row: &Row, stored: &Stored) -> Checked<()> {
    let Some(Raw::String(version)) = q.input.get("expectedPolicyVersion") else {
        return Ok(());
    };
    if stored.present && *version == stored.version.to_string() {
        return Ok(());
    }
    Err(conflict(
        &row.id,
        format!(
            "expectedPolicyVersion {version} is not the current policy version of cluster {}.",
            row.id
        ),
    ))
}

fn none(row: &Row) -> Failure {
    let message = format!("The cluster {} has no resource-based policy.", row.id);
    missing(&row.id, "policy", message)
}

fn version(version: i64) -> Fields {
    Fields::from([("policyVersion".into(), Raw::String(version.to_string()))])
}

/// A policy is not part of the record of its cluster, so the revision of the
/// record does not guard it: the cluster is read in the transaction, or a
/// policy could be stored for one that another request just removed.
pub(super) fn put(q: &mut Call<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    let id = allowed(q)?;
    let text = text(q.input, "policy");
    let bypass = q.input.get("bypassPolicyLockoutSafetyCheck") == Some(&Raw::Bool(true));
    change(q, |q, tx| {
        let row = find(tx, &q.call.region, id)?;
        check(q, text, &row.arn, bypass)?;
        once(q, tx, input, |q| {
            let stored = stored(tx, &row)?;
            expected(q, &row, &stored)?;
            let next = stored.version.saturating_add(1);
            tx.execute(
                "INSERT OR REPLACE INTO aws_dsql_policies VALUES(?,?,?,?,1)",
                params![row.region, row.id, text, next],
            )
            .map_err(store::Error::from)?;
            Ok(version(next))
        })
    })
}

pub(super) fn get(q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
    let id = allowed(q)?;
    let row = find(q.db, &q.call.region, id)?;
    let stored = stored(q.db, &row)?;
    if !stored.present {
        return Err(none(&row).into());
    }
    let mut answer = version(stored.version);
    answer.insert("policy".into(), Raw::String(stored.policy));
    Ok(answer)
}

pub(super) fn delete(q: &mut Call<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    let id = allowed(q)?;
    change(q, |q, tx| {
        let row = find(tx, &q.call.region, id)?;
        once(q, tx, input, |q| {
            let stored = stored(tx, &row)?;
            if !stored.present {
                return Err(none(&row).into());
            }
            expected(q, &row, &stored)?;
            tx.execute(
                "UPDATE aws_dsql_policies SET policy='', present=0 WHERE region=? AND cluster=?",
                [&row.region, &row.id],
            )
            .map_err(store::Error::from)?;
            Ok(version(stored.version))
        })
    })
}
