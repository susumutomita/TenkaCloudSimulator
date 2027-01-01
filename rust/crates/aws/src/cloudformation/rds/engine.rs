//! The engine of the DB instance of a stack, as the records of the stack and of
//! Amazon RDS have it. The virtual machine of the stack runs it.
use super::{Record, input, stack};
use crate::cloudformation::machines::{Engine, Place};
use rusqlite::Transaction;
use serde_json::{Value, json};
use std::sync::Arc;
use time::OffsetDateTime;

/// Every value was checked when the stack was compiled.
struct Postgres {
    region: String,
    stack_id: String,
    name: String,
    groups: Vec<String>,
    database: String,
    username: String,
    password: String,
}

pub(crate) fn engine(record: &Record) -> Option<Arc<dyn Engine>> {
    let r = input::database(record)?;
    let text = |key: &str| r.properties[key].as_str().unwrap_or_default().to_owned();
    let groups = r.properties["VPCSecurityGroups"].as_array();
    Some(Arc::new(Postgres {
        region: record.region.clone(),
        stack_id: record.id.clone(),
        name: r.physical_id.clone(),
        groups: groups
            .into_iter()
            .flatten()
            .filter_map(|id| id.as_str().map(str::to_owned))
            .collect(),
        database: text("DBName"),
        username: text("MasterUsername"),
        password: text("MasterUserPassword"),
    }))
}

impl Engine for Postgres {
    fn place(&self, tx: &Transaction<'_>) -> Result<Place, String> {
        let (at, runs) = stack::instance_placement(tx, &self.region, &self.name, &self.stack_id)
            .map_err(|e| e.to_string())?;
        if runs {
            return Err(format!("DB instance {} already has an engine", self.name));
        }
        Ok(Place {
            subnet: at.subnet_id,
            groups: self.groups.clone(),
            address: at.address,
            endpoint: at.endpoint,
            port: u16::try_from(at.port).map_err(|e| e.to_string())?,
        })
    }
    fn settings(&self, place: &Place, reachable: bool) -> Value {
        json!({
            "Address": place.address,
            "Endpoint": place.endpoint,
            "Port": place.port,
            "Reachable": reachable,
            "Database": self.database,
            "Username": self.username,
            "Password": self.password,
        })
    }
    fn runs(&self, tx: &Transaction<'_>, version: &str, now: OffsetDateTime) -> Result<(), String> {
        stack::available(tx, &self.region, &self.name, &self.stack_id, version, now)
            .map_err(|e| e.to_string())
    }
}

/// Says how the DB instance came out when the start of its machine has ended.
#[cfg(all(feature = "python", not(target_family = "wasm")))]
pub(crate) fn settled(
    tx: &Transaction<'_>,
    host: &dyn tenka_sim_core::Host,
    record: &Record,
) -> super::Result<()> {
    let Some(r) = input::database(record) else {
        return Ok(());
    };
    let (_, runs) = stack::instance_placement(tx, &record.region, &r.physical_id, &record.id)
        .map_err(|_| super::internal())?;
    let (status, reason) = match runs {
        true => ("CREATE_COMPLETE", ""),
        false => (
            "CREATE_FAILED",
            "The virtual machine of the stack reported no database engine.",
        ),
    };
    crate::cloudformation::events::append(tx, host, record, Some(r), status, reason)
}
