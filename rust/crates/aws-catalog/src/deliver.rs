//! Messages that one service of this process hands to another one, in the
//! transaction of the sender. A refusal that is not internal is what its
//! receiver would answer to a caller of its API.
pub mod events;

use crate::{attach::Allows, authorize::internal, raw::Fault, value::Failure};
use rusqlite::{Connection, Transaction};
use serde_json::Value;

type Delivered<T = ()> = Result<T, Failure>;

fn absent<T>(service: &str) -> Delivered<T> {
    Err(Fault::invalid(format!("This process has no local {service}.")).into())
}

/// Each default is the answer of a process that does not have the service.
pub trait Deliveries {
    /// Put a message into a Standard queue and return its ID.
    fn send(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _queue: &str,
        _body: &str,
    ) -> Delivered<String> {
        absent("Amazon SQS")
    }

    /// Publish on a Standard topic and return the ID of the message, unless
    /// `reaches` refuses a queue that subscribes to the topic.
    fn publish(
        &self,
        _: &Transaction<'_>,
        _topic: &str,
        _message: &str,
        _reaches: &dyn Fn(&str) -> Delivered,
    ) -> Delivered<String> {
        absent("Amazon SNS")
    }

    /// Put an item, whose members are attribute values, into a table.
    fn put_item(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        _table: &str,
        _item: &Value,
    ) -> Delivered {
        absent("Amazon DynamoDB")
    }

    /// Write an event to a log stream, which is made when the sender may do so.
    fn log(
        &self,
        _: &Transaction<'_>,
        _region: &str,
        (_group, _stream): (&str, &str),
        _message: &str,
        _allows: &Allows,
    ) -> Delivered {
        absent("Amazon CloudWatch Logs")
    }

    /// Whether Lambda takes an event for a function, with `source` from the
    /// principal of a service and for one of its resources.
    fn accepts(&self, _: &Connection, _function: &str, _source: Option<(&str, &str)>) -> Delivered {
        absent("AWS Lambda")
    }
}

impl Deliveries for crate::attach::Alone {}

/// Run a step that a refusal undoes completely. The refusal is returned as its
/// reason, and only the failure of this process ends the transaction.
pub fn attempt(
    tx: &Transaction<'_>,
    step: impl FnOnce() -> Delivered,
) -> Delivered<Option<String>> {
    let run = |sql| tx.execute_batch(sql).map_err(|_| internal());
    run("SAVEPOINT delivery_step")?;
    let reason = match step() {
        Ok(()) => None,
        Err(refusal) => {
            run("ROLLBACK TO delivery_step")?;
            Some(reason(refusal)?)
        }
    };
    run("RELEASE delivery_step")?;
    Ok(reason)
}

fn reason(refusal: Failure) -> Delivered<String> {
    let Failure { fault, code, .. } = refusal;
    match code {
        _ if fault.kind == "internal" => Err(fault.into()),
        Some(code) => Ok(format!("{code}: {}", fault.message)),
        None => Ok(fault.message),
    }
}
