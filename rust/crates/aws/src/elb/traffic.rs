//! Authenticated listener requests resolve placement in one read transaction.
//! Lambda execution must release the DB so the saved role can call local APIs.
use super::{Listener, arn_region, codec, health, instance_target, store};
use crate::lambda::{Context, policy, store as functions};
use http::{HeaderName, HeaderValue, Request, Response};
use rusqlite::{OptionalExtension, Transaction};
use std::{
    collections::BTreeMap,
    net::{Ipv4Addr, SocketAddr},
};
use tenka_sim_python::Termination;
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
type Failure = (u16, &'static str);
type Result<T> = std::result::Result<T, Failure>;
const STATE: Failure = (500, "Load balancer state could not be read.");
const MISSING: Failure = (
    404,
    "No load balancer has a listener on this name and port.",
);
const EMPTY: Failure = (503, "The target group has no registered targets.");
const FAILED: Failure = (
    502,
    "The Lambda target failed, timed out, was not permitted or no longer exists.",
);
const INTERNAL: Failure = (
    500,
    "The simulator could not read or run the Lambda target.",
);
const TIMEOUT: Failure = (
    504,
    "The Lambda target did not answer within the limit of the caller.",
);
const MALFORMED: Failure = (
    502,
    "The Lambda target returned a malformed or oversized response.",
);
type Answer = (u16, BTreeMap<String, String>, Vec<u8>);

fn target(tx: &Transaction<'_>, listener: &Listener) -> Result<Option<String>> {
    tx.query_row(
        "SELECT function_arn FROM aws_elb_targets WHERE target_group=?",
        [&listener.action.target_group_arn],
        |r| r.get(0),
    )
    .optional()
    .map_err(|_| STATE)
}

fn resolve(
    tx: &Transaction<'_>,
    region: &str,
    name: &str,
    port: i64,
) -> Result<(Listener, Option<String>)> {
    let arn: String = tx
        .query_row(
            "SELECT arn FROM aws_elb_load_balancers WHERE region=? AND name=?",
            [region, name],
            |r| r.get(0),
        )
        .optional()
        .map_err(|_| STATE)?
        .ok_or(MISSING)?;
    let lb = store::load_balancer(tx, region, &arn)
        .map_err(|_| STATE)?
        .ok_or(MISSING)?;
    let mut listener = store::listener(tx, &lb.arn, port)
        .map_err(|_| STATE)?
        .ok_or(MISSING)?;
    if lb.kind == "network" {
        let (group, _) = store::target_group_for(tx, region, &listener.action.target_group_arn)
            .map_err(|_| STATE)?;
        let Some(next) = target(tx, &listener)? else {
            return Ok((listener, None));
        };
        listener=store::listener(tx,&next,group.port).map_err(|_|STATE)?.ok_or((503,"the Application Load Balancer behind this Network Load Balancer has no listener on the port of the target group"))?;
    }
    let backend = if listener.protocol != "TCP" && listener.action.kind == "forward" {
        target(tx, &listener)?
    } else {
        None
    };
    Ok((listener, backend))
}

fn lambda_error(e: crate::lambda::Error) -> Failure {
    if e.0 == "ServiceException" {
        INTERNAL
    } else {
        FAILED
    }
}

#[derive(Clone, Copy)]
struct Bounds<'a> {
    limit: i64,
    answer: std::time::Duration,
    stopping: &'a dyn Fn() -> bool,
}

fn invoke(
    ctx: &Context<'_>,
    region: &str,
    group: &str,
    target: &str,
    event: Vec<u8>,
    bounds: Bounds<'_>,
) -> Result<Answer> {
    let name = super::function_name(region, target).map_err(|_| FAILED)?;
    let mut function = {
        let mut db = ctx.state.lock().map_err(|_| INTERNAL)?;
        let tx = db.transaction().map_err(|_| INTERNAL)?;
        let (grants, _) = policy::read(&tx, region, name).map_err(lambda_error)?;
        if !policy::allows_elb(&grants, region, name, group) {
            return Err(FAILED);
        }
        let f = functions::get(&tx, region, name).map_err(lambda_error)?;
        if f.name != name || f.region != region {
            return Err(INTERNAL);
        }
        functions::execution_role(&tx, &f.role).map_err(lambda_error)?;
        tx.commit().map_err(|_| INTERNAL)?;
        f
    };
    let limit = bounds.limit;
    let bounded = limit > 0 && limit <= function.timeout;
    if bounded {
        function.timeout = limit
    }
    let result = ctx
        .execute_balancer(&function, event, bounds.answer, bounds.stopping)
        .map_err(lambda_error)?;
    if result.stopped == Some(Termination::Answer)
        || result.stopped == Some(Termination::Deadline) && bounded
    {
        return Err(TIMEOUT);
    }
    if result.stopped.is_some() || result.function_error {
        return Err(FAILED);
    }
    codec::parse_response(&result.payload).ok_or(MALFORMED)
}

