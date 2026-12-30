//! Compute only response fields. Membership is read for Describe operations,
//! never after committing a write that another request could have replaced.
use super::{checks, clusters::*};
use crate::{
    authorize::internal,
    dispatch::{Context, Fields},
    project::{Hooks, View},
    raw::Raw,
    references::Result,
    store::Row,
    value::Failure,
};
use rusqlite::Connection;
use serde_json::Value;
use time::OffsetDateTime;

pub struct DatabaseView<'a> {
    pub db: &'a Connection,
    pub now: OffsetDateTime,
}

impl Hooks for DatabaseView<'_> {
    fn project_response(
        &mut self,
        _: &Context<'_>,
        res: &Value,
        d: &mut Fields,
    ) -> std::result::Result<(), Failure> {
        if res["ProjectResponse"] != "rds.Resources.dbInstance.projectResponse" {
            return Err(internal());
        }
        checks::omit(d);
        Ok(())
    }
    fn decorate(
        &mut self,
        view: View,
        call: &Context<'_>,
        res: &Value,
        r: &Row,
        _: &str,
        d: &mut Fields,
    ) -> std::result::Result<(), Failure> {
        if call.spec["Kind"] == "delete" && call.spec["Resource"] == res["Kind"] {
            return Ok(());
        }
        let is_aurora = match view {
            View::Aurora if aurora_tracked(&r.document) => true,
            View::DocDb if tracked(&r.document) => false,
            View::Aurora | View::DocDb => return Ok(()),
            _ => return Err(internal()),
        };
        self.decorate_row(r, d, is_aurora, call.spec["Kind"] == "list")
            .map_err(|_| internal())
    }
}
impl DatabaseView<'_> {
    fn decorate_row(&self, r: &Row, d: &mut Fields, is_aurora: bool, list: bool) -> Result<()> {
        let phase = if is_aurora {
            aurora_status(&r.document, self.now)?
        } else if list && r.kind == "dbInstance" {
            instance_status(self.db, r, self.now)?
        } else {
            status(&r.document, self.now)?
        };
        match r.kind.as_str() {
            "dbCluster" => {
                d.insert("Status".into(), Raw::String(phase));
                if list {
                    let entries = members(self.db, r, is_aurora)?
                        .into_iter()
                        .enumerate()
                        .map(|(i, m)| {
                            let mut entry = Fields::from([
                                ("DBInstanceIdentifier".into(), Raw::String(m.name)),
                                ("IsClusterWriter".into(), Raw::Bool(i == 0)),
                            ]);
                            if is_aurora {
                                entry.insert(
                                    "DBClusterParameterGroupStatus".into(),
                                    Raw::String("in-sync".into()),
                                );
                            }
                            if let Some(tier) = m.document.get("PromotionTier") {
                                entry.insert("PromotionTier".into(), tier.clone());
                            }
                            Raw::Object(entry)
                        })
                        .collect();
                    d.insert("DBClusterMembers".into(), Raw::Array(entries));
                }
            }
            "dbInstance" => {
                d.insert("DBInstanceStatus".into(), Raw::String(phase));
            }
            "dbClusterSnapshot" => {
                d.insert(
                    "PercentProgress".into(),
                    Raw::Number(if phase == "available" { "100" } else { "0" }.into()),
                );
                d.insert("Status".into(), Raw::String(phase));
            }
            _ => (),
        }
        Ok(())
    }
}
