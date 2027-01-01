//! The flags and the machine types.
use super::{Call, REGIONS, Result, invalid};
use crate::front::first;
use serde_json::{Value, json};
use tenka_sim_rules::gcp::cloudsql::flags::{self, Flag, Kind};
use tenka_sim_rules::gcp::cloudsql::reference::{TIERS, version};

fn flag(flag: &Flag) -> Value {
    let versions: Vec<&str> = flag.versions.iter().map(|v| v.name).collect();
    let mut out = json!({
        "kind": "sql#flag", "name": flag.name, "type": flag.kind.name(), "appliesTo": versions,
        "requiresRestart": flag.restart, "flagScope": "SQL_FLAG_SCOPE_DATABASE",
    });
    match flag.kind {
        Kind::Integer(least, most) => {
            out["minValue"] = least.to_string().into();
            out["maxValue"] = most.to_string().into();
        }
        Kind::Text(values) | Kind::Repeated(values) => {
            out["allowedStringValues"] = values.split(' ').collect();
        }
        Kind::Boolean | Kind::Float(_) => {}
    }
    out
}

pub(super) fn tiers() -> Value {
    let items: Value = TIERS
        .iter()
        .map(|tier| {
            json!({
                "kind": "sql#tier", "tier": tier.name, "RAM": tier.memory.to_string(),
                "DiskQuota": (tier.disk << 30).to_string(), "region": REGIONS,
            })
        })
        .collect();
    json!({"kind": "sql#tiersList", "items": items})
}

impl Call<'_> {
    pub(super) fn flags(&self) -> Result<Value> {
        let name = first(&self.query, "databaseVersion");
        let wanted = version(name);
        if !name.is_empty() && wanted.is_none() {
            return Err(
                invalid("databaseVersion is not a version that the simulator knows.").into(),
            );
        }
        let items: Value = flags::all()
            .filter(|f| wanted.is_none_or(|v| f.is_for(v)))
            .map(|f| flag(&f))
            .collect();
        Ok(json!({"kind": "sql#flagsList", "items": items}))
    }
}
