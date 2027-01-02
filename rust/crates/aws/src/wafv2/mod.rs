//! Regional WAFv2 control plane.
mod fields;
mod input;
mod rate;
pub(crate) mod store;
use crate::{sdk::Verified, shared::wire::encode};
use http::Response;
pub(crate) use input::{Request, decode};
use rusqlite::{Connection, Transaction};
use serde::Serialize;
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::{aws::REGIONS, waf::arn};

type Input = http::Request<Vec<u8>>;
type Result<T> = std::result::Result<T, Error>;
#[derive(Debug)]
pub(crate) struct Error(pub(crate) &'static str, pub(crate) String);
fn invalid(s: &str) -> Error {
    Error("WAFInvalidParameterException", s.into())
}
fn internal() -> Error {
    Error(
        "WAFInternalErrorException",
        "Simulator WAF state operation failed.".into(),
    )
}
fn denied(s: &str) -> Error {
    Error("AccessDeniedException", s.into())
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
use tenka_sim_rules::waf::TARGET;
fn header<'a>(r: &'a Input, k: &str) -> &'a str {
    r.headers()
        .get(k)
        .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
}
pub fn matches(r: &Input) -> bool {
    tenka_sim_rules::waf::matches(
        header(r, "x-amz-target").as_bytes(),
        header(r, "x-simulator-service").as_bytes(),
        header(r, "authorization"),
    )
}
fn region(r: &Input) -> Result<&str> {
    let mut region = header(r, "x-simulator-region");
    if !matches!(header(r, "x-simulator-service"), "" | "wafv2") {
        return Err(invalid("Service selection and WAF target disagree."));
    }
    if !header(r, "x-amz-target").starts_with(TARGET) {
        return Err(invalid("Use the WAFv2 JSON target."));
    }
    if !header(r, "x-amz-security-token").is_empty() {
        return Err(invalid("AWS session tokens are unsupported."));
    }
    if form_urlencoded::parse(r.uri().query().unwrap_or_default().as_bytes()).any(|(k, _)| {
        matches!(
            k.as_ref(),
            "X-Amz-Credential" | "X-Amz-Algorithm" | "X-Amz-Security-Token" | "X-Amz-Signature"
        )
    }) {
        return Err(invalid("Presigned requests are unsupported."));
    }
    let auth = header(r, "authorization");
    if !auth.is_empty() {
        let parts: Vec<_> = auth
            .split_once("Credential=")
            .and_then(|(_, s)| s.split(',').next())
            .unwrap_or_default()
            .split('/')
            .take(6)
            .collect();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || parts.len() != 5
            || !parts[0].starts_with("TCSIM")
            || parts[1].is_empty()
            || parts[3] != "wafv2"
            || parts[4] != "aws4_request"
        {
            return Err(denied(
                "Use unsigned requests or dummy TCSIM WAFv2 credentials.",
            ));
        }
        if !region.is_empty() && region != parts[2] {
            return Err(invalid("Region header and credential scope disagree."));
        }
        region = parts[2];
    }
    if region.is_empty() {
        region = "us-east-1"
    }
    if !REGIONS.contains(&region) {
        return Err(invalid("Unsupported simulator region."));
    }
    Ok(region)
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    r: &Input,
) -> Response<Vec<u8>> {
    let mut d = None;
    let mut builder = Response::builder().header("content-type", "application/x-amz-json-1.1");
    let mut body = match dispatch(db, host, principal, bound, r, &mut d) {
        Ok(text) => text,
        Err(Error(code, message)) => {
            builder = builder.status(match code {
                "WAFInternalErrorException" => 500,
                "AccessDeniedException" => 403,
                "UnknownOperationException" => 501,
                _ => 400,
            });
            encode(&serde_json::json!({"__type":code,"message":message}))
        }
    };
    if let Some(decision) = d {
        builder = builder.header("x-simulator-iam-decision", decision)
    }
    body.push('\n');
    builder.body(body.into_bytes()).expect("static WAF headers")
}
fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    r: &Input,
    d: &mut Option<&'static str>,
) -> Result<String> {
    let region = region(r)?;
    let tx = db.transaction()?;
    let snapshot = if let Some(role) = r.extensions().get::<Verified>().and_then(Verified::role) {
        role.snapshot(&tx)
            .filter(|_| role.name() == principal && role.expires() > host.unix_millis())
            .ok_or_else(internal)?
    } else {
        Identities::snapshot_in(
            &tx,
            if principal.is_empty() {
                ADMINISTRATOR
            } else {
                principal
            },
        )
        .map_err(|_| denied("The selected identity cannot perform WAF operations."))?
    };
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|s| !s.is_empty())
    {
        return Err(invalid(
            "Use POST to a supported regional root endpoint without query parameters.",
        ));
    }
    let op = header(r, "x-amz-target").trim_start_matches(TARGET);
    if header(r, "x-amz-target").len() != TARGET.len() + op.len() {
        return Err(Error(
            "UnknownOperationException",
            "Unsupported WAFv2 operation.".into(),
        ));
    }
    let q = input::parse(op, r.body())?;
    let text = operate(&tx, host, region, op, q, &mut |action, resource| {
        let decision = if bound {
            Decision::ImplicitDeny
        } else {
            snapshot.decision(action, resource)
        };
        *d = Some(decision.as_str());
        decision == Decision::Allowed
    })?;
    tx.commit()?;
    Ok(text)
}

