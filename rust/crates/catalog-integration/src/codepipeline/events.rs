//! The events of state changes. The database notes each change of a status in
//! the transaction that makes it. So no event is lost, and an event tells of
//! nothing that did not happen. It does not depend on the execution, which can
//! leave the history before the delivery.
use super::{
    Result, broken,
    execution::detail,
    job::time,
    json::{list, text},
    stored,
};
use rusqlite::{Connection, params};
use serde_json::{Map, Value, json};
use tenka_sim_rules::aws::codepipeline::event_state;

const BATCH: usize = 100;
/// EventBridge gives up an event after 24 hours.
pub const LIFE_MS: i64 = 24 * 60 * 60 * 1000;

/// One state change of an execution, of a stage in it or of an action, as
/// "Monitoring CodePipeline events" describes it.
#[derive(Clone, Debug)]
pub struct Event {
    /// Its place among the noted events.
    pub seq: i64,
    /// 32 hexadecimal digits.
    pub id: String,
    pub region: String,
    /// The ARN of the pipeline.
    pub pipeline: String,
    pub at: i64,
    pub detail_type: String,
    pub state: String,
    /// The category of the action that changed, or nothing.
    pub category: String,
    pub detail: Value,
}

/// Delivers an event to the rules, functions and topics that want it.
pub trait Events: Send + Sync {
    /// An error means that nothing could be delivered at this time, so the
    /// event comes again.
    fn send(&self, event: &Event) -> std::result::Result<(), String>;
}

impl Event {
    /// The event as EventBridge gives it to a target.
    pub fn json(&self, account: &str) -> Value {
        let id = match self.id.len() {
            32 => [0..8, 8..12, 12..16, 16..20, 20..32]
                .map(|part| &self.id[part])
                .join("-"),
            _ => self.id.clone(),
        };
        json!({
            "version": "0",
            "id": id,
            "detail-type": self.detail_type,
            "source": "aws.codepipeline",
            "account": account,
            "time": time(self.at - self.at.rem_euclid(1000)),
            "region": self.region,
            "resources": [self.pipeline],
            "detail": self.detail,
        })
    }

    /// The same as text, with the characters that a stored document escapes.
    pub fn text(&self, account: &str) -> Result<String> {
        stored(&self.json(account))
    }
}

const NOTED: &[(&str, &str, &str, &str)] = &[
    ("Pipeline", "aws_codepipeline_executions", "seq", "start_ms"),
    ("Stage", "aws_codepipeline_stage_runs", "execution", "stage"),
    (
        "Action",
        "aws_codepipeline_actions",
        "execution",
        "stage,action,detail,start_ms",
    ),
];

/// What an execution did not store before pipelines had connection sources.
const LATER: [(&str, &str); 2] = [
    ("trigger_type", "'StartPipelineExecution'"),
    ("sources", "'{}'"),
];

/// Bring a database of an earlier release up to date, and let the database note
/// changes, or end that when nobody reads them.
pub fn prepare(db: &Connection, wanted: bool) -> rusqlite::Result<()> {
    let tx = db.unchecked_transaction()?;
    for (column, default) in LATER {
        let known: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM pragma_table_info('aws_codepipeline_executions') WHERE name=?)",
            [column],
            |row| row.get(0),
        )?;
        if !known {
            tx.execute_batch(&format!(
                "ALTER TABLE aws_codepipeline_executions ADD COLUMN {column} TEXT NOT NULL DEFAULT {default}"
            ))?;
        }
    }
    for (kind, table, execution, columns) in NOTED {
        tx.execute_batch(&format!(
            "DROP TRIGGER IF EXISTS {table}_started; DROP TRIGGER IF EXISTS {table}_changed;"
        ))?;
        if !wanted {
            continue;
        }
        let values = columns
            .split(',')
            .map(|column| format!("new.{column}"))
            .collect::<Vec<_>>()
            .join(",");
        let note = |status: &str, only: &str| {
            format!(
                "INSERT INTO aws_codepipeline_events(execution,pipeline,version,trigger_type,trigger_detail,id,kind,status,at_ms,{columns}) SELECT x.id,x.pipeline,x.version,x.trigger_type,x.trigger_detail,lower(hex(randomblob(16))),'{kind}',{status},CAST(unixepoch('subsec')*1000 AS INTEGER),{values} FROM aws_codepipeline_executions x WHERE x.seq=new.{execution}{only};"
            )
        };
        // An action can end in the statement that stores it. SQLite states no
        // order for two triggers, so one of them notes both changes.
        tx.execute_batch(&format!(
            "CREATE TRIGGER {table}_started AFTER INSERT ON {table} BEGIN {} {} END;
             CREATE TRIGGER {table}_changed AFTER UPDATE OF status ON {table} WHEN new.status<>old.status BEGIN {} END;",
            note("'InProgress'", ""),
            note("new.status", " AND new.status<>'InProgress'"),
            note("new.status", ""),
        ))?;
    }
    if !wanted {
        tx.execute("DELETE FROM aws_codepipeline_events", [])?;
    }
    tx.commit()
}