fn client(r: &mut Input) -> Result<()> {
    let source = "x-simulator-source-address";
    if let Some(value) = r.headers().get(source) {
        let addr=value.to_str().ok().and_then(|s|s.parse::<SocketAddr>().ok())
            .filter(|a|a.is_ipv4()&&a.port()!=0&&r.headers().get_all(source).iter().count()==1)
            .ok_or((400,"X-Simulator-Source-Address must be one IPv4 address and port, such as 203.0.113.7:50000."))?;
        r.extensions_mut().insert(addr);
    } else if let Some(a) = r.extensions_mut().get_mut::<SocketAddr>() {
        if a.ip().to_canonical().is_ipv6() {
            *a = SocketAddr::from((Ipv4Addr::LOCALHOST, a.port().max(1)))
        } else {
            a.set_ip(a.ip().to_canonical());
        }
    }
    let host = "x-simulator-host";
    if let Some(value) = r.headers().get(host).cloned() {
        let v = value.as_bytes();
        let edge = |c: &u8| c.is_ascii_alphanumeric() || *c == b'_';
        if r.headers().get_all(host).iter().count() != 1
            || v.len() > 253
            || !v.first().is_some_and(edge)
            || !v.last().is_some_and(edge)
            || !v.iter().all(|c| edge(c) || matches!(c, b'.' | b'-'))
        {
            return Err((400, "X-Simulator-Host must be one name without a port."));
        }
        r.headers_mut().insert("host", value);
    }
    Ok(())
}

fn answer(
    ctx: &Context<'_>,
    r: &Input,
    region: &str,
    name: &str,
    port: i64,
    path: &str,
    bounds: Bounds<'_>,
) -> Result<Answer> {
    if !matches!(
        r.method().as_str(),
        "GET" | "HEAD" | "POST" | "PUT" | "PATCH" | "DELETE" | "OPTIONS"
    ) {
        return Err((405, "Unsupported request method."));
    }
    let (listener, target) = {
        let mut db = ctx.state.lock().map_err(|_| STATE)?;
        let tx = db.transaction().map_err(|_| STATE)?;
        let (listener, target) = resolve(&tx, region, name, port)?;
        if r.body().len() > 256 << 10 {
            return Err((413, "Request body exceeds the local limit of 256 KiB."));
        }
        let arn = &listener.load_balancer_arn;
        if arn_region(arn, "Application Load Balancer").is_some() {
            let traffic = tenka_sim_rules::waf::Traffic {
                path,
                body: r.body(),
                client: r.extensions().get::<SocketAddr>().map(SocketAddr::ip),
                balancer: true,
            };
            let blocked =
                crate::waf::blocked(&tx, ctx.host, region, arn, traffic).map_err(|_| {
                    (
                        500,
                        "The web ACL of the load balancer could not be evaluated.",
                    )
                })?;
            tx.commit().map_err(|_| STATE)?;
            if blocked {
                return Err((403, "The web ACL of the load balancer blocks the request."));
            }
        } else {
            tx.commit().map_err(|_| STATE)?
        }
        (listener, target)
    };
    let action = listener.action;
    if action.kind == "fixed-response" {
        return Ok((
            action.fixed_status.parse().map_err(|_| STATE)?,
            BTreeMap::new(),
            action.fixed_body.into_bytes(),
        ));
    }
    let target = target.ok_or(EMPTY)?;
    if instance_target(&target).is_some() {
        return Err((503, "The instance target is unavailable."));
    }
    let group = &action.target_group_arn;
    let event = codec::event(r, group, path, listener.port.try_into().map_err(|_| STATE)?)
        .map_err(|_| {
            (
                400,
                "Request headers, query or body cannot form a bounded Lambda event.",
            )
        })?;
    invoke(ctx, region, group, &target, event, bounds)
}

