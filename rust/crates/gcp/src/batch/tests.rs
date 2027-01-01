use super::*;
use crate::front::Fault;
use rusqlite::Connection;

// Deliberately omit spec: all read paths must work without job instructions.
fn fixture(tx: &Transaction<'_>) -> Result<()> {
    tx.execute_batch(
        "CREATE TABLE gcp_batch_jobs(
        seq INTEGER PRIMARY KEY, project TEXT, location TEXT, id TEXT, uid TEXT,
        created TEXT, updated TEXT, state TEXT, priority INTEGER);
        CREATE TABLE gcp_batch_tasks(
        job INTEGER REFERENCES gcp_batch_jobs(seq), task INTEGER, state TEXT,
        events TEXT, PRIMARY KEY(job,task));",
    )?;
    Ok(())
}

#[test]
fn regional_inventory() -> Result<()> {
    let mut db = Connection::open_in_memory()?;
    let tx = db.transaction()?;
    fixture(&tx)?;
    let list = |order, token| inventory(&tx, "us-central1", order, "1", token);
    assert_eq!(json!(list("", "")?), json!({"jobs":[]}));
    for (project, location, id) in [
        (PROJECT.get(), "us-central1", "a"),
        (PROJECT.get(), "us-central1", "b"),
        ("other", "us-central1", "c"),
        (PROJECT.get(), "us-east1", "d"),
    ] {
        tx.execute(
            "INSERT INTO gcp_batch_jobs
                VALUES(NULL,?,?,?,?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','QUEUED',0)",
            [project, location, id, id],
        )?;
    }
    let first = list("", "")?;
    assert_eq!(first.jobs[0].uid, "b");
    assert_eq!(list("name desc", "")?.jobs[0].uid, "b");
    assert_eq!(list("create_time", "")?.jobs[0].uid, "a");
    assert_eq!(inventory(&tx, "us-central1", "", "0", "")?.jobs.len(), 2);
    let token = first.next_page_token.unwrap();
    assert_eq!(
        URL_SAFE_NO_PAD.decode(&token).unwrap(),
        b"us-central1/seq</2"
    );
    let last = list("create_time desc", &token)?;
    assert_eq!(last.jobs[0].uid, "a");
    assert!(last.next_page_token.is_none());
    let named = list("name", "")?;
    assert_eq!(named.jobs[0].uid, "a");
    assert_eq!(
        list("name", named.next_page_token.as_deref().unwrap())?.jobs[0].uid,
        "b"
    );
    assert!(matches!(list("name", &token), Err(Fault::Refused(e)) if e.code == 400));
    assert!(
        matches!(inventory(&tx, "us-east1", "", "", &token), Err(Fault::Refused(e)) if e.code == 400)
    );
    assert!(
        matches!(inventory(&tx, "us-east1", "", "-1", ""), Err(Fault::Refused(e)) if e.code == 400)
    );
    assert_eq!(describe(&tx, "us-central1", "a")?.status.state, "QUEUED");
    assert!(matches!(describe(&tx, "us-central1", "c"), Err(Fault::Refused(e)) if e.code == 404));
    Ok(())
}

#[test]
fn recorded_operations() -> Result<()> {
    let mut db = Connection::open_in_memory()?;
    let tx = db.transaction()?;
    tx.execute_batch("CREATE TABLE gcp_batch_operations(
            project TEXT, location TEXT, id TEXT, target TEXT, verb TEXT, created TEXT, ended TEXT)")?;
    for (id, verb, end) in [
        ("one", "cancel", ""),
        ("two", "cancel", "2026-01-01T00:00:05Z"),
        ("three", "delete", "2026-01-01T00:00:06Z"),
    ] {
        tx.execute(
            "INSERT INTO gcp_batch_operations
                VALUES(?,'us-central1',?,'jobs/a',?,'2026-01-01T00:00:00Z',?)",
            [PROJECT.get(), id, verb, end],
        )?;
    }
    let pending = operation(&tx, "us-central1", "one")?;
    assert_eq!(pending["done"], false);
    assert!(pending.get("response").is_none());
    assert!(pending["metadata"].get("endTime").is_none());
    let done = operation(&tx, "us-central1", "two")?;
    assert_eq!(done["done"], true);
    assert_eq!(done["metadata"]["endTime"], "2026-01-01T00:00:05Z");
    assert_eq!(
        done["response"]["@type"],
        "type.googleapis.com/google.cloud.batch.v1.CancelJobResponse"
    );
    assert_eq!(
        operation(&tx, "us-central1", "three")?["response"]["@type"],
        "type.googleapis.com/google.protobuf.Empty"
    );
    assert!(matches!(operation(&tx, "us-east1", "one"), Err(Fault::Refused(e)) if e.code == 404));
    Ok(())
}

#[test]
fn saved_tasks_and_job_counts() -> Result<()> {
    let mut db = Connection::open_in_memory()?;
    let tx = db.transaction()?;
    fixture(&tx)?;
    let region = "us-central1";
    let group = "group0";
    for (seq, id) in [(1, "a"), (2, "b")] {
        tx.execute(
            "INSERT INTO gcp_batch_jobs VALUES(?,?,?,?,'sample',
             '2026-01-01T00:00:00Z','2026-01-01T00:00:05Z','FAILED',8)",
            params![seq, PROJECT.get(), region, id],
        )?;
    }
    let event = json!({
        "type":"STATUS_CHANGED","taskState":"FAILED","description":"Task failed.",
        "eventTime":"2026-01-01T00:00:05Z","taskExecution":{"exitCode":1}
    });
    for index in 0..11 {
        let (state, events) = match index {
            0 => ("SUCCEEDED", json!([])),
            1 => ("FAILED", json!([event])),
            _ => ("UNEXECUTED", json!([])),
        };
        tx.execute(
            "INSERT INTO gcp_batch_tasks VALUES(1,?,?,?)",
            params![index, state, events.to_string()],
        )?;
    }
    tx.execute("INSERT INTO gcp_batch_tasks VALUES(2,0,'FAILED','[]')", [])?;
    tx.execute_batch("PRAGMA query_only=ON")?;
    let summary = json!(describe(&tx, region, "a")?);
    assert_eq!(summary["priority"], "8");
    assert_eq!(
        summary["status"]["taskGroups"][group]["counts"],
        json!({"SUCCEEDED":"1","FAILED":"1","UNEXECUTED":"9"})
    );
    assert_eq!(
        json!(inventory(&tx, region, "name", "", "")?)["jobs"][0],
        summary
    );
    let one = task(&tx, region, "a", group, "1")?;
    assert_eq!(
        one["status"],
        json!({"state":"FAILED","statusEvents":[event]})
    );
    let first = tasks(&tx, region, "a", group, "10", "")?;
    assert_eq!(first["tasks"][1], one);
    assert_eq!(first["tasks"][0]["status"]["statusEvents"], json!([]));
    let token = first["nextPageToken"].as_str().unwrap();
    assert_eq!(
        URL_SAFE_NO_PAD.decode(token).unwrap(),
        b"us-central1/a/group0/9"
    );
    let last = tasks(&tx, region, "a", group, "10", token)?;
    assert_eq!(
        last,
        json!({"tasks":[{
            "name":format!("projects/{}/locations/us-central1/jobs/a/taskGroups/group0/tasks/10",PROJECT.get()),
            "status":{"state":"UNEXECUTED","statusEvents":[]}
        }]})
    );
    assert!(
        matches!(tasks(&tx,region,"b",group,"10",token), Err(Fault::Refused(e)) if e.code == 400)
    );
    for (job, group, id) in [
        ("a", "group1", "1"),
        ("a", group, "01"),
        ("a", group, "11"),
        ("other", group, "1"),
    ] {
        assert!(matches!(task(&tx,region,job,group,id), Err(Fault::Refused(e)) if e.code == 404));
    }
    Ok(())
}

#[test]
fn job_page_limits() -> Result<()> {
    let mut db = Connection::open_in_memory()?;
    let tx = db.transaction()?;
    fixture(&tx)?;
    for index in 0..51 {
        tx.execute(
            "INSERT INTO gcp_batch_jobs VALUES(NULL,?,'us-central1',?,?,
             '2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','QUEUED',0)",
            params![
                PROJECT.get(),
                format!("job-{index}"),
                format!("uid-{index}")
            ],
        )?;
    }
    tx.execute_batch("PRAGMA query_only=ON")?;
    let list = |size, token| inventory(&tx, "us-central1", "", size, token);
    assert_eq!(list("", "")?.jobs.len(), 25);
    let first = list("100", "")?;
    assert_eq!(first.jobs.len(), 50);
    assert!(json!(first.jobs[0]).get("priority").is_none());
    let last = list("100", first.next_page_token.as_deref().unwrap())?;
    assert_eq!(last.jobs.len(), 1);
    assert_eq!(last.jobs[0].uid, "uid-0");
    assert!(last.next_page_token.is_none());
    Ok(())
}
