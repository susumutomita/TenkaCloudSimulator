use super::super::{lease::Database, store};
use super::{Registry, Result, Scope, Snapshot, snapshot};
use tenka_sim_guest::qga::Context;
impl Registry {
    /// Build once per open database and share across readers and mutators.
    /// Synchronous actor methods must run on blocking workers.
    pub fn sqlite(db: Database) -> Self {
        Self::new(move |ctx, scope| read(&db, ctx, scope))
    }
}
pub(super) fn read(db: &Database, ctx: &Context, scope: &Scope) -> Result<Snapshot> {
    ctx.check()?;
    let mut conn = db.lock().map_err(|_| "EC2 network database poisoned")?;
    ctx.check()?;
    let tx = conn.transaction()?;
    let ids = tx
        .prepare(
            "SELECT id FROM aws_ec2_network_resources
     WHERE region=? AND stack_id=? ORDER BY id LIMIT 1001",
        )?
        .query_map([&scope.region, &scope.owner], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    if ids.len() > 1000 {
        return Err("network quota invariant".into());
    }
    let mut rows = Vec::with_capacity(ids.len());
    for id in ids {
        ctx.check()?;
        rows.push(
            store::load(&tx, &scope.region, &id).map_err(|_| "invalid EC2 network resource")?,
        );
    }
    let result = snapshot(scope, &rows)?;
    ctx.check()?;
    tx.commit()?;
    Ok(result)
}
