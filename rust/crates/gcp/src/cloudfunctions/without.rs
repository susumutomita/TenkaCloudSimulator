//! A build without the contained interpreter cannot run a function, so it
//! takes none.
use super::{serve::Stop, store::Record};
use crate::front::{Fault, Result, unserved};
use crate::jobs;
use serde_json::Value;
use std::time::Duration;
use tenka_sim_rules::gcp::cloudfunctions::StorageSource;

const WHY: &str = "This build of the simulator has no Python interpreter, so it runs no functions.";

fn refusal() -> Fault {
    unserved(WHY)
}

pub fn fetch(_: &jobs::Call<'_>, _: &StorageSource) -> Result<(Vec<u8>, StorageSource)> {
    Err(refusal())
}

pub fn check(_: &jobs::Call<'_>, _: &mut Record) -> Result<()> {
    Err(refusal())
}

pub fn run<T>(
    _: &jobs::Call<'_>,
    _: &Record,
    _: Value,
    _: Option<Duration>,
) -> std::result::Result<T, Stop> {
    Err(Stop::Said(501, WHY.into()))
}
