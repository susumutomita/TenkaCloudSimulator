//! Query metadata adapter. Only the creation reply contains temporary display
//! material. No secret is persisted or accepted as a signing credential.
use super::{Params, Result, caller, failure, rules, xml::escape};
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD},
};
use rules::users::{self, PREFIX};
use rusqlite::{Connection, OptionalExtension, Transaction, TransactionBehavior};
use tenka_sim_core::{
    Host, id,
    policy::{Decision, PolicyContext},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

fn timestamp(host: &dyn Host) -> Result<String> {
    OffsetDateTime::from_unix_timestamp(host.unix_millis().div_euclid(1000))
        .map_err(|_| failure())?
        .format(&Rfc3339)
        .map_err(|_| failure())
}
fn user(name: &str, id: &str, date: &str) -> String {
    let name = escape(name);
    format!(
        "<Path>/</Path><UserName>{name}</UserName><UserId>{}</UserId><Arn>{PREFIX}{name}</Arn><CreateDate>{}</CreateDate>",
        escape(id),
        escape(date)
    )
}
fn key(name: &str, id: &str, status: &str, date: &str) -> String {
    format!(
        "<UserName>{}</UserName><AccessKeyId>{}</AccessKeyId><Status>{}</Status><CreateDate>{}</CreateDate>",
        escape(name),
        escape(id),
        escape(status),
        escape(date)
    )
}

fn cursor(raw: &str, name: &str) -> Result<String> {
    let invalid = || rules::Error::invalid("Invalid IAM pagination marker.");
    let value = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        NO_PAD.with_decode_allow_trailing_bits(true),
    )
    .decode(raw.replace(['\r', '\n'], ""))
    .map_err(|_| invalid())?;
    let (prefix, suffix) = std::str::from_utf8(&value)
        .ok()
        .and_then(|s| s.split_once('\0'))
        .ok_or_else(invalid)?;
    if prefix != name
        || !(if name.is_empty() {
            users::name(suffix)
        } else {
            users::id(suffix)
        })
    {
        return Err(invalid().into());
    }
    Ok(suffix.to_owned())
}
fn list(tx: &Transaction<'_>, name: &str, params: &Params) -> Result<String> {
    let max = match params.get("MaxItems") {
        Some(raw) => raw
            .parse::<i64>()
            .ok()
            .filter(|n| (1..=1000).contains(n))
            .ok_or_else(|| rules::Error::invalid("MaxItems must be 1–1000."))?,
        None => 100,
    };
    let after = params
        .get("Marker")
        .map(|s| cursor(s, name))
        .transpose()?
        .unwrap_or_default();
    let (container, sql) = if name.is_empty() {
        (
            "Users",
            "SELECT name,user_id,created FROM aws_iam_users WHERE name>?1 AND ?2='' ORDER BY name LIMIT ?3",
        )
    } else {
        (
            "AccessKeyMetadata",
            "SELECT key_id,status,created FROM aws_iam_access_keys WHERE key_id>?1 AND user_name=?2 ORDER BY key_id LIMIT ?3",
        )
    };
    let mut stmt = tx.prepare(sql)?;
    let rows = stmt
        .query_map((&after, name, max + 1), |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, String>(1)?,
                r.get::<_, String>(2)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let more = rows.len() > max as usize;
    let mut out = format!("<{container}>");
    for (first, second, date) in rows.iter().take(max as usize) {
        let fields = if name.is_empty() {
            user(first, second, date)
        } else {
            key(name, first, second, date)
        };
        out.push_str(&format!("<member>{fields}</member>"));
    }
    out.push_str(&format!("</{container}><IsTruncated>{more}</IsTruncated>"));
    if more {
        let marker = URL_SAFE_NO_PAD.encode(format!("{name}\0{}", rows[max as usize - 1].0));
        out.push_str(&format!("<Marker>{marker}</Marker>"));
    }
    Ok(out)
}

pub(super) fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    action: &str,
    params: &Params,
    header: &mut Option<&'static str>,
    proof: Option<&crate::sdk::Verified>,
) -> Result<Option<String>> {
    let field = |k: &str| params.get(k).map(String::as_str).unwrap_or_default();
    let requested = field("UserName");
    users::validate(
        action,
        requested,
        params
            .get("Path")
            .or_else(|| params.get("PathPrefix"))
            .map(String::as_str),
    )?;
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let found = if matches!(action, "ListUsers" | "CreateUser") {
        Ok(Some(requested.to_owned()))
    } else {
        tx.query_row(
            "SELECT name FROM aws_iam_users WHERE name=?",
            [requested],
            |r| r.get::<_, String>(0),
        )
        .optional()
    };
    let target = if action == "ListUsers" {
        "*".to_owned()
    } else {
        format!(
            "{PREFIX}{}",
            found
                .as_ref()
                .ok()
                .and_then(Option::as_deref)
                .unwrap_or(requested)
        )
    };
    let mut values = PolicyContext::new();
    if let Some(proof) = proof {
        values.insert("aws:userid".into(), proof.caller().0.into());
    }
    let decision = caller(&tx, host, principal, proof)?.decision_known(
        &format!("iam:{action}"),
        &target,
        &values,
        &[],
    );
    *header = Some(decision.as_str());
    if decision != Decision::Allowed {
        return Err(rules::Error::new(
            "AccessDenied",
            format!("IAM evaluation: {}", decision.as_str()),
        )
        .into());
    }
    let name = found?.ok_or_else(|| rules::Error::missing("IAM user not found."))?;
    let suffix = || {
        id::random_hex::<8>(host)
            .map(|s| s.to_ascii_uppercase())
            .map_err(|_| failure())
    };
    let result = match action {
        "CreateUser" => {
            let uid = format!("AIDA{}", suffix()?);
            let date = timestamp(host)?;
            if tx.execute("INSERT INTO aws_iam_users(name,user_id,created) VALUES(?,?,?) ON CONFLICT(name) DO NOTHING",(&name,&uid,&date))?!=1{return Err(rules::Error::new("EntityAlreadyExists","IAM user already exists.").into())}
            Some(format!("<User>{}</User>", user(&name, &uid, &date)))
        }
        "CreateAccessKey" => {
            let kid = format!("SIMK{}", suffix()?);
            let material = id::random_hex::<20>(host).map_err(|_| failure())?;
            let date = timestamp(host)?;
            if tx.execute("INSERT INTO aws_iam_access_keys(key_id,user_name,status,created) SELECT ?1,?2,'Active',?3 WHERE (SELECT count(*) FROM aws_iam_access_keys WHERE user_name=?2)<2",(&kid,&name,&date))?!=1{return Err(rules::Error::limit("IAM users can have at most two access keys.").into())}
            Some(format!(
                "<AccessKey>{}<SecretAccessKey>{material}</SecretAccessKey></AccessKey>",
                key(&name, &kid, "Active", &date)
            ))
        }
        "UpdateAccessKey" => {
            let kid = field("AccessKeyId");
            let status = field("Status");
            users::update(kid, status)?;
            if tx.execute(
                "UPDATE aws_iam_access_keys SET status=? WHERE user_name=? AND key_id=?",
                (status, &name, kid),
            )? != 1
            {
                return Err(
                    rules::Error::missing("Access key not found for this IAM user.").into(),
                );
            }
            None
        }
        "ListUsers" | "ListAccessKeys" => Some(list(&tx, &name, params)?),
        _ => return Err(failure()),
    };
    tx.commit()?;
    Ok(result)
}

