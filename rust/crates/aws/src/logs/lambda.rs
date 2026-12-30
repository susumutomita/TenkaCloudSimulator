//! Automatic Lambda logging to a local Logs store. The caller supplies
//! the simulator incarnation and only delivers runs that actually began.
use super::{Error, Result, input::InputEvent, store};
use rusqlite::{Connection, Transaction};
use serde_json::Value;
use std::time::Duration;
use tenka_sim_core::{
    Host,
    policy::{Decision, Identities},
};
use tenka_sim_rules::logs::{lambda as rules, store::plan};
use time::{OffsetDateTime, macros::format_description};

pub struct Destination {
    region: String,
    pub group: String,
    pub stream: String,
    pub request_id: String,
}

fn utc(ms: i64) -> std::result::Result<OffsetDateTime, String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000).map_err(|e| e.to_string())
}

impl Destination {
    pub fn new(
        host: &dyn Host,
        process: &str,
        region: &str,
        name: &str,
        revision: &str,
        group: &str,
    ) -> std::result::Result<Self, String> {
        let day = utc(host.unix_millis())?
            .format(format_description!("[year]/[month]/[day]"))
            .map_err(|e| e.to_string())?;
        let digest =
            crate::sdk::digest_text(format!("{process}\0{region}\0{name}\0{revision}").as_bytes());
        let (group, stream) = rules::destination(name, group, &day, &digest[..32]);
        let mut bytes = [0; 16];
        host.random(&mut bytes)?;
        bytes[6] = (bytes[6] & 15) | 64;
        bytes[8] = (bytes[8] & 63) | 128;
        let h = format!("{:032x}", u128::from_be_bytes(bytes));
        let request_id = format!(
            "{}-{}-{}-{}-{}",
            &h[..8],
            &h[8..12],
            &h[12..16],
            &h[16..20],
            &h[20..]
        );
        Ok(Self {
            region: region.into(),
            group,
            stream,
            request_id,
        })
    }
}

pub fn config(value: &Value) -> std::result::Result<String, String> {
    let fields = value
        .as_object()
        .ok_or("LoggingConfig requires a valid LogGroup, and the LogFormat Text")?;
    Ok(rules::config(fields.iter().map(|(k, v)| (k.as_str(), v.as_str())))?.into())
}

pub enum Outcome<'a> {
    Success,
    CallerLeft,
    Deadline,
    Stopped,
    FunctionError(&'a [u8]),
}

pub struct Run<'a> {
    pub started_ms: i64,
    pub ended_ms: i64,
    pub elapsed: Duration,
    pub logs: &'a [u8],
    pub log_tail: &'a [u8],
    pub outcome: Outcome<'a>,
}

fn events(id: &str, run: Run<'_>) -> std::result::Result<Vec<InputEvent>, String> {
    let output = if run.logs.is_empty() {
        run.log_tail
    } else {
        run.logs
    };
    let (time, raised);
    let status = match run.outcome {
        Outcome::Success => rules::Status::Success,
        Outcome::CallerLeft => rules::Status::CallerLeft,
        Outcome::Deadline => {
            time = utc(run.ended_ms)?
                .format(format_description!(
                    "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z"
                ))
                .map_err(|e| e.to_string())?;
            rules::Status::Deadline(&time)
        }
        Outcome::Stopped => rules::Status::Stopped,
        Outcome::FunctionError(data) => {
            raised = serde_json::from_slice::<Value>(&tenka_sim_core::policy::normalize_json(data))
                .unwrap_or_default();
            let field = |key: &str| {
                raised
                    .as_object()
                    .and_then(|o| o.iter().find(|(k, _)| k.eq_ignore_ascii_case(key)))
                    .and_then(|(_, v)| v.as_str())
                    .unwrap_or_default()
            };
            rules::Status::FunctionError(field("ErrorType"), field("ErrorMessage"))
        }
    };
    Ok(rules::lines(id, output, run.elapsed, status)
        .into_iter()
        .enumerate()
        .map(|(i, message)| InputEvent {
            timestamp: if i == 0 {
                run.started_ms
            } else {
                run.ended_ms.max(run.started_ms)
            },
            message,
        })
        .collect())
}

