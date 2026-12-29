use tenka_sim_core::schema::Result;
pub fn bind(tx: &rusqlite::Transaction<'_>, owner: &str) -> Result<()> {
    if !(1..=64).contains(&owner.len())
        || !owner
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
    {
        return Err("ROSA requires a database and a valid local owner".into());
    }
    tx.execute(
        "INSERT INTO rosa_scope VALUES(1,?) ON CONFLICT DO NOTHING",
        [owner],
    )?;
    let saved: String =
        tx.query_row("SELECT owner FROM rosa_scope WHERE singleton=1", [], |r| {
            r.get(0)
        })?;
    if saved != owner {
        return Err("this database is bound to a different ROSA owner".into());
    }
    Ok(())
}
