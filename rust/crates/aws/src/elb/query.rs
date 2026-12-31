use super::*;
use form::Form;
use http::{Request, Response};
use std::sync::atomic::{AtomicU64, Ordering};
use tenka_sim_core::policy::{ADMINISTRATOR, Identities};
mod describe;
type Input = Request<Vec<u8>>;
const SERVICE: &str = "elasticloadbalancing";
fn header<'a>(r: &'a Input, name: &str) -> &'a str {
    r.headers()
        .get(name)
        .map_or("", |s| s.to_str().unwrap_or("�"))
}
fn credential(r: &Input) -> &str {
    header(r, "authorization")
        .split_once("Credential=")
        .and_then(|(_, s)| s.split(',').next())
        .unwrap_or_default()
}
pub fn matches(r: &Input) -> bool {
    match header(r, "x-simulator-service") {
        "" => {
            r.uri().path().starts_with("/_elb/") || credential(r).split('/').nth(3) == Some(SERVICE)
        }
        s => s == SERVICE,
    }
}
fn region(r: &Input) -> Result<&str> {
    for key in [
        "authorization",
        "x-simulator-service",
        "x-simulator-region",
        "x-simulator-principal",
        "x-amz-target",
        "x-amz-security-token",
    ] {
        if r.headers().get_all(key).iter().count() > 1 {
            return Err(invalid(
                "Duplicate routing or authority headers are unsupported.",
            ));
        }
    }
    if !header(r, "x-amz-target").is_empty() {
        return Err(invalid(
            "Elastic Load Balancing uses Query/XML, not JSON target dispatch.",
        ));
    }
    if r.method() != "POST"
        || r.uri().path() != "/"
        || !r.uri().query().unwrap_or_default().is_empty()
        || !header(r, "content-type").starts_with("application/x-www-form-urlencoded")
    {
        return Err(invalid(
            "Use a form-encoded POST to the regional root endpoint without query parameters.",
        ));
    }
    if !header(r, "x-amz-security-token").is_empty() {
        return Err(invalid("AWS session tokens are unsupported."));
    }
    let mut region = header(r, "x-simulator-region");
    let auth = header(r, "authorization");
    if !auth.is_empty() {
        let p = credential(r).split('/').take(6).collect::<Vec<_>>();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || p.len() != 5
            || !p[0].starts_with("TCSIM")
            || p[1].is_empty()
            || p[3] != SERVICE
            || p[4] != "aws4_request"
        {
            return Err(denied(
                "Use unsigned requests or dummy TCSIM Elastic Load Balancing credentials.",
            ));
        }
        if !region.is_empty() && region != p[2] {
            return Err(invalid("Region header and credential scope disagree."));
        }
        region = p[2];
    }
    if region.is_empty() {
        region = "us-east-1";
    }
    tenka_sim_rules::aws::REGIONS
        .contains(&region)
        .then_some(region)
        .ok_or_else(|| invalid("Unsupported simulator region."))
}
fn fields(raw: &[u8]) -> Result<Form> {
    if raw.len() > 64 << 10 {
        return Err(Error {
            status: 413,
            ..err(
                "RequestEntityTooLarge",
                "Elastic Load Balancing Query requests are limited to 64 KiB.",
            )
        });
    }
    if raw.iter().filter(|&&b| b == b'&').count() >= 10000
        || raw.iter().enumerate().any(|(i, b)| {
            *b == b';'
                || *b == b'%'
                    && !raw
                        .get(i + 1..i + 3)
                        .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return Err(invalid("Malformed Query body."));
    }
    let decode = |raw: &[u8]| {
        let bytes: Vec<u8> = raw
            .iter()
            .map(|&b| if b == b'+' { b' ' } else { b })
            .collect();
        // A non-UTF-8 value must fail text validation, unlike an intentional U+FFFD.
        percent_encoding::percent_decode(&bytes)
            .decode_utf8()
            .map(|s| s.into_owned())
            .unwrap_or_else(|_| "\0".into())
    };
    let mut values = Tags::new();
    for pair in raw.split(|&b| b == b'&').filter(|s| !s.is_empty()) {
        let end = pair.iter().position(|&b| b == b'=').unwrap_or(pair.len());
        let key = decode(&pair[..end]);
        let value = decode(pair.get(end + 1..).unwrap_or_default());
        if values.insert(key, value).is_some() {
            return Err(invalid("Duplicate Query fields are unsupported."));
        }
    }
    Ok(Form::new(values))
}
pub fn metadata(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    r: &Input,
    sequence: &AtomicU64,
) -> Response<Vec<u8>> {
    handle(db, host, principal, bound, r, sequence, OPERATIONS)
}

pub(super) fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    r: &Input,
    sequence: &AtomicU64,
    operations: &[&str],
) -> Response<Vec<u8>> {
    let mut header = None;
    let result = (|| {
        let region = region(r)?;
        let principal = if principal.is_empty() {
            ADMINISTRATOR
        } else {
            principal
        };
        let tx = db.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let policy = if let Some(session) = r
            .extensions()
            .get::<crate::sdk::Verified>()
            .and_then(crate::sdk::Verified::role)
        {
            session
                .snapshot(&tx)
                .filter(|_| session.name() == principal && session.expires() > host.unix_millis())
                .ok_or_else(|| denied("Elastic Load Balancing identity is unavailable."))?
        } else {
            let p = Identities::snapshot_in(&tx, principal).map_err(|_| internal())?;
            if principal != ADMINISTRATOR && p.policy().is_none() {
                return Err(denied("Elastic Load Balancing identity is unavailable."));
            }
            p
        };
        let mut authorize = |action: &str, resource: &str| {
            let d = if bound {
                "implicitDeny"
            } else {
                policy.decision(action, resource).as_str()
            };
            header = Some(d);
            if d == "allowed" {
                Ok(())
            } else {
                Err(denied(format!(
                    "User is not authorized to perform {action} on {}. IAM evaluation: {d}",
                    quote(resource)
                )))
            }
        };
        let mut f = fields(r.body())?;
        let version = f.text("Version");
        let op = f.text("Action");
        if version == "2012-06-01" {
            return Err(err(
                "InvalidAction",
                "The Classic Load Balancer API (2012-06-01) is not simulated; use Elastic Load Balancing v2.",
            ));
        }
        if version != "2015-12-01" {
            return Err(invalid("Use Elastic Load Balancing Version 2015-12-01."));
        }
        if !operations.contains(&op.as_str()) {
            return Err(err(
                "InvalidAction",
                format!(
                    "This Elastic Load Balancing operation is not implemented: {}",
                    quote(&op)
                ),
            ));
        }
        let result = operation(&tx, host, region, &op, &mut f, &mut authorize)?;
        f.finish()?;
        tx.commit()?;
        Ok((op, result))
    })();
    let mut response = xml::reply(
        result,
        sequence.fetch_add(1, Ordering::Relaxed).wrapping_add(1),
        header,
    );
    if response.status() == 413 && r.version() == http::Version::HTTP_11 {
        response
            .headers_mut()
            .insert("connection", http::HeaderValue::from_static("close"));
    }
    response
}
fn operation(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    op: &str,
    f: &mut Form,
    auth: &mut Authorize<'_>,
) -> Result<String> {
    match op {
        "CreateLoadBalancer" => {
            let lb = form::load_balancer(f, region)?;
            f.finish()?;
            Ok(xml::list(
                &[store::create_load_balancer(tx, host, lb, auth)?],
                "",
            ))
        }
        "CreateTargetGroup" => {
            let tg = form::target_group(f, region)?;
            f.finish()?;
            Ok(xml::list(
                &[store::create_target_group(tx, host, tg, auth)?],
                "",
            ))
        }
        "CreateListener" => {
            let l = form::listener(f, region)?;
            f.finish()?;
            Ok(xml::list(&[store::create_listener(tx, host, l, auth)?], ""))
        }
        "ModifyTargetGroup" => {
            let key = f.text("TargetGroupArn");
            f.modifying()?;
            Ok(xml::list(
                &[store::modify(tx, host, region, &key, auth, f)?],
                "",
            ))
        }
        "DeleteLoadBalancer" | "DeleteTargetGroup" | "DeleteListener" => {
            let key = f.text(&format!("{}Arn", &op[6..]));
            f.finish()?;
            match op {
                "DeleteLoadBalancer" => store::delete_load_balancer(tx, host, region, &key, auth)?,
                "DeleteTargetGroup" => store::delete_target_group(tx, host, region, &key, auth)?,
                _ => store::delete_listener(tx, host, region, &key, auth)?,
            }
            Ok(String::new())
        }
        "DescribeLoadBalancers" | "DescribeTargetGroups" | "DescribeListeners" => {
            describe::list(tx, region, op, f, auth)
        }
        "RegisterTargets" | "DeregisterTargets" | "DescribeTargetHealth" => {
            let group = f.text("TargetGroupArn");
            let limit = match op {
                "RegisterTargets" => 5,
                "DeregisterTargets" => 1,
                _ => 20,
            };
            let (targets, port) = form::targets(f, limit)?;
            if op == "DescribeTargetHealth" {
                auth("elasticloadbalancing:DescribeTargetHealth", "*")?;
                return Ok(xml::list(&store::health(tx, region, &group, &targets)?, ""));
            }
            let Some(target) = targets.first() else {
                return Err(invalid(
                    "Targets must contain one instance, Lambda function or Application Load Balancer.",
                ));
            };
            if targets.len() > 1 {
                return Err(err(
                    "TooManyTargets",
                    "A target group can have only one registered target in the simulator.",
                ));
            }
            f.finish()?;
            store::change(
                tx,
                host,
                store::Change {
                    operation: op,
                    region,
                    group: &group,
                    target,
                    port,
                },
                auth,
            )?;
            Ok(String::new())
        }
        "AddTags" | "RemoveTags" | "DescribeTags" => tags::process(tx, region, op, f, auth),
        _ => Err(err(
            "InvalidAction",
            format!(
                "This Elastic Load Balancing operation is not implemented: {}",
                quote(op)
            ),
        )),
    }
}
