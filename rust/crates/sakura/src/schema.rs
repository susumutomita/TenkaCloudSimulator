use tenka_sim_core::schema::Result;
use tenka_sim_rules::scope;
pub fn check(
    tx: &rusqlite::Transaction<'_>,
    [environment, project, zone, owner]: [&str; 4],
) -> Result<[bool; 2]> {
    scope::disk_scope([environment, project, zone, owner])?;
    let mut new = [false; 2];
    for (kind, fresh) in ["disk", "server"].into_iter().zip(&mut new) {
        let scope = format!("sakura_{kind}_scope");
        let resources = format!("sakura_{kind}s");
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN (?,?)",
            [&scope, &resources],
            |r| r.get(0),
        )?;
        *fresh = scope::fresh(count)?;
        if *fresh {
            continue;
        }
        let query = format!(
            "SELECT version,environment,project,zone,owner,next_id FROM {scope} WHERE singleton=1"
        );
        let mut statement = tx.prepare(&query)?;
        let mut rows = statement.query([])?;
        let row = scope::binding(rows.next()?)?;
        scope::matches(row.get::<_, i64>(0)?, 1)?;
        for (index, value) in [environment, project, zone, owner].into_iter().enumerate() {
            scope::matches(row.get::<_, String>(index + 1)?.as_str(), value)?;
        }
        let next: i64 = row.get(5)?;
        let max: i64 = tx.query_row(
            &format!("SELECT COALESCE(MAX(id),0) FROM {resources}"),
            [],
            |r| r.get(0),
        )?;
        scope::next_id(next, max)?;
    }
    Ok(new)
}
pub fn bind(
    tx: &rusqlite::Transaction<'_>,
    [environment, project, zone, owner]: [&str; 4],
    new: [bool; 2],
) -> Result<()> {
    for (kind, fresh) in ["disk", "server"].into_iter().zip(new) {
        if fresh {
            tx.execute(
                &format!("INSERT INTO sakura_{kind}_scope VALUES(1,1,?,?,?,?,1)"),
                [environment, project, zone, owner],
            )?;
        }
    }
    Ok(())
}
