use tenka_sim_core::schema::Result;
pub fn check(
    tx: &rusqlite::Transaction<'_>,
    [environment, project, zone, owner]: [&str; 4],
) -> Result<[bool; 2]> {
    const MISMATCH: &str = "disk database configuration mismatch or unbound state";
    for value in [environment, project, zone, owner] {
        if !(1..=128).contains(&value.chars().count())
            || value.trim() != value
            || value.chars().any(char::is_control)
        {
            return Err("invalid disk configuration".into());
        }
    }
    let mut new = [false; 2];
    for (kind, fresh) in ["disk", "server"].into_iter().zip(&mut new) {
        let scope = format!("sakura_{kind}_scope");
        let resources = format!("sakura_{kind}s");
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN (?,?)",
            [&scope, &resources],
            |r| r.get(0),
        )?;
        match count {
            0 => {
                *fresh = true;
                continue;
            }
            2 => {}
            _ => return Err(MISMATCH.into()),
        }
        let query = format!(
            "SELECT version,environment,project,zone,owner,next_id FROM {scope} WHERE singleton=1"
        );
        let mut statement = tx.prepare(&query)?;
        let mut rows = statement.query([])?;
        let row = rows.next()?.ok_or(MISMATCH)?;
        if row.get::<_, i64>(0)? != 1
            || row.get::<_, String>(1)? != environment
            || row.get::<_, String>(2)? != project
            || row.get::<_, String>(3)? != zone
            || row.get::<_, String>(4)? != owner
        {
            return Err(MISMATCH.into());
        }
        let next: i64 = row.get(5)?;
        let max: i64 = tx.query_row(
            &format!("SELECT COALESCE(MAX(id),0) FROM {resources}"),
            [],
            |r| r.get(0),
        )?;
        if next <= 0 || max >= next {
            return Err("invalid persisted disk state".into());
        }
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
