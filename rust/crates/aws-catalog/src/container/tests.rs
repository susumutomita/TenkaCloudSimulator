use super::*;
use crate::store::{self, Row, read, testing::db, write};
use rusqlite::{Connection, Transaction};
use std::cell::Cell;

#[test]
fn image_and_command_are_exact_and_checked_in_order() {
    let args = ["python3", "-c", "", "arg"].map(str::to_owned);
    for name in [
        "python:3.12",
        "library/python:3.12.16-slim-bookworm",
        "docker.io/library/python:3.12-trixie",
        "public.ecr.aws/docker/library/python:3.12-alpine",
    ] {
        assert!(refusal(name, &args).is_empty());
    }
    for name in [
        "python",
        "python:3.12.15",
        "docker.io/python:3.12",
        "python:3.12-slim-alpine",
        "python:3.12\n",
    ] {
        assert_eq!(
            refusal(name, &[]),
            format!(
                "The simulator has no container runtime and cannot run the image {name}. It runs the official image python:3.12 with its own Python 3.12.16."
            )
        );
    }
    for path in ["python", "python3", "/usr/local/bin/python3.12"] {
        assert!(refusal("python:3.12", &[path.into(), "-c".into(), "".into()]).is_empty());
    }
    let reason = refusal("python:3.12", &args[..2]);
    assert!(reason.starts_with("The simulator cannot run the command"));
    for (path, flag) in [
        ("python3.12.16", "-c"),
        ("/usr/bin/python3", "-c"),
        ("python", "-m"),
    ] {
        assert_eq!(
            refusal("python:3.12", &[path.into(), flag.into(), "".into()]),
            reason
        );
    }
}

fn pair(name: &str, value: &str) -> Raw {
    Raw::Object(BTreeMap::from([
        ("name".into(), Raw::String(name.into())),
        ("value".into(), Raw::String(value.into())),
    ]))
}

#[test]
fn variables_are_validated_before_overwrite_and_measured_after() {
    let mut inputs = (1..=50)
        .map(|i| pair(&i.to_string(), ""))
        .collect::<Vec<_>>();
    assert_eq!(environment(&inputs).unwrap().len(), 50);
    inputs.push(pair("51", ""));
    assert_eq!(
        environment(&inputs).unwrap_err().message,
        "The simulator allows at most 50 environment variables of 7168 bytes together."
    );
    let value = "é".repeat(3583);
    assert!(environment(&[pair("ab", &value)]).is_ok());
    assert!(environment(&[pair("abc", &value)]).is_err());
    assert_eq!(
        environment(&[pair("abc", &value), pair("abc", "=")]).unwrap()["abc"],
        "="
    );
    for bad in [
        Raw::Null,
        pair("", "a"),
        pair("X=", "x"),
        pair("X", "\0"),
        pair("X\0", ""),
    ] {
        assert_eq!(
            environment(&[bad, pair("X", "")]).unwrap_err().message,
            "An environment variable needs a name without = and no NUL character."
        );
    }
}

