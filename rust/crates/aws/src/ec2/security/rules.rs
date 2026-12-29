//! Catalog EC2 actions use a separate request envelope and tagged IAM check.
mod change;
pub(in crate::ec2) mod input;
use super::{
    BTreeMap, Decision, Host, OptionalExtension, Snapshot, Transaction, escape, params, store,
};
use crate::ec2::Failure as Error;
use http::Response;
use serde_json::Value;
use std::fmt::Write;
type Result<T> = std::result::Result<T, Error>;
pub(in crate::ec2) type Fields = BTreeMap<Vec<u8>, Vec<Vec<u8>>>;
fn err(code: &'static str, message: impl Into<String>) -> Error {
    Error::invalid(code, &message.into())
}
fn invalid(message: impl Into<String>) -> Error {
    err("InvalidParameterValue", message)
}
fn internal() -> Error {
    Error::internal()
}
#[derive(Debug, Clone, Default, PartialEq, Eq)]
struct Permission {
    egress: bool,
    protocol: String,
    from: i64,
    to: i64,
    source: String,
    description: String,
}
#[derive(Debug, Clone, Default, PartialEq, Eq)]
struct Query {
    action: String,
    group: String,
    rules: Vec<Permission>,
    ids: Vec<String>,
    dry: bool,
    tags: BTreeMap<String, String>,
}

// The revoked shape omits ownership, ARN, tag set and nested group data.
// Never take XML element names from persisted JSON.
fn xml(out: &mut String, item: &Value, revoke: bool) {
    for key in [
        "CidrIpv4",
        "CidrIpv6",
        "Description",
        "FromPort",
        "GroupId",
        "GroupOwnerId",
        "IpProtocol",
        "IsEgress",
        "PrefixListId",
        "ReferencedGroupId",
        "ReferencedGroupInfo",
        "SecurityGroupRuleArn",
        "SecurityGroupRuleId",
        "Tags",
        "ToPort",
    ] {
        if revoke
            && matches!(
                key,
                "GroupOwnerId" | "ReferencedGroupInfo" | "SecurityGroupRuleArn" | "Tags"
            )
            || !revoke && key == "ReferencedGroupId"
        {
            continue;
        }
        let v = &item[key];
        if v.is_null() {
            continue;
        }
        let mut name = key.to_string();
        if key == "Tags" {
            name = "tagSet".into()
        } else {
            name[..1].make_ascii_lowercase()
        }
        let _ = write!(out, "<{name}>");
        let text = |v: &Value| escape(v.as_str().unwrap_or_default());
        match key {
            "ReferencedGroupInfo" => {
                let _ = write!(
                    out,
                    "<groupId>{}</groupId><userId>{}</userId>",
                    text(&v["GroupId"]),
                    text(&v["UserId"])
                );
            }
            "Tags" => {
                for row in v.as_array().into_iter().flatten() {
                    let _ = write!(
                        out,
                        "<item><key>{}</key><value>{}</value></item>",
                        text(&row["Key"]),
                        text(&row["Value"])
                    );
                }
            }
            _ if v.is_number() || v.is_boolean() => out.push_str(&v.to_string()),
            _ => out.push_str(&text(v)),
        }
        let _ = write!(out, "</{name}>");
    }
}

// Catalog XML validation must distinguish invalid octets from a literal
// U+FFFD and check duplicate parameters before decoding their values.
pub(in crate::ec2) fn fields(raw: &[u8]) -> Fields {
    let decode = |b: &[u8]| {
        let bytes: Vec<_> = b
            .iter()
            .map(|&c| if c == b'+' { b' ' } else { c })
            .collect();
        percent_encoding::percent_decode(&bytes).collect::<Vec<_>>()
    };
    let mut fields = Fields::new();
    for part in raw.split(|c| *c == b'&').filter(|p| !p.is_empty()) {
        let mut pair = part.splitn(2, |c| *c == b'=');
        let key = decode(pair.next().unwrap_or_default());
        let value = decode(pair.next().unwrap_or_default());
        fields.entry(key).or_default().push(value);
    }
    fields
}

pub(in crate::ec2) fn handle(
    tx: Transaction<'_>,
    host: &dyn Host,
    region: &str,
    policy: &Snapshot,
    action: &str,
    fields: &Fields,
    user: &str,
) -> Result<Response<Vec<u8>>> {
    let id = crate::parameters::audit::uuid(host).map_err(|_| internal())?;
    let mut decision = None;
    let mut grant = |d: Decision| {
        decision = Some(d.as_str());
        if d == Decision::Allowed {
            Ok(())
        } else {
            Err(Error::denied(
                "UnauthorizedOperation",
                &format!("IAM evaluation: {}", d.as_str()),
            ))
        }
    };
    let result = (|| {
        let group = input::target(action, fields)?;
        let tags = store::read(&tx, region, &group)?
            .and_then(|r| r.tags)
            .unwrap_or_default();
        let prefixes = ["aws:ResourceTag/", "ec2:ResourceTag/"];
        let mut values = BTreeMap::new();
        if !user.is_empty() {
            values.insert("aws:userid".into(), user.into());
        }
        for (k, v) in tags {
            for prefix in prefixes {
                values.insert(format!("{prefix}{k}"), v.clone());
            }
        }
        let arn = format!("arn:aws:ec2:{region}:000000000000:");
        grant(policy.decision_known(
            &format!("ec2:{action}"),
            &format!("{arn}security-group/{group}"),
            &values,
            &prefixes,
        ))?;
        let q = input::parse(action, fields)?;
        if !q.tags.is_empty() {
            grant(policy.decision("ec2:CreateTags", &format!("{arn}security-group-rule/*")))?;
        }
        let items = change::change(&tx, host, region, &q)?;
        if q.dry {
            return Err(Error {
                status: 412,
                ..err(
                    "DryRunOperation",
                    "Request would have succeeded, but DryRun flag is set.",
                )
            });
        }
        tx.commit()?;
        Ok(items)
    })();
    let result = result.map(|items| {
        let mut out = String::new();
        let set = if action.starts_with("Revoke") {
            "revokedSecurityGroupRuleSet"
        } else {
            "securityGroupRuleSet"
        };
        let _ = write!(out, "<return>true</return><{set}>");
        for row in items {
            out.push_str("<item>");
            xml(&mut out, &row, action.starts_with("Revoke"));
            out.push_str("</item>");
        }
        let _ = write!(out, "</{set}>");
        out
    });
    response(action, &id, decision, result)
}

pub(in crate::ec2) fn response(
    action: &str,
    id: &str,
    decision: Option<&str>,
    result: Result<String>,
) -> Result<Response<Vec<u8>>> {
    let mut out = String::from("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n");
    let mut builder = Response::builder()
        .header("content-type", "text/xml")
        .header("x-amzn-requestid", id);
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d);
    }
    match result {
        Ok(members) => {
            let _ = write!(
                out,
                r#"<{action}Response xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>{id}</requestId>{members}</{action}Response>"#
            );
        }
        Err(f) => {
            builder = builder.status(f.status);
            let _ = write!(
                out,
                "<Response><Errors><Error><Code>{}</Code><Message>{}</Message></Error></Errors><RequestID>{id}</RequestID></Response>",
                escape(&f.code),
                escape(&f.message)
            );
        }
    }
    builder.body(out.into_bytes()).map_err(|_| internal())
}
