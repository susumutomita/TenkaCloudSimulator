//! The stored course of a container build.
use super::course::{Course, FAULT};
use rusqlite::{Connection, Result};

/// Store the course. A stopped or deleted build keeps its stored state.
pub fn save(db: &Connection, region: &str, id: &str, course: &Course, end: i64) -> Result<()> {
    db.execute(
        "UPDATE aws_codebuild_builds SET plan=?, end_ms=? WHERE region=? AND id=? AND stop_ms IS NULL",
        (course.text(), end, region, id),
    )?;
    Ok(())
}

/// End the container builds of an earlier process. Their containers ended with
/// that process, so no result can follow.
pub fn abandon(db: &Connection, now: i64) -> Result<()> {
    let builds = db
        .prepare(
            "SELECT region, id, plan FROM aws_codebuild_builds \
             WHERE substr(plan,1,1)='{' AND stop_ms IS NULL AND end_ms>?",
        )?
        .query_map([now], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)))?
        .collect::<Result<Vec<(String, String, String)>>>()?;
    for (region, id, plan) in builds {
        // A damaged row stays as it is, and reading that build reports it.
        let Some(mut course) = Course::read(&plan).ok().filter(|c| c.status.is_empty()) else {
            continue;
        };
        course.status = FAULT.into();
        save(db, &region, &id, &course, now)?;
    }
    Ok(())
}
