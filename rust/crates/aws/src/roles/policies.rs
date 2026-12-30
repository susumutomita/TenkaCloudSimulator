//! IAM Query adapter for managed policy operations.
use super::{Params, Result, Role, caller, failure, get, rules, store::policies as store, xml};
use crate::parameters::wire::encode as canonical_json;
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, NO_PAD, URL_SAFE_NO_PAD},
};
use rules::policies::{self, Marker};
use rusqlite::{Connection, TransactionBehavior};
use tenka_sim_core::{Host, policy::Decision};
use xml::escape;

fn policy(p: &store::Policy, details: bool) -> String {
    let description = if details && !p.description.is_empty() {
        format!("<Description>{}</Description>", escape(&p.description))
    } else {
        String::new()
    };
    format!(
        "<PolicyName>{}</PolicyName><PolicyId>{}</PolicyId><Arn>{}</Arn><Path>{}</Path>{description}<DefaultVersionId>{}</DefaultVersionId><CreateDate>{}</CreateDate><UpdateDate>{}</UpdateDate><AttachmentCount>{}</AttachmentCount><PermissionsBoundaryUsageCount>{}</PermissionsBoundaryUsageCount><IsAttachable>true</IsAttachable>",
        escape(&p.name),
        escape(&p.id),
        escape(&p.arn),
        escape(&p.path),
        escape(&p.default_version),
        p.created,
        p.updated,
        p.attachments,
        p.boundaries
    )
}
fn version(v: &store::Version, include_document: bool) -> String {
    let document = if include_document && !v.document.is_empty() {
        format!("<Document>{}</Document>", xml::encoded(&v.document))
    } else {
        String::new()
    };
    format!(
        "<VersionId>{}</VersionId><IsDefaultVersion>{}</IsDefaultVersion><CreateDate>{}</CreateDate>{document}",
        escape(&v.id),
        v.is_default,
        v.created
    )
}
fn encode(marker: &Marker) -> String {
    URL_SAFE_NO_PAD.encode(canonical_json(marker))
}
fn resume(raw: &str, expected: Marker) -> Result<Marker> {
    if raw.is_empty() {
        return Ok(expected);
    }
    if raw.len() > policies::MAX_MARKER {
        return Err(policies::invalid_marker().into());
    }
    // Go requires canonical JSON bytes, but accepts the normal unpadded
    // decoder's CR/LF and unused low bits in the last base64 symbol.
    let bytes = GeneralPurpose::new(
        &alphabet::URL_SAFE,
        NO_PAD.with_decode_allow_trailing_bits(true),
    )
    .decode(raw.replace(['\r', '\n'], ""))
    .map_err(|_| policies::invalid_marker())?;
    if bytes.len() > policies::MAX_DECODED {
        return Err(policies::invalid_marker().into());
    }
    let decoded: Marker = serde_json::from_slice(&bytes).map_err(|_| policies::invalid_marker())?;
    if canonical_json(&decoded).as_bytes() != bytes {
        return Err(policies::invalid_marker().into());
    }
    decoded.check(&expected)?;
    Ok(decoded)
}
fn page<T>(
    container: &str,
    rows: &[T],
    max: usize,
    mut marker: Marker,
    fields: impl Fn(&T) -> String,
    after: impl Fn(&T) -> String,
) -> String {
    let mut body = format!("<{container}>");
    for row in rows.iter().take(max) {
        body.push_str("<member>");
        body.push_str(&fields(row));
        body.push_str("</member>");
    }
    let more = rows.len() > max;
    body.push_str(&format!("</{container}><IsTruncated>{more}</IsTruncated>"));
    if more {
        marker.after = after(&rows[max - 1]);
        body.push_str(&format!("<Marker>{}</Marker>", encode(&marker)));
    }
    body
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
    let field = |name: &str| params.get(name).map(String::as_str).unwrap_or_default();
    let query = policies::validate(action, params)?;
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let lookup = query
        .role_name
        .as_deref()
        .map(|name| get(&tx, name))
        .transpose();
    let current = lookup.as_ref().ok().and_then(Option::as_ref);
    let role_arn = current.map(Role::arn);
    let resource = query.resource(role_arn.as_deref());
    let (mut values, absent) = query.conditions(current.map_or("", |r| r.boundary.as_str()));
    if let Some(proof) = proof {
        values.insert("aws:userid".into(), proof.caller().0.into());
    }
    let decision = caller(&tx, host, principal, proof)?.decision_known(
        &format!("iam:{action}"),
        &resource,
        &values,
        &absent,
    );
    *header = Some(decision.as_str());
    if decision != Decision::Allowed {
        return Err(rules::Error::new(
            "AccessDenied",
            format!("IAM evaluation: {}", decision.as_str()),
        )
        .into());
    }
    let role = lookup?;
    let max = policies::max_items(params.get("MaxItems").map(String::as_str))?;
    let mut marker = resume(
        field("Marker"),
        query.marker(role_arn.as_deref().unwrap_or_default()),
    )?;
    let arn = &query.arn;
    let id = field("VersionId");
    let response = match action {
        "CreatePolicy" | "GetPolicy" => {
            let p = if action == "CreatePolicy" {
                store::create(
                    &tx,
                    host,
                    field("PolicyName"),
                    field("Description"),
                    field("PolicyDocument"),
                )?
            } else {
                store::get(&tx, arn)?
            };
            Some(format!("<Policy>{}</Policy>", policy(&p, true)))
        }
        "DeletePolicy" => {
            store::delete(&tx, arn)?;
            None
        }
        "CreatePolicyVersion" | "GetPolicyVersion" => {
            let read = action == "GetPolicyVersion";
            let v = if read {
                store::version(&tx, arn, id)?
            } else {
                store::create_version(&tx, host, arn, field("PolicyDocument"), query.set_default)?
            };
            Some(format!(
                "<PolicyVersion>{}</PolicyVersion>",
                version(&v, read)
            ))
        }
        "SetDefaultPolicyVersion" => {
            store::set_default(&tx, host, arn, id)?;
            None
        }
        "DeletePolicyVersion" => {
            store::delete_version(&tx, host, arn, id)?;
            None
        }
        "AttachRolePolicy" | "DetachRolePolicy" => {
            store::attachment(
                &tx,
                role.as_ref().ok_or_else(failure)?,
                arn,
                action == "AttachRolePolicy",
            )?;
            None
        }
        "ListPolicies" => {
            let rows = store::list(&tx, &marker.after, max + 1)?;
            Some(page(
                "Policies",
                &rows,
                max,
                marker,
                |p| policy(p, false),
                |p| p.name.to_ascii_lowercase(),
            ))
        }
        "ListPolicyVersions" => {
            let (parent, mut rows) = store::versions(&tx, arn)?;
            marker.bind(&parent.id)?;
            rows.sort_by(|a, b| {
                if policies::version_less(&a.id, &b.id) {
                    std::cmp::Ordering::Less
                } else if a.id == b.id {
                    std::cmp::Ordering::Equal
                } else {
                    std::cmp::Ordering::Greater
                }
            });
            rows.retain(|v| {
                marker.after.is_empty() || policies::version_less(&marker.after, &v.id)
            });
            Some(page(
                "Versions",
                &rows,
                max,
                marker,
                |v| version(v, false),
                |v| v.id.clone(),
            ))
        }
        "ListAttachedRolePolicies" => {
            let role = role.as_ref().ok_or_else(failure)?;
            let rows = store::attached(&tx, role, &marker.after, max + 1)?;
            marker.bind(&role.id)?;
            Some(page(
                "AttachedPolicies",
                &rows,
                max,
                marker,
                |p| {
                    format!(
                        "<PolicyName>{}</PolicyName><PolicyArn>{}</PolicyArn>",
                        escape(&p.name),
                        escape(&p.arn)
                    )
                },
                |p| policies::attached_after(&p.name, &p.arn),
            ))
        }
        _ => return Err(failure()),
    };
    tx.commit()?;
    Ok(response)
}

