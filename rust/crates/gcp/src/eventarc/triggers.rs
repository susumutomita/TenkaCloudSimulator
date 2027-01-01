//! The stored triggers.
use crate::front::Result;
use rusqlite::Transaction;
use tenka_sim_core::Host;

/// The trigger of a function.
pub struct Binding<'a> {
    pub location: &'a str,
    pub bucket: &'a str,
    /// The type of the events.
    pub kind: &'a str,
    /// The location of the function, and its ID.
    pub at: &'a str,
    pub function: &'a str,
    /// Whether a failed delivery is not repeated.
    pub once: bool,
}

/// Creates the trigger of a function in tx and returns its name.
pub fn bind(_tx: &Transaction<'_>, _host: &dyn Host, _binding: &Binding<'_>) -> Result<String> {
    Err("not ported yet".into())
}

/// Deletes the trigger of a function in tx with the deliveries that wait.
pub fn unbind(_tx: &Transaction<'_>, _at: &str, _function: &str) -> Result<()> {
    Err("not ported yet".into())
}
