//! Native SSM custom inventory. This API stores caller-supplied records only.
//! It never dispatches a command or obtains data from a guest.
use crate::{
    sdk::Session,
    shared::{Principal, wire::encode},
    ssm,
};
use http::{Request, Response};
use rusqlite::{Connection, Transaction, TransactionBehavior};
use serde_json::{Value, json};
use tenka_sim_core::{
    Host,
    policy::{Decision, PolicyContext},
};
use tenka_sim_rules::{
    aws::ACCOUNT,
    handoff::{Scope, Target},
    inventory::{self as rules, Item, Operation},
    parameters::{Failure, Result},
    sdk,
};

mod state;
#[cfg(test)]
mod tests;
mod wire;

/// The retained runtime must validate the full canonical held lease, immutable
/// plan, CREATE_COMPLETE stack, unique EC2 ownership and instance profile in
/// this transaction. A row in a database alone is never guest attestation.
pub trait ManagedNodes: Send + Sync {
    fn current(&self, tx: &Transaction<'_>, region: &str, instance: &str) -> Result<Node>;
}
#[derive(PartialEq, Eq)]
pub struct Node {
    pub region: String,
    pub instance: String,
    pub deployment: String,
    pub plan: String,
    pub fence: String,
    pub lease: String,
    pub record: String,
}

pub fn owns(target: &[u8]) -> bool {
    matches!(
        target,
        b"AmazonSSM.PutInventory" | b"AmazonSSM.ListInventoryEntries"
    )
}

/// Both operations need the permission on `*`. Which instance is meant is a
/// question of its own and never grants anything.
fn allow(db: &Connection, session: &Session, action: &str) -> Result<()> {
    let policy = session.snapshot(db).ok_or_else(Failure::internal)?;
    let context = PolicyContext::from([("aws:userid".into(), session.user_id().into())]);
    if policy.decision_known(action, "*", &context, &[]) != Decision::Allowed {
        return Err(Failure::denied(
            "The participant policy does not allow this session action.",
        ));
    }
    Ok(())
}

/// The machine whose inventory this role may list now. A page of the console
/// asks before each request, and stays with the machine of its first answer.
pub fn listed(
    db: &mut Connection,
    runtime: &dyn ManagedNodes,
    session: &Session,
    region: &str,
    instance: &str,
) -> Result<Node> {
    let tx = db.transaction().map_err(|_| Failure::internal())?;
    allow(&tx, session, "ssm:ListInventoryEntries")?;
    runtime.current(&tx, region, instance)
}

/// Who asks, where, and for a page of the console the only instance it has.
struct Caller<'a> {
    session: &'a Session,
    region: &'a str,
    only: Option<&'a str>,
}

fn identify<'a>(
    db: &Connection,
    host: &dyn Host,
    principal: Principal<'a>,
    req: &'a Request<Vec<u8>>,
) -> Option<Caller<'a>> {
    let field = |name| {
        req.headers()
            .get(name)
            .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
    };
    if let Principal::Live(
        session,
        Some(Scope {
            region,
            target: Target::InventoryInstanceId(instance),
        }),
    ) = principal
    {
        let plain = ["authorization", "x-amz-security-token"].map(field) == ["", ""];
        let live = session.snapshot(db).is_some() && session.expires() > host.unix_millis();
        return (plain && live).then_some(Caller {
            session,
            region,
            only: Some(instance),
        });
    }
    let session = ssm::caller(db, host, principal, req).ok()?;
    let proof = sdk::parse(field("authorization"))?;
    (proof.service == sdk::Service::Ssm).then_some(Caller {
        session,
        region: proof.region,
        only: None,
    })
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: Principal<'_>,
    req: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    handle_with_runtime(db, host, principal, req, None)
}

pub fn handle_with_runtime(
    db: &mut Connection,
    host: &dyn Host,
    principal: Principal<'_>,
    req: &Request<Vec<u8>>,
    runtime: Option<&dyn ManagedNodes>,
) -> Response<Vec<u8>> {
    let mut overflow = false;
    let result = (|| {
        let caller = identify(db, host, principal, req);
        let field = |name: &str| {
            req.headers()
                .get(name)
                .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
        };
        let role = rules::admission(
            caller.as_ref().map(|c| c.session.user_id()),
            runtime.is_some(),
        )?;
        let (caller, runtime) = caller.zip(runtime).ok_or_else(Failure::internal)?;
        let Caller {
            session,
            region,
            only,
        } = caller;
        if req.method() != "POST"
            || req.uri().path() != "/"
            || req.uri().query().is_some_and(|q| !q.is_empty())
            || ["x-amz-target", "content-type"]
                .iter()
                .any(|k| req.headers().get_all(*k).iter().count() != 1)
            || field("content-type") != "application/x-amz-json-1.1"
        {
            return Err(Failure::invalid(
                "Use the regional SSM JSON 1.1 root endpoint.",
            ));
        }
        let hint = field("x-simulator-region");
        if !hint.is_empty() && hint != region {
            return Err(Failure::invalid(
                "Signed region and region header disagree.",
            ));
        }
        let (put, action) = match field("x-amz-target") {
            "AmazonSSM.PutInventory" => (true, "ssm:PutInventory"),
            "AmazonSSM.ListInventoryEntries" => (false, "ssm:ListInventoryEntries"),
            _ => {
                return Err(Failure::new(
                    "UnknownOperationException",
                    "Unknown inventory operation.",
                ));
            }
        };
        let tx = db
            .transaction_with_behavior(TransactionBehavior::Immediate)
            .map_err(|_| Failure::internal())?;
        let authorize = || {
            if session.expires() <= host.unix_millis() {
                return Err(Failure::internal());
            }
            allow(&tx, session, action)
        };
        authorize()?;
        if req.body().len() > rules::LIMIT {
            overflow = true;
            return Err(Failure::new(
                "ItemSizeLimitExceededException",
                "Inventory request exceeds the local 64 KiB limit.",
            ));
        }
        let (instance, op) = wire::decode(put, req.body())?;
        rules::within(only, &instance)?;
        let node = runtime
            .current(&tx, region, &instance)
            .map_err(|_| rules::invalid_node())?;
        if node.region != region || node.instance != instance {
            return Err(rules::invalid_node());
        }
        authorize()?;
        let out = state::apply(&tx, host, runtime, &node, role, &op)?;
        if session.expires() <= host.unix_millis() {
            return Err(Failure::internal());
        }
        tx.commit().map_err(|_| Failure::internal())?;
        Ok(out)
    })();
    match result {
        Ok(value) => Response::builder()
            .header("content-type", "application/x-amz-json-1.1")
            .body(format!("{}\n", encode(&value)).into_bytes())
            .expect("fixed inventory response headers"),
        Err(e) => {
            let mut response = ssm::error(e);
            if overflow && req.version() == http::Version::HTTP_11 {
                response
                    .headers_mut()
                    .insert("connection", http::HeaderValue::from_static("close"));
            }
            response
        }
    }
}
