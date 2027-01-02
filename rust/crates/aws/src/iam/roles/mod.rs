//! Native IAM role operations. Query ingress validates the version and the
//! operation's field set before handing over decoded, single-valued parameters.
use rusqlite::{Connection, OptionalExtension, TransactionBehavior};
use std::collections::BTreeMap;
use tenka_sim_core::{
    Host,
    policy::{Decision, Identities},
};
use tenka_sim_rules::roles as rules;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) mod cfn;
pub(crate) mod document;
pub mod http;
mod policies;
mod profiles;
mod store;
#[cfg(test)]
mod tests;
mod users;
pub(crate) mod xml;

pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("capabilities.json")).expect("IAM capabilities")
}

#[derive(Debug, PartialEq, Eq)]
pub struct Error {
    pub code: &'static str,
    pub message: String,
}
type Result<T> = std::result::Result<T, Error>;
#[derive(Debug, Default)]
pub struct Params {
    fields: BTreeMap<String, String>,
    invalid_description: bool,
}
impl std::ops::Deref for Params {
    type Target = BTreeMap<String, String>;
    fn deref(&self) -> &Self::Target {
        &self.fields
    }
}
impl From<BTreeMap<String, String>> for Params {
    fn from(fields: BTreeMap<String, String>) -> Self {
        Self {
            fields,
            invalid_description: false,
        }
    }
}
type Response = (Option<&'static str>, Result<Option<String>>);

fn failure() -> Error {
    Error {
        code: "ServiceFailure",
        message: "Local IAM state operation failed.".into(),
    }
}

impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        failure()
    }
}

