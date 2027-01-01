//! Regional EC2 Query operations. IAM and the resource graph share a snapshot.
mod acl;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod adapter;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod command_journal;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod completed;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod coordinator;
pub(crate) mod gateway;
mod input;
mod instances;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod lease;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod machine;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod metadata;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod network;
mod preflight;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod runtime;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod vm_journal;
pub mod web;
pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("capabilities.json")).expect("EC2 capabilities")
}
mod routes;
mod security;
mod selection;
pub(crate) mod store;
#[cfg(not(target_family = "wasm"))]
pub use store::repair;
mod subnet;
pub use subnet::LocalSubnet;
pub fn local_subnets(
    tx: &rusqlite::Transaction<'_>,
    region: &str,
) -> std::result::Result<Vec<LocalSubnet>, String> {
    subnet::local(tx, region).map_err(|e| e.message)
}
pub(crate) mod tags;
mod xml;
use http::{Request, Response};
use input::Operation;
use rusqlite::Connection;
use std::sync::atomic::{AtomicU64, Ordering};
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
type Input = Request<Vec<u8>>;
type Result<T> = std::result::Result<T, Failure>;
#[derive(Debug)]
pub(crate) struct Failure {
    status: u16,
    pub(crate) code: String,
    message: String,
}
fn resource_arn(region: &str, kind: &str, id: &str) -> String {
    let account = if kind == "snapshot" {
        ""
    } else {
        "000000000000"
    };
    format!("arn:aws:ec2:{region}:{account}:{kind}/{id}")
}
impl Failure {
    fn block_store() -> Self {
        Self{
            message:"Local EBS volumes and snapshots could not be read or changed; nothing was committed.".into(),
            ..Self::internal()
        }
    }
    fn invalid(code: &str, msg: &str) -> Self {
        Self {
            status: 400,
            code: code.into(),
            message: msg.into(),
        }
    }
    fn denied(code: &str, msg: &str) -> Self {
        Self {
            status: 403,
            ..Self::invalid(code, msg)
        }
    }
    fn internal() -> Self {
        Self {
            status: 500,
            ..Self::invalid(
                "InternalError",
                "Local EC2 network state could not be changed; nothing was committed.",
            )
        }
    }
}
impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        Self::internal()
    }
}
pub fn matches(r: &Input) -> bool {
    input::matches(r)
}
/// The Region and the stack of the security group that a request takes rules
/// from. The machine of that stack has to follow the change.
pub fn revokes(db: &Connection, r: &Input) -> Option<(String, String)> {
    let session = r.extensions().get::<crate::sdk::Session>().is_some();
    let region = input::region(r, session).ok()?;
    let query = input::parse(r.body()).ok()?;
    let Operation::Rules(fields) = query.op else {
        return None;
    };
    if query.action != "RevokeSecurityGroupIngress" {
        return None;
    }
    let group = std::str::from_utf8(fields.get(&b"GroupId"[..])?.first()?).ok()?;
    let stack = db.query_row(
        "SELECT stack_id FROM aws_ec2_network_resources WHERE region=? AND id=? AND stack_id<>?",
        [region, group, store::NATIVE],
        |row| row.get(0),
    );
    Some((region.to_owned(), stack.ok()?))
}
/// The answer when the machine of the stack did not pause. Nothing changed.
pub fn busy() -> Response<Vec<u8>> {
    refusal(Failure::invalid(
        "IncorrectState",
        "The virtual machine of the stack did not take a packet for 10 seconds, and its network cannot change before. Read the rules of the group and repeat the request.",
    ))
}
fn refusal(f: Failure) -> Response<Vec<u8>> {
    let body = format!(
        "<Response><Errors><Error><Code>{}</Code><Message>{}</Message></Error></Errors></Response>",
        xml::escape(&f.code),
        xml::escape(&f.message)
    );
    Response::builder()
        .status(f.status)
        .header("content-type", "text/xml")
        .body(body.into_bytes())
        .expect("static EC2 response headers")
}
pub struct RoutePages<'a> {
    pub gateway_key: &'a std::sync::OnceLock<[u8; 32]>,
    pub key: &'a std::sync::OnceLock<[u8; 32]>,
    pub actor: [&'a str; 3],
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    scope: Option<&tenka_sim_rules::handoff::Scope>,
    r: &Input,
    sequence: &AtomicU64,
    pages: RoutePages<'_>,
) -> Response<Vec<u8>> {
    let result = (|| {
        // Of a signed request and of a console page alike.
        let session = r.extensions().get::<crate::sdk::Session>();
        let region = input::region(r, session.is_some())?;
        let input::Query {
            action,
            id,
            dry,
            op,
        } = input::parse(r.body())?;
        let outside = || {
            Failure::denied(
                "UnauthorizedOperation",
                "This console session is limited to its own instance.",
            )
        };
        let only = match scope {
            None => None,
            Some(tenka_sim_rules::handoff::Scope {
                region: expected,
                target: tenka_sim_rules::handoff::Target::InstanceId(instance),
            }) if expected == region && session.is_some() && matches!(op, Operation::Instances) => {
                Some(instance.as_str())
            }
            Some(_) => return Err(outside()),
        };
        let blocks = matches!(op, Operation::Block(_));
        let storage_error = |e: rusqlite::Error| {
            if blocks {
                Failure::block_store()
            } else {
                e.into()
            }
        };
        let tx = db.transaction().map_err(storage_error)?;
        let policy = if let Some(role) = session {
            role.snapshot(&tx)
                .filter(|_| role.name() == principal && role.expires() > host.unix_millis())
                .ok_or_else(Failure::internal)?
        } else {
            Identities::snapshot_in(
                &tx,
                if principal.is_empty() {
                    ADMINISTRATOR
                } else {
                    principal
                },
            )
            .map_err(|_| Failure {
                message: "Identity state unavailable.".into(),
                ..Failure::internal()
            })?
        };
        let arn = if matches!(
            op,
            Operation::Instances
                | Operation::Describe(_)
                | Operation::Subnets(_)
                | Operation::Routes(_)
        ) {
            "*".to_string()
        } else {
            format!(
                "arn:aws:ec2:{region}:000000000000:vpc/{}",
                if id.is_empty() { "*" } else { &id }
            )
        };
        let check = |name: &str| {
            let permission = format!("ec2:{name}");
            if policy.decision(&permission, &arn) != Decision::Allowed {
                return Err(Failure::denied(
                    "UnauthorizedOperation",
                    &format!("You are not authorized to perform {permission} on {arn}."),
                ));
            }
            Ok(())
        };
        if let Operation::Subnet(q) = &op {
            q.authorize(region, &policy)?;
        } else if !matches!(
            op,
            Operation::Rules(_)
                | Operation::Block(_)
                | Operation::Preflight(_)
                | Operation::Tags(_)
                | Operation::Security(_)
                | Operation::Acl(_)
                | Operation::Gateway(_)
                | Operation::Table(_)
                | Operation::Association(_)
        ) {
            check(&action).map_err(|e| if only.is_some() { outside() } else { e })?;
        }
        if matches!(&op,Operation::Create{tags,invalid_utf8,..} if *invalid_utf8 || !tags.is_empty())
        {
            check("CreateTags")?;
        }
        if dry {
            return Err(Failure {
                status: 412,
                ..Failure::invalid(
                    "DryRunOperation",
                    "The local request is authorized; no operation was performed.",
                )
            });
        }
        let success = "<return>true</return>";
        let body = match op {
            Operation::Block(q) => q.run(&action, region, &tx, host, &policy)?,
            Operation::Preflight(fields) => {
                return preflight::handle(&tx, host, region, &policy, &action, &fields);
            }
            Operation::Rules(fields) => {
                return security::rules::handle(
                    tx,
                    host,
                    region,
                    &policy,
                    &action,
                    &fields,
                    session.map_or("", |s| s.user_id()),
                );
            }
            Operation::Instances => instances::list(&tx, region, only).map_err(|_| Failure {
                message:
                    "Local discovery state is inconsistent or exceeds the 1000-resource bound."
                        .into(),
                ..Failure::internal()
            })?,
            Operation::Security(q) => q.execute(&tx, host, region, &policy)?,
            Operation::Acl(q) => q.apply(
                &tx,
                host,
                region,
                &policy,
                session.is_none() && (principal.is_empty() || principal == ADMINISTRATOR),
            )?,
            Operation::Table(q) => q.apply(&tx, host, region, &policy)?,
            Operation::Association(q) => q.apply(
                &tx,
                host,
                region,
                &policy,
                session.is_none() && (principal.is_empty() || principal == ADMINISTRATOR),
            )?,
            Operation::Gateway(q) => q.execute(&tx, host, region, &policy, pages)?,

            Operation::Subnet(q) => q.apply(&tx, host, region, &policy)?,
            Operation::Subnets(q) => {
                let all=subnet::describe(&tx,region).map_err(|mut f|{
                    if f.status==500 {f.message="Local discovery state is inconsistent or exceeds the 1000-resource bound.".into();}
                    f
                })?;
                let (items, next) = selection::choose_subnets(q, region, all, host.unix_millis())?;
                subnet::list(&items, &next)
            }
            Operation::Routes(q) => {
                let key = || {
                    if let Some(key) = pages.key.get() {
                        return Ok(key);
                    }
                    let mut bytes = [0; 32];
                    host.random(&mut bytes).map_err(|_| Failure::internal())?;
                    Ok(pages.key.get_or_init(|| bytes))
                };
                q.read(&tx, region, key, pages.actor)?
            }
            Operation::Tags(q) => {
                q.change(&tx, region, &policy, host.unix_millis())?;
                success.into()
            }
            Operation::Create {
                cidr,
                tags,
                ipv6,
                invalid_utf8,
            } => {
                if invalid_utf8 {
                    return Err(Failure::internal());
                }
                let v = store::create(&tx, host, region, &cidr, tags, ipv6)?;
                format!("<vpc>{}</vpc>", xml::record(&v))
            }
            Operation::Delete => {
                store::delete(&tx, region, &id)?;
                success.into()
            }
            Operation::Attribute(name, value) => {
                let result =
                    store::attribute(&tx, region, &id, &name, value).map_err(|mut f| {
                        if f.status == 500 {
                            f.message =
                                "Local VPC settings are unavailable; no change was committed."
                                    .into()
                        }
                        f
                    })?;
                if value.is_some() {
                    success.into()
                } else {
                    format!("<vpcId>{id}</vpcId><{name}><value>{result}</value></{name}>")
                }
            }
            Operation::Describe(q) => {
                let all = store::describe(&tx, region).map_err(|mut f| {
                    if f.status == 500 {
                        f.message = "Local discovery state is inconsistent or exceeds the 1000-resource bound.".into();
                    }
                    f
                })?;
                let (items, next) = selection::choose(q, region, all, host.unix_millis())?;
                xml::list(&items, &next)
            }
        };
        tx.commit().map_err(storage_error)?;
        let seq = sequence.fetch_add(1, Ordering::Relaxed).wrapping_add(1);
        Ok(Response::builder().header("content-type","text/xml").body(format!(
            r#"<{action}Response xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>ec2-local-{seq:016x}</requestId>{body}</{action}Response>"#
        ).into_bytes()).expect("static EC2 response headers"))
    })();
    let too_large =
        matches!(&result, Err(f) if f.code=="InvalidRequest" && f.message==input::BODY_ERROR);
    let mut response = result.unwrap_or_else(refusal);
    if too_large && r.version() == http::Version::HTTP_11 {
        let close = http::HeaderValue::from_static("close");
        response.headers_mut().insert("connection", close);
    }
    response
}

pub(crate) fn elb_subnet(
    tx: &rusqlite::Transaction<'_>,
    row: &store::Network,
) -> Result<(String, String)> {
    let s = subnet::readback(tx, row)?;
    Ok((s.vpc, s.az))
}

pub(crate) fn elb_group(tx: &rusqlite::Transaction<'_>, region: &str, id: &str) -> Result<String> {
    Ok(security::read(tx, region, id)?.vpc_id)
}