fn field(key: &str, value: &impl Serialize) -> String {
    format!("{{{}:{}}}", encode(&key), encode(value))
}
fn operate(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    op: &str,
    mut q: Request,
    authorize: &mut dyn FnMut(&str, &str) -> bool,
) -> Result<String> {
    if matches!(op, "DisassociateWebACL" | "GetWebACLForResource") {
        let remove = op == "DisassociateWebACL";
        let acl = store::resource_operation(tx, region, &q.resource_arn, remove, authorize)?;
        return Ok(acl
            .filter(|_| !remove)
            .map_or_else(|| "{}".into(), |acl| field("WebACL", &acl)));
    }
    let resource = if !q.id.is_empty() {
        arn(region, &q.name, &q.id)
    } else if !q.web_acl_id.is_empty() {
        arn(region, &q.web_acl_name, &q.web_acl_id)
    } else if !q.web_acl_arn.is_empty() {
        q.web_acl_arn.clone()
    } else if !q.tag_arn.is_empty() {
        q.tag_arn.clone()
    } else {
        "*".into()
    };
    if !authorize(&format!("wafv2:{op}"), &resource) {
        return Err(denied("WAF action is not allowed."));
    }
    Ok(match op {
        "CreateWebACL" => field("Summary", &store::create(tx, host, region, q.acl(), None)?),
        "GetWebACL" => {
            let (acl, token) = store::get(tx, region, &q.id, &q.name)?;
            format!(
                r#"{{"LockToken":{},"WebACL":{}}}"#,
                encode(&token),
                encode(&acl)
            )
        }
        "UpdateWebACL" => {
            let token = std::mem::take(&mut q.lock_token);
            field(
                "NextLockToken",
                &store::update(tx, host, region, q.acl(), &token)?,
            )
        }
        "DeleteWebACL" => {
            store::delete(tx, region, &q.id, &q.name, &q.lock_token)?;
            "{}".into()
        }
        "ListWebACLs" => {
            let mut a = store::list(tx, region, &q.next_marker, q.limit + 1)?;
            if a.len() as i64 > q.limit {
                a.pop();
                let marker = &a.last().ok_or_else(internal)?.id;
                format!(
                    r#"{{"NextMarker":{},"WebACLs":{}}}"#,
                    encode(marker),
                    encode(&a)
                )
            } else {
                field("WebACLs", &a)
            }
        }
        "AssociateWebACL" => {
            if !store::resource_of(region, &q.resource_arn)?.permits("Create", authorize) {
                return Err(denied(
                    "Changing the Web ACL of the resource is not allowed.",
                ));
            }
            store::associate(tx, region, &q.resource_arn, &q.web_acl_arn)?;
            "{}".into()
        }
        "ListTagsForResource" => {
            let tags = store::tags(tx, region, &q.tag_arn)?;
            encode(
                &serde_json::json!({"TagInfoForResource":{"ResourceARN":q.tag_arn,"TagList":tags}}),
            )
        }
        "ListResourcesForWebACL" => {
            if q.resource_type.is_empty() {
                q.resource_type = "APPLICATION_LOAD_BALANCER".into()
            }
            if !matches!(
                q.resource_type.as_str(),
                "API_GATEWAY" | "APPLICATION_LOAD_BALANCER"
            ) {
                return Err(invalid(
                    "Only API_GATEWAY and APPLICATION_LOAD_BALANCER resources are supported.",
                ));
            }
            field(
                "ResourceArns",
                &store::resources(tx, region, &q.web_acl_arn, &q.resource_type)?,
            )
        }
        "GetRateBasedStatementManagedKeys" => encode(&rate::managed_keys(
            tx,
            host,
            region,
            &q.web_acl_id,
            &q.web_acl_name,
            &q.rule_name,
        )?),
        _ => return Err(internal()),
    })
}

pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("capabilities.json")).expect("WAF capabilities")
}

#[cfg(all(
    feature = "python",
    any(not(target_family = "wasm"), feature = "browser-stack")
))]
pub(crate) fn blocked(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    stage: &str,
    traffic: tenka_sim_rules::waf::Traffic<'_>,
) -> Result<bool> {
    let Some((acl, token)) = store::protecting(tx, region, stage)? else {
        return Ok(false);
    };
    let decision = acl.evaluate(
        traffic,
        |data| Ok(libinjectionrs::detect_sqli(data).is_injection()),
        |name, address, rate| rate::count(tx, host, region, &acl.id, &token, name, address, rate),
    )?;

    Ok(decision.action == "BLOCK")
}
