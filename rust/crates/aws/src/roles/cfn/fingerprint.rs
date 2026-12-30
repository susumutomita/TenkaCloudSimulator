//! The hashes include the exact encoding/json field order and Go HTML escaping.
//! A permissions boundary is owned separately from the role.
use super::*;
use crate::sdk::digest_text;
use rusqlite::OptionalExtension;
use serde::Serialize;
use tenka_sim_core::policy::Policy;
use tenka_sim_rules::roles as rules;

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Metadata<'a> {
    role_name: &'a str,
    #[serde(rename = "RoleID")]
    role_id: &'a str,
    arn: String,
    path: &'static str,
    create_date: &'a str,
    assume_role_policy_document: &'a str,
    description: &'a str,
    max_session_duration: i64,
}

fn hash(raw: &str) -> String {
    digest_text(raw.as_bytes())
}

fn without_boundary(raw: String) -> Result<String> {
    if raw.is_empty() {
        return Ok(raw);
    }
    let policy = Policy::parse_role(raw.as_bytes()).map_err(|_| invalid())?;
    let normalized = policy.document().map_err(|_| invalid())?;
    #[derive(serde::Deserialize)]
    #[serde(rename_all = "PascalCase")]
    struct Aggregate<'a> {
        #[serde(borrow)]
        statement: Option<Vec<&'a serde_json::value::RawValue>>,
        #[serde(borrow)]
        boundary: Option<&'a serde_json::value::RawValue>,
    }
    let data: Aggregate<'_> = serde_json::from_str(&normalized).map_err(|_| invalid())?;
    if data.boundary.is_none() {
        return Ok(raw);
    }
    let statements = data.statement.unwrap_or_default();
    if statements.is_empty() {
        return Ok(String::new());
    }
    Ok(format!(
        r#"{{"Version":"2012-10-17","Statement":{}}}"#,
        encode(&statements)
    ))
}

pub(super) fn requested(
    tx: &Transaction<'_>,
    role: &Role,
    p: &Value,
    retired: bool,
) -> Result<Vec<String>> {
    let all = store::managed::attached(tx, role)?;
    let requested = items(p, "ManagedPolicyArns");
    // Pinned builtins must remain valid after the final attachment is removed.
    for arn in requested {
        let arn = arn.as_str().ok_or_else(invalid)?;
        ensure(rules::boundary_key(arn).is_some_and(|key| key.starts_with("/aws/")))?;
        policies::get(tx, arn)?;
    }
    if retired {
        ensure(all.is_empty())?;
        return Ok(Vec::new());
    }
    if all.len() != requested.len() {
        return Err(Error(
            "DeleteConflict",
            "Native IAM managed attachments differ from the requested stack state.".into(),
        ));
    }
    let mut parts = Vec::new();
    for (reference, arn) in all.into_iter().zip(requested) {
        let arn = arn.as_str().ok_or_else(invalid)?;
        ensure(rules::boundary_arn(&reference.key) == arn)?;
        let (policy, versions) = policies::versions(tx, arn)?;
        let first = versions.first().ok_or_else(invalid)?;
        parts.push(encode(&[
            arn,
            &policy.id,
            &policy.default_version,
            &first.document,
        ]));
    }
    Ok(parts)
}
type Fingerprint = (String, String, bool);

fn policy(tx: &Transaction<'_>, arn: &str, id: &str) -> Result<Fingerprint> {
    let key = arn.strip_prefix(PREFIX).ok_or_else(invalid)?;
    let (metadata,deleted)=tx.query_row("SELECT name,policy_id,path,description,created,deleted FROM aws_iam_managed_policies WHERE name=?",[key],|row|{
 let field=|i:usize|row.get::<_,String>(i);
 Ok(([field(0)?,field(1)?,field(2)?,field(3)?,field(4)?],row.get::<_,bool>(5)?))
 })?;
    ensure(metadata[0] == key && metadata[1] == id)?;
    let saved = if deleted {
        "null".into()
    } else {
        let (_, versions) = policies::versions(tx, arn)?;
        let state: Vec<_> = versions
            .into_iter()
            .map(|v| (v.id, v.is_default, v.document))
            .collect();
        encode(&state)
    };
    Ok((hash(&encode(&metadata)), hash(&saved), deleted))
}

pub(super) fn read(tx: &Transaction<'_>, r: &Resource) -> Result<Fingerprint> {
    let name = &r.physical_id;
    let id = text(marker(r)?, "Generation");
    let (metadata, deleted, query, role) = match r.kind.as_str() {
        POLICY => return policy(tx, name, id),
        ROLE => {
            let flag: i64 = tx
                .query_row(
                    "SELECT deleted FROM aws_iam_roles WHERE name=?",
                    [name],
                    |r| r.get(0),
                )
                .optional()?
                .ok_or_else(|| Error("NoSuchEntity", "The role does not exist.".into()))?;
            ensure(matches!(flag, 0 | 1))?;
            let role = super::super::read(tx, name, flag == 1)?;
            ensure(role.name == *name && role.id == id)?;
            let meta = encode(&Metadata {
                role_name: name,
                role_id: id,
                arn: role.arn(),
                path: "/",
                create_date: &role.created,
                assume_role_policy_document: &role.trust,
                description: &role.description,
                max_session_duration: role.duration,
            });
            (
                meta,
                flag == 1,
                "SELECT name,document FROM aws_iam_role_policies WHERE role_name=? ORDER BY name",
                Some(role),
            )
        }
        PROFILE => {
            let p = profile(tx, name)?;
            ensure(p.name == *name && p.id == id)?;
            (
                encode(&[p.name, p.id, p.created]),
                p.deleted,
                "SELECT role_name,role_id FROM aws_iam_instance_profile_roles WHERE profile_name=? ORDER BY role_name",
                None,
            )
        }
        _ => return Err(invalid()),
    };
    let meta = hash(&metadata);
    let mut parts = vec![metadata];
    let mut stmt = tx.prepare(query)?;
    let rows = stmt.query_map([name], |row| {
        Ok([row.get::<_, String>(0)?, row.get::<_, String>(1)?])
    })?;
    for pair in rows {
        parts.push(encode(&pair?));
    }
    if let Some(role) = role {
        parts.extend(requested(tx, &role, &r.properties, deleted)?);
        let raw = tx
            .query_row(
                "SELECT document FROM identity_policies WHERE name=?",
                [name],
                |row| row.get(0),
            )
            .optional()?
            .unwrap_or_default();
        parts.push(encode(&without_boundary(raw)?));
    }
    Ok((meta, hash(&format!("[{}]", parts.join(","))), deleted))
}
