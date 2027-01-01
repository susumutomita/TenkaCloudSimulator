//! The workflows, their executions and the history of the steps. An execution
//! without an end is what is left to run. Its seed and the times at which its
//! waits ended are all that a run needs to repeat itself after a stop, up to
//! the wait where it was. saved counts the waits whose history is stored.
use super::language::Entry;
use crate::{
    PROJECT,
    front::{Result, exhausted, missing},
    message::{seconds_text, uuid},
    moment,
    regional::resource,
    rest::go_json,
};
use rusqlite::{Connection, Transaction, params, types::ToSql};
use serde_json::{Map, Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id::random_hex};

pub const MOST_ACTIVE: i64 = 10;
const MOST_QUEUED: i64 = 100;
const MOST_REVISIONS: i64 = 20; // of a workflow
const MOST_SOURCES: i64 = 4 << 20; // bytes of all revisions with their variables
const MOST_ARGUMENTS: i64 = 8 << 20; // bytes of the executions that are left to run
const MOST_EXECUTIONS: i64 = 200; // that ended
const MOST_HISTORY: i64 = 16 << 20;
const STEP_SIZE: i64 = 200; // about what a row of the history takes without its texts

pub fn now(host: &dyn Host) -> String {
    moment::stamp(host.unix_nanos())
}

/// The name of a workflow.
pub fn name(location: &str, id: &str) -> String {
    resource(location, "workflows", id)
}

fn length(text: &str) -> i64 {
    i64::try_from(text.len()).unwrap_or(i64::MAX)
}

/// A map as it is stored, null when it is not given.
pub fn stored(map: Option<&Value>) -> Result<String> {
    Ok(go_json(&map)?)
}

/// Sets a member unless its text is empty.
fn set(members: &mut Map<String, Value>, name: &str, text: String) {
    if !text.is_empty() {
        members.insert(name.into(), text.into());
    }
}

/// Sets a member to the JSON in text, if there is something in it.
fn set_json(members: &mut Map<String, Value>, name: &str, text: &str) -> Result<()> {
    if !text.is_empty() {
        let value: Value = serde_json::from_str(text)?;
        if !value.is_null() && value != json!({}) {
            members.insert(name.into(), value);
        }
    }
    Ok(())
}

/// A google.cloud.workflows.v1.Workflow with one of its revisions.
pub struct Workflow {
    pub members: Map<String, Value>,
    pub revision: i64,
    /// The variables as they are stored.
    pub environment: String,
}

impl Workflow {
    pub fn text(&self, member: &str) -> &str {
        self.members
            .get(member)
            .and_then(Value::as_str)
            .unwrap_or_default()
    }
}

/// The workflows, or revisions of one, that rule selects.
pub fn workflows(
    tx: &Connection,
    location: &str,
    rule: &str,
    given: &[&dyn ToSql],
) -> Result<Vec<Workflow>> {
    let mut query = tx.prepare(&format!(
        "SELECT w.id, w.description, w.labels, w.log_level, w.history_level, w.created, w.updated,
         r.seq, r.id, r.source, r.environment, r.created FROM gcp_workflows w JOIN gcp_workflows_revisions r
         ON r.project=w.project AND r.location=w.location AND r.workflow=w.id WHERE w.project=? AND w.location=? AND {rule}"
    ))?;
    let project = PROJECT.get();
    let mut all: Vec<&dyn ToSql> = vec![&project, &location];
    all.extend(given);
    let mut rows = query.query(&all[..])?;
    let mut found = Vec::new();
    while let Some(r) = rows.next()? {
        let mut w = Map::new();
        w.insert(
            "name".into(),
            name(location, &r.get::<_, String>(0)?).into(),
        );
        w.insert("state".into(), "ACTIVE".into());
        for (column, member) in [
            (1, "description"),
            (3, "callLogLevel"),
            (4, "executionHistoryLevel"),
            (5, "createTime"),
            (6, "updateTime"),
            (8, "revisionId"),
            (9, "sourceContents"),
            (11, "revisionCreateTime"),
        ] {
            set(&mut w, member, r.get(column)?);
        }
        let environment: String = r.get(10)?;
        set_json(&mut w, "labels", &r.get::<_, String>(2)?)?;
        set_json(&mut w, "userEnvVars", &environment)?;
        found.push(Workflow {
            members: w,
            revision: r.get(7)?,
            environment,
        });
    }
    Ok(found)
}

pub fn workflow(tx: &Connection, location: &str, id: &str) -> Result<Workflow> {
    workflows(tx, location, "w.id=? AND r.seq=w.revision", &[&id])?
        .pop()
        .ok_or_else(|| {
            missing(format!(
                "The workflow {} does not exist.",
                name(location, id)
            ))
        })
}

