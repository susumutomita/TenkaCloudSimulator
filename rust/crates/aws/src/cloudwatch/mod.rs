//! CloudWatch regional Query API. Alarm evaluation, the transition, and
//! local delivery share the transaction of the triggering observation.
mod incident;
mod input;
mod store;
mod xml;
use http::{Request, Response};
use incident::start_incident;
use rusqlite::{Connection, Transaction};
pub use store::observe_alarm;
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::monitoring::{
    alarm_form::alarm_arn,
    form::{self, Form},
};

#[derive(Debug)]
pub struct Error(pub &'static str, pub String);
pub type Result<T> = std::result::Result<T, Error>;
type Input = Request<Vec<u8>>;
fn invalid(s: &str) -> Error {
    Error("InvalidParameterValue", s.into())
}
fn internal() -> Error {
    Error(
        "InternalServiceError",
        "Metric storage operation failed.".into(),
    )
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
impl From<form::Error> for Error {
    fn from(e: form::Error) -> Self {
        Self(e.0, e.1)
    }
}
pub fn matches(r: &Input) -> bool {
    let h = r.headers();
    h.get_all("x-simulator-service")
        .iter()
        .any(|v| v == "monitoring")
        || h.get_all("authorization").iter().any(|v| {
            v.to_str()
                .ok()
                .and_then(|s| s.split_once("Credential="))
                .and_then(|(_, s)| s.split(',').next())
                .and_then(|s| s.split('/').nth(3))
                == Some("monitoring")
        })
}
pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("capabilities.json")).expect("CloudWatch capabilities")
}
fn now(host: &dyn Host) -> i64 {
    host.unix_nanos().clamp(i64::MIN.into(), i64::MAX.into()) as i64
}
pub(crate) fn startup(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    store::evaluate_all(tx, host, now(host), false)?;
    // Go tolerates action failures during startup. Restore only this phase,
    // leaving the previous evaluation and catalog initialization intact.
    tx.execute_batch("SAVEPOINT monitoring_actions")?;
    if store::evaluate_all(tx, host, now(host), true).is_err() {
        tx.execute_batch("ROLLBACK TO monitoring_actions")?;
        host.log("CloudWatch alarms were not evaluated at the start");
    }
    tx.execute_batch("RELEASE monitoring_actions")?;
    Ok(())
}
/// Evaluate the alarms with actions, which start incidents when they are due.
pub fn evaluate_actions(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    store::evaluate_all(tx, host, now(host), true)
}
struct Context<'a, 'db> {
    tx: &'a Transaction<'db>,
    host: &'a dyn Host,
    region: &'a str,
}
impl Context<'_, '_> {
    fn dispatch(
        &self,
        action: &str,
        mut fields: Form,
        mut allow: impl FnMut(&str, &str) -> bool,
    ) -> Result<String> {
        let Self { tx, host, region } = *self;
        let check = |allowed: bool, message: &str| {
            if allowed {
                Ok(())
            } else {
                Err(Error("AccessDenied", message.into()))
            }
        };
        let permission = format!("cloudwatch:{action}");
        let resource = |name: &str| {
            if name.is_empty() {
                "*".into()
            } else {
                alarm_arn(region, name)
            }
        };
        let denied = "CloudWatch alarm action is not allowed.";
        match action {
            "PutMetricData" | "GetMetricStatistics" => {
                check(allow(&permission, "*"), "CloudWatch action is not allowed.")?;
                let namespace = fields.namespace()?;
                let at = now(host);
                if action == "PutMetricData" {
                    let samples = fields.samples(at)?;
                    store::put(tx, host, region, &namespace, &samples, at)?;
                } else {
                    let query = fields.query()?;
                    return Ok(xml::points(
                        &query.name,
                        store::get(tx, region, &namespace, &query, at)?,
                    ));
                }
            }
            "PutMetricAlarm" => {
                let config = fields.alarm_config()?;
                check(allow(&permission, &resource(&config.alarm_name)), denied)?;
                for plan in &config.alarm_actions {
                    check(
                        allow("ssm-incidents:StartIncident", plan),
                        &format!("The caller may not start incidents of the response plan {plan}."),
                    )?;
                }
                store::save_alarm(tx, host, region, config, now(host))?;
            }
            "DeleteAlarms" => {
                let name = fields.delete_alarm()?;
                check(allow(&permission, &resource(&name)), denied)?;
                store::delete_alarm(tx, region, &name)?;
            }
            "DescribeAlarms" => {
                let query = fields.alarm_describe()?;
                check(allow(&permission, &resource(&query.name)), denied)?;
                let (items, next) = store::describe_alarms(tx, host, region, &query, now(host))?;
                return Ok(xml::alarms(items, &next));
            }
            _ => return Err(internal()),
        }
        Ok(String::new())
    }
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    r: &Input,
) -> Response<Vec<u8>> {
    let mut header = None;
    let result = (|| {
        let region = input::region(r)?;
        let (action, fields) = input::parse(r)?;
        let tx = db.transaction()?;
        let snapshot = if let Some(role) = r
            .extensions()
            .get::<crate::sdk::Verified>()
            .and_then(crate::sdk::Verified::role)
        {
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
            .map_err(|_| internal())?
        };
        let context = Context {
            tx: &tx,
            host,
            region,
        };
        let out = context.dispatch(&action, fields, |permission, resource| {
            let d = if bound {
                Decision::ImplicitDeny
            } else {
                snapshot.decision(permission, resource)
            };
            header = Some(d.as_str());
            d == Decision::Allowed
        })?;
        tx.commit()?;
        Ok(xml::success(&action, &out))
    })();
    let mut builder = Response::builder().header("content-type", "text/xml; charset=utf-8");
    if let Some(value) = header {
        builder = builder.header("x-simulator-iam-decision", value)
    }
    let text = match result {
        Ok(text) => text,
        Err(Error(code, message)) => {
            let status = match code {
                "AccessDenied" => 403,
                "ResourceNotFound" => 404,
                "InternalServiceError" => 500,
                _ => 400,
            };
            builder = builder.status(status);
            xml::error(
                if status == 500 { "Receiver" } else { "Sender" },
                code,
                &message,
            )
        }
    };
    builder
        .body(text.into_bytes())
        .expect("CloudWatch static headers")
}
