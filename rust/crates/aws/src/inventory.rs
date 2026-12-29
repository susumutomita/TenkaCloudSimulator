//! Native SSM custom inventory. This API stores caller-supplied records only.
//! It never dispatches a command or obtains data from a guest.
use crate::{
    parameters::{Principal, wire::encode},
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
pub trait ManagedNodes {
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
        let session = ssm::caller(db, host, principal, req).ok();
        let field = |name: &str| {
            req.headers()
                .get(name)
                .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
        };
        let sig = sdk::parse(field("authorization")).filter(|s| s.service == sdk::Service::Ssm);
        let verified = session.zip(sig);
        let role = rules::admission(
            verified.as_ref().map(|(s, _)| s.user_id()),
            runtime.is_some(),
        )?;
        let ((session, sig), runtime) = verified.zip(runtime).ok_or_else(Failure::internal)?;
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
        if !hint.is_empty() && hint != sig.region {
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
            let policy = session
                .snapshot(&tx)
                .filter(|_| session.expires() > host.unix_millis())
                .ok_or_else(Failure::internal)?;
            let context = PolicyContext::from([("aws:userid".into(), session.user_id().into())]);
            if policy.decision_known(action, "*", &context, &[]) != Decision::Allowed {
                return Err(Failure::denied(
                    "The participant policy does not allow this session action.",
                ));
            }
            Ok(())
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
        let node = runtime
            .current(&tx, sig.region, &instance)
            .map_err(|_| rules::invalid_node())?;
        if node.region != sig.region || node.instance != instance {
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