impl From<rules::Error> for Error {
    fn from(e: rules::Error) -> Self {
        Self {
            code: e.code,
            message: e.message,
        }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Role {
    pub name: String,
    pub id: String,
    pub trust: String,
    pub created: String,
    pub description: String,
    pub duration: i64,
    pub boundary: String,
}

impl Role {
    pub fn arn(&self) -> String {
        format!("{}{}", rules::PREFIX, self.name)
    }
    pub fn trust_allows(
        &self,
        account: &str,
        principal: &str,
        arn: &str,
        external: &str,
    ) -> Result<bool> {
        Ok(document::trust(&self.trust)?.allows(account, principal, arn, external))
    }
}

fn row(r: &rusqlite::Row<'_>) -> rusqlite::Result<Role> {
    Ok(Role {
        name: r.get(0)?,
        id: r.get(1)?,
        trust: r.get(2)?,
        created: r.get(3)?,
        description: r.get(4)?,
        duration: r.get(5)?,
        boundary: String::new(),
    })
}

fn validate_date(mut role: Role) -> Result<Role> {
    role.created = OffsetDateTime::parse(&role.created, &Rfc3339)
        .map_err(|_| failure())?
        .format(&Rfc3339)
        .map_err(|_| failure())?;
    Ok(role)
}

fn read(db: &Connection, name: &str, deleted: bool) -> Result<Role> {
    let role = db
        .query_row(
            "SELECT r.name,r.role_id,trust,created,description,duration,b.policy_name
             FROM aws_iam_roles r
             LEFT JOIN aws_iam_role_boundaries b ON b.role_name=r.name AND b.role_id=r.role_id
             WHERE r.name=? AND deleted=?",
            (name, deleted),
            |r| {
                let mut role = row(r)?;
                if let Some(key) = r.get::<_, Option<String>>(6)? {
                    role.boundary = rules::boundary_arn(&key)
                }
                Ok(role)
            },
        )
        .optional()?
        .ok_or_else(|| rules::Error::missing("The role does not exist."))?;
    validate_date(role)
}

pub fn get(db: &Connection, name: &str) -> Result<Role> {
    read(db, name, false)
}

pub fn query(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    action: &str,
    params: &Params,
) -> Response {
    query_with_identity(db, host, principal, action, params, None)
}

fn query_with_identity(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    action: &str,
    params: &Params,
    proof: Option<&crate::sdk::Verified>,
) -> Response {
    let mut decision = None;
    let result = dispatch(db, host, principal, action, params, &mut decision, proof);
    (decision, result)
}

fn caller(
    tx: &rusqlite::Transaction<'_>,
    host: &dyn Host,
    principal: &str,
    proof: Option<&crate::sdk::Verified>,
) -> Result<tenka_sim_core::policy::Snapshot> {
    Ok(match proof.and_then(|p| p.role()) {
        Some(session) => session
            .snapshot(tx)
            .filter(|_| session.expires() > host.unix_millis())
            .ok_or_else(failure)?,
        None => Identities::snapshot_in(tx, principal).map_err(|_| failure())?,
    })
}

fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    action: &str,
    params: &Params,
    header: &mut Option<&'static str>,
    proof: Option<&crate::sdk::Verified>,
) -> Result<Option<String>> {
    if rules::policies::fields(action).is_some() {
        return policies::dispatch(db, host, principal, action, params, header, proof);
    }
    if rules::users::fields(action).is_some() {
        return users::dispatch(db, host, principal, action, params, header, proof);
    }
    if rules::profiles::fields(action).is_some() {
        return profiles::dispatch(db, host, principal, action, params, header, proof);
    }
    let field = |key: &str| params.get(key).map(String::as_str).unwrap_or_default();
    let name = field("RoleName");
    let boundary = field("PermissionsBoundary");
    rules::check(
        action,
        name,
        params.get("PermissionsBoundary").map(String::as_str),
    )?;
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    // Do not disclose a missing role before evaluating the caller's policy.
    let lookup = (!matches!(action, "CreateRole" | "ListRoles")).then(|| get(&tx, name));
    let current = lookup.as_ref().and_then(|v| v.as_ref().ok());
    let resource = if name.is_empty() {
        "*".into()
    } else {
        current.map_or_else(|| format!("{}{name}", rules::PREFIX), Role::arn)
    };
    let (mut values, absent) =
        rules::conditions(action, boundary, current.map_or("", |r| &r.boundary));
    if let Some(proof) = proof {
        values.insert("aws:userid".into(), proof.caller().0.into());
    }
    let snapshot = caller(&tx, host, principal, proof)?;
    let decision = snapshot.decision_known(&format!("iam:{action}"), &resource, &values, &absent);
    *header = Some(decision.as_str());
    if decision != Decision::Allowed {
        return Err(rules::Error::new(
            "AccessDenied",
            format!("IAM evaluation: {}", decision.as_str()),
        )
        .into());
    }
    let expected = lookup.transpose()?;
    let max = rules::max_items(field("MaxItems"))?;
    let cursor = xml::cursor(field("Marker"), action)?;
    if action == "ListRoles" {
        if !matches!(field("PathPrefix"), "" | "/") {
            return Err(
                rules::Error::new("NotImplemented", "Only root-path roles are supported.").into(),
            );
        }
        let mut list = tx.prepare(
            "SELECT name,role_id,trust,created,description,duration
             FROM aws_iam_roles
             WHERE deleted=0 AND name>? COLLATE NOCASE
             ORDER BY name COLLATE NOCASE LIMIT ?",
        )?;
        let rows = list
            .query_map((&cursor, max as i64 + 1), row)?
            .map(|r| validate_date(r?))
            .collect::<Result<Vec<_>>>()?;
        return Ok(Some(xml::roles(&rows, max)));
    }
    if action == "GetRole" {
        return Ok(Some(xml::role(&expected.ok_or_else(failure)?)));
    }
    let mut response = None;
    if action == "CreateRole" {
        let desc = field("Description");
        let duration = rules::duration(
            field("Path"),
            field("MaxSessionDuration"),
            (!params.invalid_description).then_some(desc),
        )?;
        let mut role = store::create(
            &tx,
            host,
            name,
            field("AssumeRolePolicyDocument"),
            desc,
            duration,
        )?;
        if !boundary.is_empty() {
            store::set_boundary(&tx, &mut role, boundary)?;
        }
        response = Some(xml::role(&role));
    } else {
        let expected = expected.ok_or_else(failure)?;
        let mut role = get(&tx, &expected.name)?;
        if role.id != expected.id {
            return Err(rules::Error::missing(
                "The preauthorized role incarnation no longer exists.",
            )
            .into());
        }
        let policy = field("PolicyName");
        let document = field("PolicyDocument");
        match action {
            "PutRolePolicy" | "DeleteRolePolicy" => store::mutate(
                &tx,
                &role,
                policy,
                (action == "PutRolePolicy").then_some(document),
            )?,
            "GetRolePolicy" => {
                let raw = tx
                    .query_row(
                        "SELECT document FROM aws_iam_role_policies WHERE role_name=? AND name=?",
                        (&role.name, policy),
                        |r| r.get::<_, String>(0),
                    )
                    .optional()?
                    .ok_or_else(store::missing)?;
                response = Some(xml::policy(&role.name, policy, &raw));
            }
            "ListRolePolicies" => {
                let mut list = tx.prepare(
                    "SELECT name
                     FROM aws_iam_role_policies
                     WHERE role_name=? AND name>?
                     ORDER BY name LIMIT ?",
                )?;
                let names = list
                    .query_map((&role.name, cursor, max as i64 + 1), |r| {
                        r.get::<_, String>(0)
                    })?
                    .collect::<rusqlite::Result<Vec<_>>>()?;
                response = Some(xml::names(&names, max));
            }
            "DeleteRole" => store::delete(&tx, &role)?,
            "UpdateAssumeRolePolicy" => {
                document::trust(document)?;
                store::one(tx.execute(
                    "UPDATE aws_iam_roles SET trust=? WHERE name=? AND role_id=? AND deleted=0",
                    (document, &role.name, &role.id),
                )?)?;
            }
            "PutRolePermissionsBoundary" | "DeleteRolePermissionsBoundary" => {
                store::set_boundary(&tx, &mut role, boundary)?
            }
            _ => return Err(failure()),
        }
    }
    tx.commit()?;
    Ok(response)
}

/// Whether a trust policy lets a service assume its role without a condition. One
/// that does not parse trusts nobody.
pub fn trusts(document: &str, service: &str) -> bool {
    document::trust(document).is_ok_and(|trust| trust.allows_service(service))
}

/// The name of a live role that trusts the service without a condition.
pub fn trusted_by(db: &Connection, arn: &str, service: &str) -> Result<Option<String>> {
    let Some(name) = arn.strip_prefix(rules::PREFIX) else {
        return Ok(None);
    };
    match get(db, name) {
        Ok(role) => Ok(trusts(&role.trust, service).then_some(role.name)),
        Err(error) if error.code == "NoSuchEntity" => Ok(None),
        Err(error) => Err(error),
    }
}

/// The current generations of the roles and the customer-managed policy that
/// a budget proposal names. None when one of them is absent, or when the
/// execution role does not trust AWS Budgets without a condition.
pub fn budget_targets(
    tx: &rusqlite::Transaction<'_>,
    execution: &str,
    role: &str,
    policy: &str,
) -> Result<Option<[String; 3]>> {
    let found = |role: Result<Role>| match role {
        Ok(role) => Ok(Some(role)),
        Err(error) if error.code == "NoSuchEntity" => Ok(None),
        Err(error) => Err(error),
    };
    let Some(name) = execution.strip_prefix(rules::PREFIX) else {
        return Ok(None);
    };
    if !policy.starts_with("arn:aws:iam::000000000000:policy/") {
        return Ok(None);
    }
    let (Some(execution), Some(target)) = (found(get(tx, name))?, found(get(tx, role))?) else {
        return Ok(None);
    };
    if !document::trust(&execution.trust)?.allows_service_outright("budgets.amazonaws.com") {
        return Ok(None);
    }
    match store::policies::get(tx, policy) {
        Ok(policy) => Ok(Some([execution.id, target.id, policy.id])),
        Err(error) if error.code == "NoSuchEntity" => Ok(None),
        Err(error) => Err(error),
    }
}

/// Read the live profile generation in the same transaction as the lease.
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub(crate) fn guest_profile(
    tx: &rusqlite::Transaction<'_>,
    name: &str,
) -> crate::ec2::lease::Result<Option<(String, String)>> {
    Ok(
        profiles::state::read_with_errors::<crate::ec2::lease::Error>(tx, name)?
            .filter(|p| !p.deleted)
            .map(|p| (p.name, p.id)),
    )
}

/// The role that a live generation of an instance profile holds now, with
/// whether it trusts Amazon EC2.
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub(crate) fn instance_role(
    tx: &rusqlite::Transaction<'_>,
    name: &str,
    id: &str,
) -> Result<Option<(Role, bool)>> {
    let Some(role) = profiles::state::read(tx, name)?
        .filter(|p| !p.deleted && p.id == id)
        .and_then(|p| p.role)
    else {
        return Ok(None);
    };
    let trusted = document::trust(&role.trust)?.allows_service("ec2.amazonaws.com");
    Ok(Some((role, trusted)))
}
