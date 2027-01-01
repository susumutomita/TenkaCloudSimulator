//! What the local services take from another service of this process, inside
//! its transaction and with the same limits as from a caller of their APIs.
#[cfg(feature = "dynamodb")]
use crate::dynamodb;
use crate::{logs, sns, sqs};
use rusqlite::Transaction;
use tenka_sim_core::Host;

/// Why nothing was delivered.
#[derive(Debug, PartialEq, Eq)]
pub enum Undelivered {
    /// The code and message that a caller of the API would get.
    Refused(&'static str, String),
    /// The sender may not reach a queue that subscribes to the topic.
    Denied,
    /// The state of this process failed.
    Internal,
}

macro_rules! refusal {
    ($($service:ident: $internal:literal),*) => {$(
        impl From<$service::Error> for Undelivered {
            fn from($service::Error(code, message): $service::Error) -> Self {
                if code == $internal {
                    return Self::Internal;
                }
                Self::Refused(code, message)
            }
        }
    )*};
}
refusal!(
    sqs: "InternalError",
    sns: "InternalError",
    logs: "ServiceUnavailableException"
);
#[cfg(feature = "dynamodb")]
refusal!(dynamodb: "InternalServerError");
#[cfg(feature = "python")]
impl From<crate::lambda::Error> for Undelivered {
    fn from(crate::lambda::Error(code, message): crate::lambda::Error) -> Self {
        if code == "ServiceException" {
            return Self::Internal;
        }
        Self::Refused(code, message)
    }
}

/// Put a message into a Standard queue and return its ID.
pub fn send(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    queue: &str,
    body: &str,
) -> Result<String, Undelivered> {
    Ok(sqs::store::send(tx, host, region, queue, body, None, -1)?.id)
}

/// Publish on a Standard topic and return the ID of the message. The sender
/// needs access to every subscribed queue, since no queue has a policy here.
pub fn publish(
    tx: &Transaction<'_>,
    host: &dyn Host,
    topic: &str,
    message: &str,
    reaches: &mut dyn FnMut(&str) -> bool,
) -> Result<String, Undelivered> {
    let topic = sns::policy::topic(tx, topic)?;
    let mut denied = false;
    let sent = sns::store::publish_queues(tx, host, &topic, message, "", &mut |queue| {
        denied = !reaches(queue);
        if denied {
            return Err(sns::Error("InternalError", String::new()));
        }
        Ok(())
    });
    if denied {
        return Err(Undelivered::Denied);
    }
    Ok(sent?)
}

/// Put an item, whose members are attribute values, into a table.
#[cfg(feature = "dynamodb")]
pub fn put_item(
    tx: &Transaction<'_>,
    region: &str,
    table: &str,
    item: &serde_json::Value,
) -> Result<(), Undelivered> {
    use dynamodb::store;
    for value in item.as_object().into_iter().flat_map(|item| item.values()) {
        dynamodb::validate(value, 0)?;
    }
    let table = store::get(tx, region, table)?;
    let (partition, sort) = table.key_for(item)?;
    let document = super::wire::encode(item);
    Ok(store::put(tx, &table, &partition, &sort, &document, "")?)
}

/// Write one event to a log stream, which is made when the sender may do so.
pub fn log(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    (group, stream): (&str, &str),
    message: &str,
    allows: &dyn Fn(&str, &str) -> bool,
) -> Result<(), Undelivered> {
    let arn = format!("arn:aws:logs:{region}:000000000000:log-group:{group}:log-stream:{stream}");
    if allows("logs:CreateLogStream", &arn) {
        logs::store::ensure_stream(tx, host, region, group, stream)?;
    }
    Ok(logs::store::put_event(
        tx, host, region, group, stream, message,
    )?)
}

/// The Region and name in the ARN of a function without a qualifier.
#[cfg(feature = "python")]
fn function(arn: &str) -> Option<(&str, &str)> {
    let (region, name) = arn
        .strip_prefix("arn:aws:lambda:")?
        .split_once(":000000000000:function:")?;
    let of = |text: &str, most: usize, more: fn(u8) -> bool| {
        (1..=most).contains(&text.len()) && text.bytes().all(|b| b.is_ascii_digit() || more(b))
    };
    let known = of(region, 32, |b| b.is_ascii_lowercase() || b == b'-')
        && of(name, 64, |b| b.is_ascii_alphabetic() || b"-_".contains(&b));
    known.then_some((region, name))
}

/// The function that Lambda would take an event for.
#[cfg(feature = "python")]
fn accepting(
    db: &rusqlite::Connection,
    arn: &str,
) -> Result<crate::lambda::store::Function, Undelivered> {
    use crate::lambda::store;
    let missing = || {
        let message = format!("Function not found: {arn}");
        Undelivered::Refused("ResourceNotFoundException", message)
    };
    let (region, name) = function(arn).ok_or_else(missing)?;
    let found = store::get(db, region, name).map_err(|error| match error.0 {
        "ResourceNotFoundException" => missing(),
        _ => error.into(),
    })?;
    store::execution_role(db, &found.role)?;
    Ok(found)
}

/// Whether Lambda takes an event for a function: with `source` from a service
/// that the resource policy of the function must let in for a resource.
#[cfg(feature = "python")]
pub fn accepts(
    db: &rusqlite::Connection,
    arn: &str,
    source: Option<(&str, &str)>,
) -> Result<(), Undelivered> {
    use crate::lambda::policy;
    let found = accepting(db, arn)?;
    let Some((service, resource)) = source else {
        return Ok(());
    };
    let (policy, _) = policy::read(db, &found.region, &found.name)?;
    if policy::allows(&policy, &found.region, &found.name, service, resource) {
        return Ok(());
    }
    Err(Undelivered::Refused(
        "AccessDeniedException",
        format!(
            "The resource policy of the function does not let {service} invoke it for {resource}."
        ),
    ))
}

/// Run a function for an event that Lambda took before, with the function's
/// own role. Its output may hold anything, so an error tells nothing of it.
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub fn run(
    context: &crate::lambda::Context<'_>,
    arn: &str,
    event: Vec<u8>,
    stopping: &dyn Fn() -> bool,
) -> Result<(), String> {
    let found = {
        let Ok(db) = context.state.lock() else {
            return Err("the simulator stopped or could not read it before it ran".into());
        };
        accepting(&db, arn).map_err(|error| match error {
            Undelivered::Refused(code, message) => format!("{code}: {message}"),
            _ => "the simulator stopped or could not read it before it ran".into(),
        })?
    };
    match context.execute_event(&found, event, stopping) {
        Err(_) => Err("the local Lambda runtime is not available".into()),
        Ok(run) if run.stopped.is_some() => {
            Err("its execution stopped: time, memory, output, cancellation or sandbox limit".into())
        }
        Ok(run) if run.function_error => Err("it raised an error".into()),
        Ok(_) => Ok(()),
    }
}