#[test]
fn termination_priority_and_unicode_description() {
    for (cause, exit) in [
        (Termination::Exit(-1), 255),
        (Termination::Exit(258), 2),
        (Termination::MissingResult, 0),
    ] {
        let end = outcome(true, true, cause);
        assert_eq!(end.exit, Some(exit));
        assert!(end.began && !end.r#final);
        assert_eq!(end.status, "Essential container in task exited");
    }
    let end = outcome(true, true, Termination::NotStarted("denied".into()));
    assert_eq!(end.status, "Task failed to start");
    assert!(!end.began);
    assert_eq!(end.reason, "ResourceInitializationError: denied");
    let timeout = outcome(true, false, Termination::Deadline);
    assert_eq!(
        timeout.reason,
        "The program ran over the limit of the simulator, 30s."
    );
    assert!(timeout.r#final);
    let stopped = outcome(true, false, Termination::Exit(1));
    assert_eq!(stopped, outcome(false, false, Termination::Withdrawn));
    assert!(!stopped.r#final);
    assert!(outcome(false, false, Termination::Other).r#final);
    assert!(!outcome(false, true, Termination::Other).r#final);
    let end = End {
        reason: "　失敗".into(),
        note: "理由🙂 ".into(),
        ..End::default()
    };
    assert_eq!(end.describe(0), "");
    assert_eq!(end.describe(4), "失敗 理");
    assert_eq!(end.describe(99), "失敗 理由🙂");
}

enum Sink {
    Accept,
    Refuse,
    Fail,
}
impl Delivery for Sink {
    fn deliver(&self, tx: &Transaction<'_>, to: &Log) -> Result<(), DeliveryError> {
        tx.execute("INSERT INTO output VALUES(?)", [to.messages.join("|")])?;
        match self {
            Self::Accept => Ok(()),
            Self::Refuse => Err(DeliveryError::Refused("full".into())),
            Self::Fail => Err(DeliveryError::Internal(store::Error::Invalid("failed"))),
        }
    }
}
fn fixture() -> Connection {
    let db = db();
    db.execute_batch("CREATE TABLE output(message TEXT)")
        .unwrap();
    let tx = db.unchecked_transaction().unwrap();
    for seq in [3, 1, 2] {
        let row = Row {
            seq,
            region: "east".into(),
            kind: "job".into(),
            service: "batch".into(),
            id: seq.to_string(),
            arn: format!("arn:{seq}"),
            ..Row::default()
        };
        write::insert_row(&tx, &row).unwrap();
    }
    tx.commit().unwrap();
    db
}
fn output_count(db: &Connection) -> i64 {
    db.query_row("SELECT count(*) FROM output", [], |r| r.get(0))
        .unwrap()
}
#[test]
fn output_preserves_carriage_returns_and_invalid_runs() {
    let db = fixture();
    let tx = db.unchecked_transaction().unwrap();
    let mut end = End::default();
    let output = b"\n\n\xff\xfe\xef\xbf\xbd\xfe\r\n \n\n";
    keep_output(
        &Sink::Accept,
        &tx,
        Log::default(),
        output,
        output.len(),
        &mut end,
    )
    .unwrap();
    let saved: String = tx
        .query_row("SELECT message FROM output", [], |r| r.get(0))
        .unwrap();
    assert_eq!(saved, "���\r| ");
    assert_eq!(
        end.note,
        format!(
            "The log stream has at most the first {} bytes and 500 lines.",
            output.len()
        )
    );
    keep_output(&Sink::Accept, &tx, Log::default(), b"\n\n", 1, &mut end).unwrap();
    assert_eq!(output_count(&tx), 1);
    for n in [500, 501] {
        end.note.clear();
        keep_output(
            &Sink::Accept,
            &tx,
            Log::default(),
            &b"a\n".repeat(n),
            LOG_BYTES,
            &mut end,
        )
        .unwrap();
        let saved: String = tx
            .query_row(
                "SELECT message FROM output ORDER BY rowid DESC LIMIT 1",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(saved.split('|').count(), 500);
        assert_eq!(end.note.is_empty(), n == 500);
    }
}
#[test]
fn modeled_refusal_keeps_worker_progress_but_internal_failure_rolls_back() {
    let db = fixture();
    change_stored(&db, "batch", "arn:1", |tx, row| {
        assert!(log(&Sink::Accept, tx, &Log::default())?.is_empty());
        let mut end = End::default();
        keep_output(&Sink::Refuse, tx, Log::default(), b"x", 1, &mut end)?;
        assert_eq!(end.note, "The output was not stored: full");
        row.document.insert("note".into(), Raw::String(end.note));
        Ok(())
    })
    .unwrap();
    let saved = read::find_arn(&db, "batch", "arn:1").unwrap();
    assert_eq!(saved.generation, 2);
    assert_eq!(
        saved.document["note"],
        Raw::String("The output was not stored: full".into())
    );
    assert_eq!(output_count(&db), 1);
    let result = change_stored(&db, "batch", "arn:1", |tx, _| {
        log(&Sink::Fail, tx, &Log::default())?;
        Ok(())
    });
    assert!(matches!(
        result,
        Err(ChangeError::Store(store::Error::Invalid("failed")))
    ));
    assert_eq!(read::find_arn(&db, "batch", "arn:1").unwrap(), saved);
    assert_eq!(output_count(&db), 1);
}

#[test]
fn missing_cancelled_and_stale_changes_do_not_commit() {
    let db = fixture();
    assert!(matches!(
        change_stored(&db, "ecs", "arn:1", |_, _| panic!()),
        Err(ChangeError::Withdrawn)
    ));
    assert!(matches!(
        change_stored_while(&db, "batch", "arn:1", || false, |_, _| panic!()),
        Err(ChangeError::Cancelled)
    ));
    let active = Cell::new(true);
    let result = change_stored_while(
        &db,
        "batch",
        "arn:1",
        || active.get(),
        |tx, _| {
            log(&Sink::Accept, tx, &Log::default())?;
            active.set(false);
            Ok(())
        },
    );
    assert!(matches!(result, Err(ChangeError::Cancelled)));
    let result = change_stored(&db, "batch", "arn:1", |tx, row| {
        log(&Sink::Accept, tx, &Log::default())?;
        row.generation += 1;
        Ok(())
    });
    assert!(matches!(
        result,
        Err(ChangeError::Store(store::Error::Stale))
    ));
    assert_eq!(output_count(&db), 0);
    assert_eq!(read::find_arn(&db, "batch", "arn:1").unwrap().generation, 1);
}

#[test]
fn corrupt_middle_row_is_retained_and_does_not_block_later_jobs() {
    let db = fixture();
    db.execute(
        "UPDATE aws_catalog_resources SET document='bad' WHERE seq=2",
        [],
    )
    .unwrap();
    let mut warnings = Vec::new();
    let rows = readable_rows(&db, "service=? AND kind=?", ["batch", "job"], |w| {
        warnings.push(w.to_owned())
    })
    .unwrap();
    assert_eq!(rows.iter().map(|r| r.seq).collect::<Vec<_>>(), [1, 3]);
    assert_eq!(warnings.len(), 1);
    assert!(warnings[0].contains("catalog resource document is corrupt"));
    assert!(matches!(
        read::find_arn(&db, "batch", "arn:2"),
        Err(store::Error::Invalid(_))
    ));
    assert!(readable_rows(&db, "missing_column=1", [], |_| panic!()).is_err());
}