/// The oldest noted events in their order, and whether there can be more.
pub fn noted(db: &Connection) -> Result<(Vec<Event>, bool)> {
    let mut statement = db.prepare(
        "SELECT seq,id,kind,status,stage,action,detail,start_ms,at_ms,execution,pipeline,version,trigger_type,trigger_detail FROM aws_codepipeline_events ORDER BY seq LIMIT ?",
    )?;
    let mut rows = statement.query([BATCH as i64])?;
    let mut events = Vec::new();
    while let Some(row) = rows.next()? {
        events.push(event(row)?);
    }
    let more = events.len() == BATCH;
    Ok((events, more))
}

pub fn delivered(db: &Connection, event: &Event) -> Result<()> {
    db.execute(
        "DELETE FROM aws_codepipeline_events WHERE seq=?",
        params![event.seq],
    )?;
    Ok(())
}

fn event(row: &rusqlite::Row<'_>) -> Result<Event> {
    let string = |place: usize| row.get::<_, String>(place);
    let (kind, status) = (string(2)?, string(3)?);
    let pipeline = string(10)?;
    let parts: Vec<_> = pipeline.splitn(6, ':').collect();
    let [_, _, _, region, _, name] = parts[..] else {
        return Err(broken("an event names no pipeline"));
    };
    let state = event_state(&status);
    let mut out = json!({
        "pipeline": name,
        "execution-id": string(9)?,
        "state": state,
        "version": row.get::<_, i64>(11)?,
        "pipeline-execution-attempt": 1,
    });
    if let Some(start) = row.get::<_, Option<i64>>(7)? {
        out["start-time"] = milliseconds(start).into();
    }
    let mut category = String::new();
    match kind.as_str() {
        "Pipeline" => {
            out["execution-trigger"] =
                json!({"trigger-type": string(12)?, "trigger-detail": string(13)?});
        }
        "Action" => {
            let stored = detail(&string(6)?)?;
            let (input, output) = (&stored["input"], &stored["output"]);
            category = text(&input["actionTypeId"], "category").into();
            out["action"] = string(5)?.into();
            out["region"] = input["region"].clone();
            out["type"] = input["actionTypeId"].clone();
            out["input-artifacts"] = artifacts(input, "inputArtifacts");
            if status != "InProgress" {
                out["output-artifacts"] = artifacts(output, "outputArtifacts");
                let result = result(&output["executionResult"]);
                if !result.is_empty() {
                    out["execution-result"] = result.into();
                }
            }
        }
        _ => {}
    }
    let stage = string(4)?;
    if !stage.is_empty() {
        out["stage"] = stage.into();
    }
    Ok(Event {
        seq: row.get(0)?,
        id: string(1)?,
        region: region.into(),
        at: row.get(8)?,
        detail_type: format!("CodePipeline {kind} Execution State Change"),
        state,
        category,
        detail: out,
        pipeline,
    })
}

/// A time that always has its three digits after the second.
fn milliseconds(millis: i64) -> String {
    let second = time(millis - millis.rem_euclid(1000));
    format!(
        "{}.{:03}Z",
        second.trim_end_matches('Z'),
        millis.rem_euclid(1000)
    )
}

/// The artifacts of the API as those of an event.
fn artifacts(stored: &Value, member: &str) -> Value {
    list(stored, member)
        .iter()
        .map(|artifact| {
            let place = &artifact["s3location"];
            let place = match place.as_object() {
                Some(members) if !members.is_empty() => {
                    json!({"bucket": place["bucket"], "key": place["key"]})
                }
                _ => json!({}),
            };
            json!({"name": artifact["name"], "s3location": place})
        })
        .collect()
}

fn result(stored: &Value) -> Map<String, Value> {
    let mut result = Map::new();
    for (name, member) in [
        ("external-execution-id", "externalExecutionId"),
        ("external-execution-url", "externalExecutionUrl"),
        ("external-execution-summary", "externalExecutionSummary"),
    ] {
        let value = text(stored, member);
        if !value.is_empty() {
            result.insert(name.into(), value.into());
        }
    }
    let failure = &stored["errorDetails"];
    if failure
        .as_object()
        .is_some_and(|members| !members.is_empty())
    {
        result.insert("error-code".into(), failure["code"].clone());
        result
            .entry("external-execution-summary")
            .or_insert_with(|| failure["message"].clone());
    }
    result
}
