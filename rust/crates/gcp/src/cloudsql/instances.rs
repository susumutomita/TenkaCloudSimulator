//! The stored instances.
use super::fields::{self, UNICODE};
use super::{Call, PROJECT, REGIONS, ROOT, Result, broken, error, invalid, rules};
use crate::{catalog, moment, rest::go_json};
use rusqlite::{OptionalExtension, Row, params};
use serde_json::{Value, json};
use tenka_sim_rules::gcp::cloudsql::reference::{self, Version};
use tenka_sim_rules::gcp::cloudsql::{Instance, Parent};

pub(super) struct Stored {
    pub seq: i64,
    pub instance: Instance,
    pub version: &'static Version,
    created: String,
}

impl Stored {
    fn read(row: &Row<'_>) -> Result<Self> {
        let instance: Instance = serde_json::from_str(&row.get::<_, String>(1)?)?;
        Ok(Self {
            seq: row.get(0)?,
            version: reference::version(&instance.database_version).ok_or_else(broken)?,
            instance,
            created: row.get(2)?,
        })
    }

    pub fn link(&self) -> String {
        format!("{ROOT}{PROJECT}/instances/{}", self.instance.name)
    }

    pub fn parent(&self) -> Parent<'_> {
        Parent {
            project: PROJECT.get(),
            name: &self.instance.name,
            version: self.version,
        }
    }

    pub fn show(&self) -> Result<Value> {
        let Instance { name, region, .. } = &self.instance;
        let mut out = serde_json::to_value(&self.instance)?;
        for (member, value) in [
            ("kind", json!("sql#instance")),
            ("state", json!("PENDING_CREATE")),
            ("project", json!(PROJECT)),
            ("instanceType", json!("CLOUD_SQL_INSTANCE")),
            ("backendType", json!("SECOND_GEN")),
            (
                "connectionName",
                json!(format!("{PROJECT}:{region}:{name}")),
            ),
            ("createTime", json!(self.created)),
            ("selfLink", json!(self.link())),
        ] {
            out[member] = value;
        }
        Ok(out)
    }
}

impl Call<'_> {
    /// The time of the request, in milliseconds.
    pub(super) fn stamp(&self) -> String {
        format!("{}Z", &moment::sortable(self.now)[..23])
    }

    /// The instance of the path.
    pub(super) fn instance(&self) -> Result<Stored> {
        self.tx
            .query_row(
                "SELECT seq, spec, created FROM gcp_sql_instances WHERE project=? AND name=?",
                [PROJECT.get(), &self.ids[0]],
                |row| Ok(Stored::read(row)),
            )
            .optional()?
            .ok_or_else(|| {
                error(
                    404,
                    "instanceDoesNotExist",
                    "The Cloud SQL instance does not exist.",
                )
            })?
    }

    /// What the instance is after the request.
    fn next(&self, stored: Option<&Instance>) -> Result<Instance> {
        let given = fields::instance(stored, self.body)?;
        Ok(given.accept(PROJECT.get(), &REGIONS, UNICODE, stored)?)
    }

    /// A private network that the request sets must exist.
    fn check_network(&self, next: &Instance, stored: Option<&Instance>) -> Result<()> {
        let Some(name) = next.new_network(stored) else {
            return Ok(());
        };
        if catalog::exists(self.tx, "compute", "networks", name)? {
            return Ok(());
        }
        Err(invalid("ipConfiguration.privateNetwork is not a VPC network of the simulator.").into())
    }

    pub(super) fn insert_instance(&self) -> Result<Value> {
        let next = self.next(None)?;
        let (stored, taken) = self.tx.query_row(
            "SELECT count(*), coalesce(sum(name=?), 0) FROM gcp_sql_instances WHERE project=?",
            [&next.name, PROJECT.get()],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        rules::room(stored, taken)?;
        self.check_network(&next, None)?;
        let seq = self.tx.query_row(
            "INSERT INTO gcp_sql_instances(project, name, spec, created) VALUES(?,?,?,?) RETURNING seq",
            params![PROJECT, next.name, go_json(&next)?, self.stamp()],
            |r| r.get(0),
        )?;
        self.begin("CREATE", &next.name, seq, 0)
    }

    pub(super) fn patch_instance(&self) -> Result<Value> {
        let stored = self.instance()?;
        let next = self.next(Some(&stored.instance))?;
        self.check_network(&next, Some(&stored.instance))?;
        self.tx.execute(
            "UPDATE gcp_sql_instances SET spec=? WHERE seq=?",
            params![go_json(&next)?, stored.seq],
        )?;
        self.finish("UPDATE", &next.name, stored.seq)
    }

    pub(super) fn delete_instance(&self) -> Result<Value> {
        let stored = self.instance()?;
        stored.instance.check_delete()?;
        self.tx
            .execute("DELETE FROM gcp_sql_instances WHERE seq=?", [stored.seq])?;
        self.withdraw(stored.seq, None)?;
        self.finish("DELETE", &stored.instance.name, stored.seq)
    }

    pub(super) fn list_instances(&self) -> Result<Value> {
        self.page(
            "sql#instancesList",
            "SELECT seq, spec, created FROM gcp_sql_instances WHERE project=?",
            &[&PROJECT.get()],
            json!([PROJECT]),
            |row| {
                let stored = Stored::read(row)?;
                Ok((stored.seq, stored.show()?))
            },
        )
    }
}