fn serve(ctx: &Context<'_>, r: &mut Input) -> Result<Reply> {
    let uri = r.uri().clone();
    let mut parts = uri
        .path()
        .strip_prefix("/_elb/")
        .unwrap_or_default()
        .splitn(4, '/');
    let region = parts.next().unwrap_or_default();
    let name = parts.next().unwrap_or_default();
    let usage = (
        404,
        "Use /_elb/{region}/{load-balancer-name}/{port}/{path}.",
    );
    if !super::name_chars(name) || name.starts_with('-') || name.ends_with('-') {
        return Err(usage);
    }
    let raw = parts.next().ok_or(usage)?;
    let port = raw
        .parse::<u16>()
        .ok()
        .filter(|p| *p > 0 && p.to_string() == raw)
        .ok_or((404, "Invalid listener port."))?;
    if !tenka_sim_rules::aws::REGIONS.contains(&region)
        || r.headers()
            .get("x-simulator-region")
            .is_some_and(|h| !h.is_empty() && h != region)
    {
        return Err((404, "Unsupported or mismatched local region."));
    }
    let path = format!("/{}", parts.next().unwrap_or_default());
    client(r)?;
    let (status, headers, mut body) = answer(
        ctx,
        r,
        region,
        name,
        port.into(),
        &path,
        Bounds {
            limit: 0,
            answer: std::time::Duration::ZERO,
            stopping: &|| false,
        },
    )?;
    let mut reply=Response::builder().status(status)
        .header("content-type","application/octet-stream")
        .header("content-disposition",r#"attachment; filename="response.bin""#)
        .header("content-security-policy","sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
        .header("x-content-type-options","nosniff").header("cache-control","no-store");
    for (k, v) in headers {
        let key = HeaderName::from_bytes(k.as_bytes()).map_err(|_| MALFORMED)?;
        if tenka_sim_rules::apigateway::download_header(key.as_str()) {
            let value = HeaderValue::from_bytes(v.as_bytes()).map_err(|_| MALFORMED)?;
            reply
                .headers_mut()
                .ok_or(MALFORMED)?
                .try_insert(key, value)
                .map_err(|_| MALFORMED)?;
        }
    }
    if r.method() == "HEAD" || matches!(status, 204 | 304) {
        body.clear()
    }
    reply.body(body).map_err(|_| MALFORMED)
}

pub fn traffic(ctx: &Context<'_>, mut request: Input) -> Reply {
    serve(ctx, &mut request).unwrap_or_else(|(status, reason)| {
        let code = http::StatusCode::from_u16(status).expect("ELB status");
        Response::builder()
            .status(status)
            .header("content-type", "text/plain; charset=utf-8")
            .header("x-simulator-elb-reason", reason)
            .body(
                format!(
                    "{status} {}\n",
                    if status == 413 {
                        "Request Entity Too Large"
                    } else {
                        code.canonical_reason().unwrap_or_default()
                    }
                )
                .into_bytes(),
            )
            .expect("ELB refusal")
    })
}

pub(crate) fn sweep(ctx: &Context<'_>, stopping: impl Fn() -> bool) -> super::Result<()> {
    let now = || ctx.host.unix_millis().div_euclid(1000);
    let checks = {
        let db = ctx.state.lock().map_err(|_| super::internal())?;
        health::due_checks(&db, now(), 4)?
    };
    for check in checks {
        if stopping() {
            break;
        }
        let started = now();
        let result = if arn_region(&check.function, "Application Load Balancer").is_some() {
            probe(ctx, &check, &stopping)
        } else {
            invoke(
                ctx,
                &check.region,
                &check.group,
                &check.function,
                check.event(),
                Bounds {
                    limit: check.health.timeout,
                    answer: std::time::Duration::ZERO,
                    stopping: &stopping,
                },
            )
        };
        let outcome = match result {
            Ok((status, _, _)) => health::Outcome::Status(status),
            Err(TIMEOUT) => health::Outcome::Timeout,
            Err(INTERNAL) => health::Outcome::Internal,
            Err(_) => health::Outcome::Failed,
        };
        if stopping() {
            break;
        }
        let mut db = ctx.state.lock().map_err(|_| super::internal())?;
        health::record_check(&mut db, &check, started, outcome)?;
    }
    Ok(())
}

fn probe(ctx: &Context<'_>, check: &health::Check, stopping: &dyn Fn() -> bool) -> Result<Answer> {
    let (name, port) = {
        let mut db = ctx.state.lock().map_err(|_| INTERNAL)?;
        let tx = db.transaction().map_err(|_| INTERNAL)?;
        let lb = store::load_balancer(&tx, &check.region, &check.function)
            .map_err(|_| INTERNAL)?
            .ok_or(FAILED)?;
        let (tg, _) =
            store::target_group_for(&tx, &check.region, &check.group).map_err(|_| INTERNAL)?;
        (lb.name, tg.port)
    };
    let request = Request::builder()
        .uri(probe_uri(&check.health.path)?)
        .header("host", name.to_ascii_lowercase())
        .header("user-agent", "ELB-HealthChecker/2.0")
        .body(Vec::new())
        .map_err(|_| FAILED)?;
    let bounds = Bounds {
        limit: 0,
        answer: std::time::Duration::from_secs(
            check.health.timeout.try_into().map_err(|_| INTERNAL)?,
        ),
        stopping,
    };
    match answer(
        ctx,
        &request,
        &check.region,
        &name,
        port,
        request.uri().path(),
        bounds,
    ) {
        Err((404, _)) => Err(FAILED),
        Err((504, _)) => Err(TIMEOUT),
        Err((status, _)) => Ok((status, BTreeMap::new(), vec![])),
        result => result,
    }
}

// Only the escaped path and raw query are dispatched to the saved ALB.
// The address in a network-path reference never selects a remote host.
fn probe_uri(raw: &str) -> Result<String> {
    let (target, fragment) = raw.split_once('#').unwrap_or((raw, ""));
    let (path, query) = target
        .split_once('?')
        .map_or((target, None), |(p, q)| (p, Some(q)));
    if target.bytes().any(|b| b.is_ascii_control()) {
        return Err(INTERNAL);
    }
    for value in [path, fragment] {
        for (i, c) in value.bytes().enumerate() {
            if c == b'%'
                && !value
                    .as_bytes()
                    .get(i + 1..i + 3)
                    .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit))
            {
                return Err(INTERNAL);
            }
        }
    }
    let path = if let Some(tail) = path.strip_prefix("//").filter(|p| !p.starts_with('/')) {
        let end = tail.find('/').unwrap_or(tail.len());
        let authority = tail[..end].rsplit('@').next().unwrap_or_default();
        let suffix = authority
            .rsplit_once(']')
            .map_or(authority, |(_, suffix)| suffix);
        if suffix
            .rsplit_once(':')
            .is_some_and(|(_, port)| !port.bytes().all(|b| b.is_ascii_digit()))
            || (!authority.is_empty() && authority.parse::<http::uri::Authority>().is_err())
        {
            return Err(INTERNAL);
        }
        &tail[end..]
    } else {
        path
    };
    let mut out = String::new();
    for b in path.bytes() {
        if b.is_ascii_alphanumeric() || b"/-._~!$&'()*+,;=:@[]%".contains(&b) {
            out.push(char::from(b));
        } else {
            use std::fmt::Write;
            let _ = write!(out, "%{b:02X}");
        }
    }
    if out.is_empty() {
        out.push('/')
    }
    if let Some(query) = query {
        out.push('?');
        out.push_str(query)
    }
    Ok(out)
}

#[test]
fn network_health_check_uses_only_local_request_uri() {
    assert_eq!(probe_uri("//example.test:bad/ok"), Err(INTERNAL));
    assert_eq!(probe_uri("//[::1]:bad/ok"), Err(INTERNAL));
    assert_eq!(probe_uri("//[::1]:80/ok").unwrap(), "/ok");
    assert_eq!(probe_uri("/oops%"), Err(INTERNAL));
    assert_eq!(probe_uri("/x#%xx"), Err(INTERNAL));
    assert_eq!(
        probe_uri("//example.test/a%20b?q=%xx#part").unwrap(),
        "/a%20b?q=%xx"
    );
    assert_eq!(probe_uri("/a b").unwrap(), "/a%20b");
    assert_eq!(probe_uri("//example.test").unwrap(), "/");
}