#[cfg(test)]
mod tests {
    use super::*;
    fn context() -> Marker {
        Marker {
            action: "ListPolicies".into(),
            scope: "Local".into(),
            prefix: "/".into(),
            parent_id: String::new(),
            parent_arn: String::new(),
            after: String::new(),
        }
    }
    #[test]
    fn canonical_marker_bytes_survive_equivalent_base64_spellings() {
        let mut marker = context();
        marker.after = "first".into();
        let mut token = encode(&marker);
        if token.len().is_multiple_of(4) {
            marker.after.push('x');
            token = encode(&marker);
        }
        assert_eq!(
            resume(&format!("{token}\r\n"), context()).unwrap().after,
            marker.after
        );
        let symbols = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
        let last = token.pop().unwrap() as u8;
        let index = symbols.iter().position(|b| *b == last).unwrap();
        token.push(symbols[index | 1] as char);
        assert_eq!(resume(&token, context()).unwrap().after, marker.after);
        let mut bytes = serde_json::to_vec(&marker).unwrap();
        bytes.push(b' ');
        assert!(resume(&URL_SAFE_NO_PAD.encode(bytes), context()).is_err());
        assert!(
            resume(
                &format!("{token}{}", "\n".repeat(policies::MAX_MARKER)),
                context()
            )
            .is_err()
        );
    }

    #[test]
    fn go_json_escaping_precedes_the_generation_check() {
        let expected = || Marker {
            action: "ListPolicyVersions".into(),
            scope: String::new(),
            parent_arn: "arn:aws:iam::000000000000:policy/Example".into(),
            ..context()
        };
        let marker = Marker {
            parent_id: "<&>\u{2028}\u{2029}".into(),
            after: "v1".into(),
            ..expected()
        };
        let literal = serde_json::to_string(&marker).unwrap();
        let escaped = literal.replace(&marker.parent_id, r"\u003c\u0026\u003e\u2028\u2029");
        let token = URL_SAFE_NO_PAD.encode(escaped);
        assert_eq!(encode(&marker), token);
        assert!(resume(&URL_SAFE_NO_PAD.encode(literal), expected()).is_err());
        let mut parsed = resume(&token, expected()).unwrap();
        assert_eq!(
            parsed.bind("ANPA0000000000000000").unwrap_err().message,
            "Pagination marker refers to a different policy generation."
        );
    }
}
