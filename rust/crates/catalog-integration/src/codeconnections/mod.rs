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

pub fn service() -> tenka_sim_aws_catalog::Service {
    use tenka_sim_aws_catalog::{raw::Fault, table::Hooks, value::Failure};
    static HOOKS: Hooks = Hooks {
        check: "codeconnections.CreateConnection.check",
        validate: |fields| {
            let has = |k| matches!(fields.get(k),Some(Raw::String(v)) if !v.is_empty());
            if !tenka_sim_rules::aws::codeconnections::valid_source(
                has("ProviderType"),
                has("HostArn"),
            ) {
                return Err(Failure {
                    fault: Fault::invalid("Specify exactly one of ProviderType or HostArn."),
                    code: Some("ValidationException".into()),
                    fields: Default::default(),
                });
            }
            Ok(())
        },
        record: "codeconnections.CreateConnection.record",
        insert: |request, row| {
            let Some(config) = request.extensions().get::<std::sync::Arc<Connections>>() else {
                return false;
            };
            config.record(row);
            true
        },
    };
    tenka_sim_aws_catalog::load("codeconnections")
        .expect("embedded CodeConnections declaration")
        .with_hooks(&HOOKS)
}

#[cfg(test)]
mod tests;
