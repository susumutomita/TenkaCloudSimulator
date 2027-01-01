//! The calls into the services that take the events.
use super::{Event, Outcome};
use crate::PROJECT;
use crate::{front::Result, jobs::Call};
use rusqlite::Transaction;
use tenka_sim_core::Host;

/// Whether the project has the workflow.
pub fn exists(tx: &Transaction<'_>, location: &str, workflow: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM gcp_workflows WHERE project=? AND location=? AND id=?)",
        [PROJECT.get(), location, workflow],
        |r| r.get(0),
    )?)
}

/// Starts the workflow with an event in tx. started follows the commit.
pub fn start(
    _tx: &Transaction<'_>,
    _host: &dyn Host,
    _location: &str,
    _workflow: &str,
    _argument: &str,
) -> Result<()> {
    Err("the service that runs workflows is not connected".into())
}

/// Wakes the service after the commit of a start.
pub fn started() {}

/// Sends an event to a function.
pub fn call(_call: &Call<'_>, _location: &str, _function: &str, _event: &Event) -> Outcome {
    Outcome::Failed {
        code: "INTERNAL".into(),
        problem: "the service that runs functions is not connected.".into(),
    }
}
