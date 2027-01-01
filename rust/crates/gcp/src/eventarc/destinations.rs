//! The calls into Workflows, which starts an execution for every event.
use crate::PROJECT;
use crate::front::Result;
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
