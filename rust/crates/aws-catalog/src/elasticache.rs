//! Bind the ElastiCache lifecycle to the catalog transaction and projection.
pub mod checks;
pub mod lifecycle;
pub mod snapshots;

use crate::{
    dispatch::{Context, Fields},
    ports::Directory,
    project::{Hooks, View},
    raw::Raw,
    store::{self, Row},
    value::Failure,
};
use time::OffsetDateTime;

pub(crate) const SITES: &[&str] = &[
    "elasticache.DescribeCacheClusters.handle",
    "elasticache.ModifyCacheCluster.handle",
    "elasticache.DeleteCacheCluster.handle",
    "elasticache.DescribeReplicationGroups.handle",
    "elasticache.ModifyReplicationGroup.handle",
    "elasticache.DeleteReplicationGroup.handle",
    "elasticache.CreateSnapshot.handle",
    "elasticache.DescribeSnapshots.handle",
    "elasticache.ModifyCacheCluster.checkUpdate",
    "elasticache.ModifyReplicationGroup.checkUpdate",
    "elasticache.DeleteSnapshot.checkInUse",
    "elasticache.Resources.cacheCluster.checkCreate",
    "elasticache.Resources.replicationGroup.checkCreate",
    "elasticache.ports",
];

pub(crate) fn current(db: &rusqlite::Connection, row: &Row) -> store::Result<Row> {
    match store::read::find_arn(db, &row.service, &row.arn) {
        Ok(v) if v.seq == row.seq && v.generation == row.generation => Ok(v),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(store::Error::Stale)
        }
        Err(e) => Err(e),
    }
}

pub(crate) struct CacheView {
    pub now: OffsetDateTime,
    pub nodes: bool,
}
impl Hooks for CacheView {
    fn decorate(
        &mut self,
        view: View,
        call: &Context<'_>,
        res: &serde_json::Value,
        row: &Row,
        _shape: &str,
        doc: &mut Fields,
    ) -> Result<(), Failure> {
        if view != View::ElastiCache {
            return Err(crate::authorize::internal());
        }
        let port = |id: &str| {
            call.request
                .extensions()
                .get::<Directory>()?
                .endpoints
                .read()
                .ok()?
                .iter()
                .find(|v| v.id == id)
                .map(|v| v.number)
        };
        lifecycle::view(
            crate::members::text(res, "Kind"),
            row,
            doc,
            self.now,
            call.spec["Kind"] == "delete",
            self.nodes,
            &port,
        )
    }
}
impl CacheView {
    pub fn new(now: OffsetDateTime, input: &Fields) -> Self {
        Self {
            now,
            nodes: input.get("ShowCacheNodeInfo") == Some(&Raw::Bool(true)),
        }
    }
}

pub(crate) fn fault(call: &Context<'_>, mut e: Failure) -> Failure {
    if call.service.definition().model == "elasticache" {
        match (call.name, e.fault.kind.as_str()) {
            ("DescribeSnapshots", "notfound") => e.code = Some("SnapshotNotFoundFault".into()),
            ("ModifyCacheCluster" | "ModifyReplicationGroup", "conflict") if e.code.is_none() => {
                e.code = Some(lifecycle::busy(crate::members::text(call.spec, "Resource")).into())
            }
            _ => {}
        }
    }
    e
}