/// Stores a new revision of a workflow and makes it the current one. Old
/// revisions make room, except the ones that an execution still needs.
pub fn revise(
    tx: &Transaction<'_>,
    host: &dyn Host,
    (location, id): (&str, &str),
    ordinal: u64,
    (source, environment, created): (&str, &str, &str),
) -> Result<()> {
    let revision = format!("{ordinal:06}-{}", &random_hex::<2>(host)?[..3]);
    let project = PROJECT.get();
    tx.execute(
        "INSERT INTO gcp_workflows_revisions(project,location,workflow,id,source,environment,created) VALUES(?,?,?,?,?,?,?)",
        params![project, location, id, revision, source, environment, created],
    )?;
    tx.execute(
        "UPDATE gcp_workflows SET revision=? WHERE project=? AND location=? AND id=?",
        params![tx.last_insert_rowid(), project, location, id],
    )?;
    const SPARE: &str = "AND seq NOT IN (SELECT revision FROM gcp_workflows WHERE project=?1)
        AND seq NOT IN (SELECT revision FROM gcp_workflows_executions WHERE project=?1 AND ended='')";
    const SIZE: &str = "octet_length(source)+octet_length(environment)";
    tx.execute(
        &format!(
            "DELETE FROM gcp_workflows_revisions WHERE project=?1 AND location=?2 AND workflow=?3 AND seq<=(
             SELECT seq FROM gcp_workflows_revisions WHERE project=?1 AND location=?2 AND workflow=?3 ORDER BY seq DESC LIMIT 1 OFFSET ?4) {SPARE}"
        ),
        params![project, location, id, MOST_REVISIONS],
    )?;
    tx.execute(
        &format!(
            "DELETE FROM gcp_workflows_revisions WHERE seq IN (SELECT seq FROM (
             SELECT seq, SUM({SIZE}) OVER (ORDER BY seq DESC) AS total FROM gcp_workflows_revisions WHERE project=?1) WHERE total>?2) {SPARE}"
        ),
        params![project, MOST_SOURCES],
    )?;
    let total: i64 = tx.query_row(
        &format!("SELECT COALESCE(SUM({SIZE}),0) FROM gcp_workflows_revisions WHERE project=?"),
        [project],
        |r| r.get(0),
    )?;
    if total > MOST_SOURCES {
        return Err(exhausted(format!(
            "The workflows of the simulator hold at most {MOST_SOURCES} bytes of source and environment variables in all."
        )));
    }
    Ok(())
}

/// A google.cloud.workflows.executions.v1.Execution.
pub struct Execution {
    pub seq: i64,
    pub id: String,
    pub state: String,
    pub ended: bool,
    pub members: Map<String, Value>,
}

/// The executions of a workflow that rule selects, with what the basic view has
/// or with all.
pub fn executions(
    tx: &Connection,
    (location, workflow): (&str, &str),
    full: bool,
    rule: &str,
    given: &[&dyn ToSql],
) -> Result<Vec<Execution>> {
    let more = if full {
        ", argument, result, error, status, labels, log_level, history_level, unbuffered"
    } else {
        ""
    };
    let mut query = tx.prepare(&format!(
        "SELECT seq, id, created, started, ended, state, revision_id{more} FROM gcp_workflows_executions
         WHERE project=? AND location=? AND workflow=? AND {rule}"
    ))?;
    let project = PROJECT.get();
    let mut all: Vec<&dyn ToSql> = vec![&project, &location, &workflow];
    all.extend(given);
    let mut rows = query.query(&all[..])?;
    let mut found = Vec::new();
    while let Some(r) = rows.next()? {
        let id: String = r.get(1)?;
        let (started, ended): (String, String) = (r.get(3)?, r.get(4)?);
        let mut x = Map::new();
        let of = name(location, workflow);
        x.insert("name".into(), format!("{of}/executions/{id}").into());
        if !started.is_empty() && !ended.is_empty() {
            let (began, end) = moment::parse(&started)
                .zip(moment::parse(&ended))
                .ok_or("a time of an execution is damaged")?;
            let took = i64::try_from((end - began).max(0)).unwrap_or(i64::MAX);
            x.insert("duration".into(), seconds_text(took).into());
        }
        let ends = !ended.is_empty();
        set(&mut x, "startTime", started);
        set(&mut x, "endTime", ended);
        set(&mut x, "createTime", r.get(2)?);
        set(&mut x, "state", r.get(5)?);
        set(&mut x, "workflowRevisionId", r.get(6)?);
        if full {
            set(&mut x, "argument", r.get(7)?);
            set(&mut x, "result", r.get(8)?);
            set_json(&mut x, "error", &r.get::<_, String>(9)?)?;
            set_json(&mut x, "status", &r.get::<_, String>(10)?)?;
            set_json(&mut x, "labels", &r.get::<_, String>(11)?)?;
            set(&mut x, "callLogLevel", r.get(12)?);
            set(&mut x, "executionHistoryLevel", r.get(13)?);
            if r.get(14)? {
                x.insert(
                    "disableConcurrencyQuotaOverflowBuffering".into(),
                    true.into(),
                );
            }
        }
        found.push(Execution {
            seq: r.get(0)?,
            id,
            state: r.get(5)?,
            ended: ends,
            members: x,
        });
    }
    Ok(found)
}

