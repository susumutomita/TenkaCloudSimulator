//! Operator-approved CodeConnections handshakes. Only configured names
//! reach the catalog. Both endpoint spellings use the same storage scope.
use rusqlite::Connection;
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    raw::Raw,
    store::{Result, Row, read, write},
};
use tenka_sim_rules::aws::codeconnections::{Event, make_available};

#[derive(Clone, Default)]
pub struct Connections(pub BTreeSet<String>);

fn text<'a>(row: &'a Row, key: &str) -> Option<&'a str> {
    match row.document.get(key) {
        Some(Raw::String(value)) => Some(value),
        _ => None,
    }
}

impl Connections {
    fn available(&self, row: &Row, event: Event<'_>) -> bool {
        make_available(&self.0, &row.name, text(row, "ProviderType"), event)
    }

    /// CreateConnection record hook, after replay resolution and before insertion.
    pub fn record(&self, row: &mut Row) {
        if self.available(row, Event::Create) {
            row.document
                .insert("ConnectionStatus".into(), Raw::String("AVAILABLE".into()));
        }
    }

    /// Load all rows first. Commit each successful transition separately, as
    /// in the Go startup loop, retaining its original sequence and identity.
    pub fn complete(&self, db: &Connection) -> Result<()> {
        if self.0.is_empty() {
            return Ok(());
        }
        for mut row in read::list_kind(db, "codeconnections", "connection")? {
            let event = Event::Startup {
                status: text(&row, "ConnectionStatus"),
            };
            if !self.available(&row, event) {
                continue;
            }
            row.document
                .insert("ConnectionStatus".into(), Raw::String("AVAILABLE".into()));
            let tx = db.unchecked_transaction()?;
            write::update_row(&tx, &row)?;
            tx.commit()?;
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests;
