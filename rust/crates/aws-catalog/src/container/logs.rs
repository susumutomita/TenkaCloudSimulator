use super::{End, LOG_LINES};
use crate::store;
use rusqlite::Transaction;

/// A stream creation or one batch of output events. Service-owned stream
/// delivery may create the log group and stream with the messages.
#[derive(Debug, Default, Clone, PartialEq, Eq)]
pub struct Log {
    pub region: String,
    pub group: String,
    pub stream: String,
    pub role: String,
    pub create_group: bool,
    pub service_linked: bool,
    pub service_owned: bool,
    pub messages: Vec<String>,
}

#[derive(Debug)]
pub enum DeliveryError {
    Refused(String),
    Internal(store::Error),
}
impl From<store::Error> for DeliveryError {
    fn from(e: store::Error) -> Self {
        Self::Internal(e)
    }
}
impl From<rusqlite::Error> for DeliveryError {
    fn from(e: rusqlite::Error) -> Self {
        Self::Internal(e.into())
    }
}

pub trait Delivery {
    fn deliver(&self, tx: &Transaction<'_>, to: &Log) -> Result<(), DeliveryError>;
}

/// A modeled delivery refusal rolls back just the log step. Propagate
/// infrastructure errors so the worker rolls back its entire transaction.
pub fn log(delivery: &dyn Delivery, tx: &Transaction<'_>, to: &Log) -> store::Result<String> {
    tx.execute_batch("SAVEPOINT delivery_step")?;
    let reason = match delivery.deliver(tx, to) {
        Ok(()) => String::new(),
        Err(DeliveryError::Refused(reason)) => {
            tx.execute_batch("ROLLBACK TO delivery_step")?;
            reason
        }
        Err(DeliveryError::Internal(err)) => return Err(err),
    };
    tx.execute_batch("RELEASE delivery_step")?;
    Ok(reason)
}

// Go strings.ToValidUTF8 replaces a whole run of invalid bytes once.
// A genuine U+FFFD is valid text and separates two invalid runs.
fn valid_text(output: &[u8]) -> String {
    let mut text = String::with_capacity(output.len());
    let mut invalid = false;
    for chunk in output.utf8_chunks() {
        text.push_str(chunk.valid());
        if !chunk.invalid().is_empty() && (!invalid || !chunk.valid().is_empty()) {
            text.push('\u{fffd}');
        }
        invalid = !chunk.invalid().is_empty();
    }
    text
}

/// The interpreter has already applied its byte limit. Count the original
/// bytes even if conversion expands the text. Discard only empty lines.
pub fn keep_output(
    delivery: &dyn Delivery,
    tx: &Transaction<'_>,
    mut to: Log,
    output: &[u8],
    limit: usize,
    end: &mut End,
) -> store::Result<()> {
    let text = valid_text(output);
    let mut lines = text.split('\n').filter(|line| !line.is_empty());
    to.messages = lines.by_ref().take(LOG_LINES).map(str::to_owned).collect();
    if to.messages.is_empty() {
        return Ok(());
    }
    if output.len() >= limit || lines.next().is_some() {
        end.note =
            format!("The log stream has at most the first {limit} bytes and {LOG_LINES} lines.");
    }
    let refused = log(delivery, tx, &to)?;
    if !refused.is_empty() {
        end.note = format!("The output was not stored: {refused}");
    }
    Ok(())
}