pub fn execution(
    tx: &Connection,
    (location, workflow, id): (&str, &str, &str),
    full: bool,
) -> Result<Execution> {
    executions(tx, (location, workflow), full, "id=?", &[&id])?
        .pop()
        .ok_or_else(|| {
            missing(format!(
                "The execution {}/executions/{id} does not exist.",
                name(location, workflow)
            ))
        })
}

/// What the caller says of a new execution.
#[derive(Default)]
pub struct New<'a> {
    /// A JSON text that a run can take, or empty.
    pub argument: &'a str,
    pub labels: Option<&'a Value>,
    pub log_level: &'a str,
    pub history_level: &'a str,
    /// It must not wait for its turn.
    pub unbuffered: bool,
}

/// Creates an execution of a workflow. The caller rings the bell when tx is
/// committed.
pub fn start(
    tx: &Transaction<'_>,
    host: &dyn Host,
    location: &str,
    id: &str,
    new: &New<'_>,
) -> Result<Execution> {
    let w = workflow(tx, location, id)?;
    let (active, queued, waiting): (i64, i64, i64) = tx.query_row(
        "SELECT COUNT(*) FILTER (WHERE state='ACTIVE'), COUNT(*) FILTER (WHERE state='QUEUED'), COALESCE(SUM(octet_length(argument)),0)
         FROM gcp_workflows_executions WHERE project=? AND ended=''",
        [PROJECT.get()],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
    )?;
    let waits = active >= MOST_ACTIVE;
    let size = length(new.argument);
    if waits && new.unbuffered {
        return Err(exhausted(format!(
            "{MOST_ACTIVE} executions are active, as many as the simulator runs at once, and the execution must not wait."
        )));
    }
    if queued >= MOST_QUEUED {
        return Err(exhausted(format!(
            "{MOST_QUEUED} executions wait, as many as the simulator keeps."
        )));
    }
    if waiting + size > MOST_ARGUMENTS {
        return Err(exhausted(format!(
            "The arguments of the executions that did not end are larger than the limit of the simulator, {MOST_ARGUMENTS} bytes in all."
        )));
    }
    let labels = stored(new.labels.or_else(|| w.members.get("labels")))?;
    let level = |own: &str, member: &str| {
        let level = if own.is_empty() { w.text(member) } else { own };
        level.to_owned()
    };
    let mut seed = [0; 32];
    host.random(&mut seed)?;
    let (execution, created) = (uuid(host)?, now(host));
    tx.execute(
        "INSERT INTO gcp_workflows_executions(project,location,workflow,id,revision,revision_id,state,argument,labels,
         log_level,history_level,unbuffered,created,started,seed,size) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        params![
            PROJECT.get(),
            location,
            id,
            execution,
            w.revision,
            w.text("revisionId"),
            if waits { "QUEUED" } else { "ACTIVE" },
            new.argument,
            labels,
            level(new.log_level, "callLogLevel"),
            level(new.history_level, "executionHistoryLevel"),
            new.unbuffered,
            created,
            if waits { "" } else { &created },
            seed,
            size + length(&labels),
        ],
    )?;
    self::execution(tx, (location, id, &execution), true)
}

/// How an execution ends.
pub struct Outcome {
    pub state: &'static str,
    /// JSON text.
    pub result: String,
    /// The error as the API shows it.
    pub error: Value,
}