/// Called after invocation, independently of caller credentials and response.
/// The runner should report a delivery failure without changing its result.
pub fn deliver(
    db: &mut Connection,
    host: &dyn Host,
    role_arn: &str,
    dest: &Destination,
    run: Run<'_>,
) -> std::result::Result<(), String> {
    let Some(role) = rules::execution_role(role_arn) else {
        return Ok(());
    };
    let events = events(&dest.request_id, run)?;
    put(db, host, role, dest, &events).map_err(|e| e.1)
}

fn put(
    db: &mut Connection,
    host: &dyn Host,
    role: &str,
    dest: &Destination,
    events: &[InputEvent],
) -> Result<()> {
    let started = host.elapsed();
    let tx = db.transaction()?;
    let snapshot = Identities::snapshot_in(&tx, role).map_err(|_| Error::internal())?;
    let allowed = |action: &str, arn: &str| snapshot.decision(action, arn) == Decision::Allowed;
    let Destination {
        region,
        group,
        stream,
        ..
    } = dest;
    let sql = "SELECT (SELECT count(*) FROM aws_logs_groups),
        EXISTS(SELECT 1 FROM aws_logs_groups WHERE region=?1 AND name=?2),
        EXISTS(SELECT 1 FROM aws_logs_streams WHERE region=?1 AND group_name=?2 AND name=?3)";
    let (groups, has_group, mut has_stream): (i64, bool, bool) =
        tx.query_row(sql, (region, group, stream), |r| {
            Ok((r.get(0)?, r.get(1)?, r.get(2)?))
        })?;
    let arn = format!("arn:aws:logs:{region}:000000000000:log-group:{group}");
    let target = format!("{arn}:log-stream:{stream}");
    if !has_group {
        if !allowed("logs:CreateLogGroup", &arn) {
            return Ok(());
        }
        if groups >= rules::GROUPS {
            return Err(Error(
                "LimitExceededException",
                format!(
                    "functions create log groups only below {} in the simulator",
                    rules::GROUPS
                ),
            ));
        }
        store::create_group(&tx, host, region, group)?;
    }
    if !has_stream && allowed("logs:CreateLogStream", &target) {
        let sql = "DELETE FROM aws_logs_streams WHERE (region,group_name,name) IN
            (SELECT region,group_name,name FROM aws_logs_function_streams ORDER BY id DESC LIMIT -1 OFFSET ?)";
        tx.execute(sql, [rules::STREAMS - 1])?;
        store::create(&tx, host, region, group, Some(stream))?;
        let sql = "INSERT INTO aws_logs_function_streams(region,group_name,name) VALUES(?,?,?)";
        store::exactly_one(tx.execute(sql, (region, group, stream))?)?;
        has_stream = true;
    }
    if has_stream && allowed("logs:PutLogEvents", &target) {
        ingest(&tx, host.unix_millis(), dest, events)?;
    }
    // Delivery gets its own budget after the invocation has finished. A
    // slow database operation must not commit once this budget is gone.
    if host.elapsed().saturating_sub(started) >= Duration::from_secs(5) {
        return Err(Error(
            "ServiceUnavailableException",
            "context deadline exceeded".into(),
        ));
    }
    tx.commit()?;
    Ok(())
}

