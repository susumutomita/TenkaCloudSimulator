use tenka_sim_core::schema::Result;
use tenka_sim_rules::scope;
pub fn bind(tx: &rusqlite::Transaction<'_>, owner: &str) -> Result<()> {
    scope::rosa(owner)?;
    tx.execute(
        "INSERT INTO rosa_scope VALUES(1,?) ON CONFLICT DO NOTHING",
        [owner],
    )?;
    let saved: String =
        tx.query_row("SELECT owner FROM rosa_scope WHERE singleton=1", [], |r| {
            r.get(0)
        })?;
    scope::rosa_binding(&saved, owner)?;
    Ok(())
}
