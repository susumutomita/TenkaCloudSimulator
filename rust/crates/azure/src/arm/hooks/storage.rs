//! Storage accounts, which the Blob and Queue services keep.
use super::Check;
use crate::arm::{Answer, Result, call::Call, fail};
use rusqlite::Transaction;
use serde_json::Value;

pub(super) fn rule(_: &str) -> Option<Check> {
    None
}

pub(super) fn serve(call: &Call<'_>, _: &Transaction<'_>) -> Result<Answer> {
    Err(fail(
        501,
        "NotImplemented",
        format!(
            "The simulator runs without the data plane of {}.",
            call.target().full
        ),
    ))
}

pub(super) fn created(_: &Call<'_>, _: &Transaction<'_>) -> Result<()> {
    Ok(())
}

pub(super) fn released(_: &Transaction<'_>, _: &str, _: &str) -> Result<()> {
    Ok(())
}

pub(super) fn endpoints(_: &Call<'_>, _: &mut Value) {}