// Only persisted identifiers and recognized states belong in audit metadata.
// UpdateAccessKey changes neither identifier. The connection is still locked.
pub(super) fn audit(
    db: &mut Connection,
    host: &dyn Host,
    request: &http::Request<Vec<u8>>,
    principal: &str,
    params: &Params,
    request_id: &str,
    error: Option<&str>,
) {
    use crate::parameters::{audit::NativeEvent, wire::encode};
    use serde_json::json;
    let mut fields = serde_json::Value::Null;
    let mut resources = Vec::new();
    for (field, key, kind, query) in [
        (
            "UserName",
            "userName",
            "AWS::IAM::User",
            "SELECT name FROM aws_iam_users WHERE name=?",
        ),
        (
            "AccessKeyId",
            "accessKeyId",
            "AWS::IAM::AccessKey",
            "SELECT key_id FROM aws_iam_access_keys WHERE key_id=?",
        ),
    ] {
        if let Some(raw) = params.get(field)
            && let Ok(name) = db.query_row(query, [raw], |row| row.get::<_, String>(0))
        {
            fields[key] = json!(name);
            resources.push(format!(
                r#"{{"ResourceType":"{kind}","ResourceName":{}}}"#,
                encode(&name)
            ));
        }
    }
    if let Some(status) = params.get("Status").filter(|s| users::status(s)) {
        fields["status"] = json!(status)
    }
    NativeEvent {
        request,
        region: "us-east-1",
        principal,
        error,
        source: "iam.amazonaws.com",
        name: "UpdateAccessKey",
        fields,
        resources: format!("[{}]", resources.join(",")),
    }
    .record(db, host, request_id);
}