fn ingest(tx: &Transaction<'_>, now: i64, dest: &Destination, events: &[InputEvent]) -> Result<()> {
    let plan =
        plan(events, |e| e.timestamp, |e| e.message.as_str(), now, None).map_err(Error::invalid)?;
    let sql = "DELETE FROM aws_logs_events WHERE id IN (SELECT id FROM (SELECT id,
        row_number() OVER newest AS events, sum(length(CAST(message AS BLOB))) OVER newest AS bytes
        FROM aws_logs_function_events JOIN aws_logs_events USING(id) WINDOW newest AS (ORDER BY id DESC))
        WHERE events>? OR bytes>?)";
    tx.execute(
        sql,
        (
            rules::EVENTS - events.len() as i64,
            rules::BYTES - plan.bytes,
        ),
    )?;
    store::append(
        tx,
        now,
        &dest.region,
        &dest.group,
        &dest.stream,
        events,
        &plan,
    )?;
    tx.execute("INSERT INTO aws_logs_function_events(id) SELECT id FROM aws_logs_events ORDER BY id DESC LIMIT ?",[plan.accepted.len() as i64])?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use tenka_sim_core::Task;
    const EXECUTOR: &str = "arn:aws:iam::000000000000:role/executor";
    const NOW: i64 = 1_700_000_000_123;
    struct Fixture;
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            NOW
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, b: &mut [u8]) -> std::result::Result<(), String> {
            b.fill(1);
            Ok(())
        }
        fn log(&self, _: &str) {}
        fn sleep(&self, _: Duration) -> Task {
            panic!("unexpected sleep")
        }
        fn spawn(&self, _: Task) {
            panic!("unexpected task")
        }
    }
    fn dest(group: &str) -> Destination {
        Destination::new(&Fixture, "inc", "us-east-1", "tide", "r1", group).unwrap()
    }
    fn run() -> Run<'static> {
        Run {
            started_ms: NOW,
            ended_ms: NOW - 1,
            elapsed: Duration::from_millis(5),
            logs: b"",
            log_tail: b"first\nsecond",
            outcome: Outcome::Success,
        }
    }
    fn allow(db: &Connection, action: &str) {
        let doc = json!({"Version":"2012-10-17","Statement":{"Effect":"Allow","Action":action,"Resource":"arn:aws:logs:us-east-1:000000000000:*"}});
        db.execute(
            "INSERT OR REPLACE INTO identity_policies VALUES('executor',?)",
            [doc.to_string()],
        )
        .unwrap();
    }
    fn count(db: &Connection, sql: &str) -> i64 {
        db.query_row(sql, [], |r| r.get(0)).unwrap()
    }

    #[test]
    fn context_and_error_rows() {
        let d = dest("");
        assert_eq!(d.request_id, "01010101-0101-4101-8101-010101010101");
        assert_eq!(d.group, "/aws/lambda/tide");
        assert_eq!(
            d.stream,
            "2023/11/14/[$LATEST]a7063b987c5a3be78af1b93522f49082"
        );
        assert_eq!(dest(&d.group).stream, d.stream);
        assert_eq!(
            dest("shared").stream,
            "2023/11/14/tide[$LATEST][a7063b987c5a3be78af1b93522f49082]"
        );
        assert_eq!(
            config(&json!({"LogGroup":"shared","LogFormat":"Text"})).unwrap(),
            "shared"
        );
        for bad in [
            json!(null),
            json!({"LogGroup":"aws/x"}),
            json!({"LogFormat":"JSON"}),
        ] {
            assert!(config(&bad).is_err());
        }
        let lines = events(
            "id",
            Run {
                outcome: Outcome::Deadline,
                ..run()
            },
        )
        .unwrap();
        assert!(lines.iter().all(|e| e.timestamp == NOW));
        assert_eq!(
            lines[3].message,
            "2023-11-14T22:13:20.122Z id Task timed out after 0.01 seconds"
        );
        let lines = events(
            "id",
            Run {
                outcome: Outcome::FunctionError(
                    br#"{"errorType":"KeyError","errorMessage":"buoy"}"#,
                ),
                ..run()
            },
        )
        .unwrap();
        assert_eq!(lines[3].message, "[ERROR] KeyError: buoy");
    }

    #[test]
    fn separate_permissions_and_repeated_delivery() {
        let mut db = crate::schema::test_db().unwrap();
        let d = dest("");
        allow(&db, "logs:*");
        for role in ["arn:aws:iam::000000000000:role/simulator-admin", "executor"] {
            deliver(&mut db, &Fixture, role, &d, run()).unwrap();
        }
        allow(&db, "logs:CreateLogStream");
        deliver(&mut db, &Fixture, EXECUTOR, &d, run()).unwrap();
        assert_eq!(count(&db, "SELECT count(*) FROM aws_logs_groups"), 0);
        for action in ["logs:CreateLogGroup", "logs:CreateLogStream"] {
            allow(&db, action);
            deliver(&mut db, &Fixture, EXECUTOR, &d, run()).unwrap();
        }
        assert_eq!(
            count(&db, "SELECT count(*) FROM aws_logs_function_streams"),
            1
        );
        assert_eq!(count(&db, "SELECT count(*) FROM aws_logs_events"), 0);
        allow(&db, "logs:PutLogEvents");
        for _ in 0..2 {
            deliver(&mut db, &Fixture, EXECUTOR, &d, run()).unwrap();
        }
        assert_eq!(
            count(&db, "SELECT count(*) FROM aws_logs_function_events"),
            10
        );
        assert_eq!(
            count(
                &db,
                "SELECT count(*) FROM aws_logs_events WHERE message='second'"
            ),
            2
        );
    }

    #[test]
    fn function_budget_preserves_team_entries_and_rolls_back_on_fault() {
        let mut db = crate::schema::test_db().unwrap();
        allow(&db, "logs:*");
        let d = dest("shared");
        db.execute_batch("INSERT INTO aws_logs_groups VALUES('us-east-1','shared','g',1);
            INSERT INTO aws_logs_streams VALUES('us-east-1','shared','team','t',1);
            INSERT INTO aws_logs_events VALUES(NULL,'us-east-1','shared','team',1,1,'team');
            WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<200)
            INSERT INTO aws_logs_streams SELECT 'us-east-1','shared',i,'g'||i,1 FROM n;
            INSERT INTO aws_logs_function_streams(region,group_name,name)
            SELECT region,group_name,name FROM aws_logs_streams WHERE name!='team' ORDER BY rowid;
            WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000)
            INSERT INTO aws_logs_events SELECT NULL,'us-east-1','shared','200',1,1,'auto' FROM n;
            INSERT INTO aws_logs_function_events SELECT id FROM aws_logs_events WHERE message='auto';
            CREATE TRIGGER skip BEFORE INSERT ON aws_logs_events WHEN NEW.message='second'
            BEGIN SELECT RAISE(IGNORE);END").unwrap();
        assert!(deliver(&mut db, &Fixture, EXECUTOR, &d, run()).is_err());
        assert_eq!(
            count(
                &db,
                "SELECT count(*) FROM aws_logs_events WHERE message='auto'"
            ),
            20000
        );
        assert_eq!(
            count(&db, "SELECT count(*) FROM aws_logs_streams WHERE name='1'"),
            1
        );
        db.execute_batch("DROP TRIGGER skip").unwrap();
        deliver(&mut db, &Fixture, EXECUTOR, &d, run()).unwrap();
        assert_eq!(
            count(&db, "SELECT count(*) FROM aws_logs_streams WHERE name='1'"),
            0
        );
        assert_eq!(count(&db, "SELECT count(*) FROM aws_logs_streams"), 201);
        assert_eq!(
            count(
                &db,
                "SELECT count(*) FROM aws_logs_events WHERE message='auto'"
            ),
            19995
        );
        assert_eq!(
            count(
                &db,
                "SELECT count(*) FROM aws_logs_events WHERE message='team'"
            ),
            1
        );
    }

    #[test]
    fn group_ceiling_only_limits_new_groups() {
        let mut db = crate::schema::test_db().unwrap();
        allow(&db, "logs:*");
        db.execute_batch(
            "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50)
            INSERT INTO aws_logs_groups SELECT 'us-east-1','group'||i,'g'||i,1 FROM n",
        )
        .unwrap();
        assert!(deliver(&mut db, &Fixture, EXECUTOR, &dest("group51"), run()).is_err());
        deliver(&mut db, &Fixture, EXECUTOR, &dest("group50"), run()).unwrap();
        assert_eq!(count(&db, "SELECT count(*) FROM aws_logs_groups"), 50);
        assert_eq!(count(&db, "SELECT count(*) FROM aws_logs_events"), 5);
    }
}