/// Ends an active execution and makes room in the history. false is that it
/// has an end, or was deleted with its workflow.
pub fn finish(tx: &Transaction<'_>, host: &dyn Host, seq: i64, how: &Outcome) -> Result<bool> {
    let error = if how.error.is_null() {
        String::new()
    } else {
        go_json(&how.error)?
    };
    let now = now(host);
    let changed = tx.execute(
        "UPDATE gcp_workflows_executions SET state=?, result=?, error=?, ended=?, size=size+?+(
         SELECT COALESCE(SUM(?+octet_length(routine)+octet_length(step)+octet_length(exception)),0)
         FROM gcp_workflows_steps WHERE execution=seq) WHERE seq=? AND ended=''",
        params![
            how.state,
            how.result,
            error,
            now,
            length(&how.result) + length(&error),
            STEP_SIZE,
            seq
        ],
    )?;
    if changed != 1 {
        return Ok(false);
    }
    tx.execute(
        "UPDATE gcp_workflows_steps SET state='STATE_CANCELLED', updated=? WHERE execution=? AND state='STATE_IN_PROGRESS'",
        params![now, seq],
    )?;
    tx.execute("DELETE FROM gcp_workflows_waits WHERE execution=?", [seq])?;
    // The ones that ended last stay, however early they were created, and always
    // this one. Without the Z, the texts of the times sort like the times.
    tx.execute(
        "DELETE FROM gcp_workflows_executions WHERE seq<>?1 AND seq IN (SELECT seq FROM (
         SELECT seq, ROW_NUMBER() OVER last AS place, SUM(size) OVER last AS total FROM gcp_workflows_executions WHERE project=?2 AND ended<>''
         WINDOW last AS (ORDER BY rtrim(ended,'Z') DESC, seq DESC)) WHERE place>?3 OR total>?4)",
        params![seq, PROJECT.get(), MOST_EXECUTIONS, MOST_HISTORY],
    )?;
    Ok(true)
}

/// Stores the steps that changed, and the step where the execution is. false
/// is that it has an end, or was deleted with its workflow.
pub fn keep(
    tx: &Transaction<'_>,
    seq: i64,
    entries: &[Entry],
    (routine, step): (&str, &str),
) -> Result<bool> {
    let status = json!({"currentSteps": [{"routine": routine, "step": step}]});
    let changed = tx.execute(
        "UPDATE gcp_workflows_executions SET status=? WHERE seq=? AND ended=''",
        params![go_json(&status)?, seq],
    )?;
    if changed != 1 {
        return Ok(false);
    }
    let mut row = tx.prepare(
        "INSERT INTO gcp_workflows_steps(execution,entry,parent,previous,routine,step,kind,state,created,updated,thread,progress,number,exception)
         VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(execution,entry) DO UPDATE SET state=excluded.state, updated=excluded.updated, exception=excluded.exception",
    )?;
    for s in entries.iter().filter(|s| s.changed) {
        row.execute(params![
            seq,
            s.id,
            s.parent,
            s.previous,
            s.routine,
            s.step,
            s.kind,
            s.state,
            moment::stamp(s.created),
            moment::stamp(s.updated),
            s.thread,
            s.progress,
            s.number,
            s.exception
        ])?;
    }
    Ok(true)
}

/// The steps of an execution in their order, each with its number.
pub fn history(tx: &Connection, x: &Execution) -> Result<Vec<(i64, Value)>> {
    let mut query = tx.prepare(
        "SELECT entry,parent,previous,routine,step,kind,state,created,updated,thread,progress,number,exception
         FROM gcp_workflows_steps WHERE execution=? ORDER BY entry",
    )?;
    let of = x.members.get("name").and_then(Value::as_str).unwrap_or("");
    let (mut all, mut places) = (Vec::<(i64, Value)>::new(), BTreeMap::new());
    let mut rows = query.query([x.seq])?;
    while let Some(r) = rows.next()? {
        let (number, parent, previous): (i64, i64, i64) = (r.get(0)?, r.get(1)?, r.get(2)?);
        let id = number.to_string();
        let mut way = Map::new();
        for (of, back, forth, many) in [
            (parent, "parent", "children", true),
            (previous, "previous", "next", false),
        ] {
            if let Some((_, other)) = places.get(&of).and_then(|i: &usize| all.get_mut(*i)) {
                way.insert(back.into(), of.to_string().into());
                let linked = &mut other["navigationInfo"][forth];
                match linked {
                    Value::Array(list) => list.push(id.clone().into()),
                    Value::Null if many => *linked = json!([id]),
                    Value::Null => *linked = id.clone().into(),
                    _ => {}
                }
            }
        }
        let mut step = json!({
            "name": format!("{of}/stepEntries/{id}"), "entryId": id, "navigationInfo": way,
            "routine": r.get::<_, String>(3)?, "step": r.get::<_, String>(4)?,
            "stepType": r.get::<_, String>(5)?, "state": r.get::<_, String>(6)?,
            "createTime": r.get::<_, String>(7)?, "updateTime": r.get::<_, String>(8)?,
        });
        let (progress, count): (String, i64) = (r.get(10)?, r.get(11)?);
        if !progress.is_empty() {
            let mut about = Map::new();
            set(&mut about, "threadId", r.get(9)?);
            set(&mut about, "progressType", progress);
            if count > 0 {
                set(&mut about, "progressNumber", count.to_string());
            }
            step["stepEntryMetadata"] = about.into();
        }
        let exception: String = r.get(12)?;
        if !exception.is_empty() {
            step["exception"] = json!({"payload": exception});
        }
        places.insert(number, all.len());
        all.push((number, step));
    }
    Ok(all)
}
