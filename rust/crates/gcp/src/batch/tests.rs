use super::*;
use crate::front::Fault;
use rusqlite::Connection;

// Deliberately omit spec: inventory helpers must work without job instructions.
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

// The HTTP reader needs only a clock. Any attempt to start work fails this test.
struct Clock;
impl tenka_sim_core::Host for Clock {
    fn unix_millis(&self) -> i64 {
        1_767_225_605_000
    }
    fn elapsed(&self) -> std::time::Duration {
        unreachable!()
    }
    fn random(&self, _: &mut [u8]) -> std::result::Result<(), String> {
        unreachable!()
    }
    fn sleep(&self, _: std::time::Duration) -> tenka_sim_core::Task {
        unreachable!()
    }
    fn spawn(&self, _: tenka_sim_core::Task) {
        unreachable!()
    }
    fn log(&self, _: &str) {
        unreachable!()
    }
}

#[test]
fn read_saved_job_through_batch_http() -> Result<()> {
    let mut db = Connection::open_in_memory()?;
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
    let parent = parent("us-central1");
    let base = format!("/batch/v1/{parent}/jobs");
    let name = format!("{parent}/jobs/a");
    let spec = json!({
        "priority":"8",
        "taskGroups":[{"taskCount":"1","parallelism":"1","schedulingPolicy":"IN_ORDER",
            "taskSpec":{"maxRetryCount":2,"maxRunDuration":"10s",
                "runnables":[{"script":{"text":"#!/usr/bin/env python3\n# synthetic metadata"},"timeout":"5s"}]}}]
    });
    let started = "2026-01-01T00:00:00.250000Z";
    let finished = "2026-01-01T00:00:01.500000Z";
    let events =
        json!([{"type":"STATUS_CHANGED","description":"Job completed.","eventTime":finished}]);
    let mut unsupported = spec.clone();
    unsupported["taskGroups"][0]["taskSpec"]["environment"] = json!({"variables":{"COLOR":"blue"}});
    for (seq, id, state, document, end, history) in [
        (1, "a", "SUCCEEDED", &spec, finished, events.clone()),
        (2, "b", "RUNNING", &spec, "", json!([])),
        (3, "c", "QUEUED", &unsupported, "", json!([])),
    ] {
        db.execute("INSERT INTO gcp_batch_jobs(seq,project,location,id,uid,priority,state,spec,events,created,updated,started,ended)
            VALUES(?,?,'us-central1',?,?,8,?,?,?,?,?,?,?)",
            params![seq,PROJECT.get(),id,format!("uid-{id}"),state,document.to_string(),history.to_string(),started,finished,started,end])?;
        db.execute(
            "INSERT INTO gcp_batch_tasks(job,task,state,events) VALUES(?,0,?,'[]')",
            params![seq, if seq == 3 { "PENDING" } else { state }],
        )?;
    }
    db.execute_batch("PRAGMA query_only=ON")?;
    let mut get = |uri: &str, expected: u16, permission: &str| {
        assert!(owns(uri));
        let request = http::Request::get(uri).body(Vec::new()).unwrap();
        let reply = handle(&mut db, &Clock, crate::OWNER.get(), &request);
        assert_eq!(reply.status(), expected, "{uri}");
        assert_eq!(
            reply.headers()["content-type"],
            "application/json; charset=utf-8"
        );
        assert_eq!(reply.headers()["x-simulator-gcp-permission"], permission);
        serde_json::from_slice::<Value>(reply.body()).unwrap()
    };
    let mut expected = spec.clone();
    expected["taskGroups"][0]["name"] = json!(format!("{name}/taskGroups/group0"));
    expected["name"] = json!(name);
    expected["uid"] = json!("uid-a");
    expected["createTime"] = json!(started);
    expected["updateTime"] = json!(finished);
    expected["status"] = json!({"state":"SUCCEEDED","statusEvents":events,
        "runDuration":"1.25s","taskGroups":{"group0":{"counts":{"SUCCEEDED":"1"}}}});
    assert_eq!(get(&format!("{base}/a"), 200, "batch.jobs.get"), expected);
    let first = get(
        &format!("{base}?orderBy=name&pageSize=1"),
        200,
        "batch.jobs.list",
    );
    assert_eq!(first["jobs"], json!([expected]));
    let token = first["nextPageToken"].as_str().unwrap();
    let next = get(
        &format!("{base}?orderBy=name&pageSize=1&pageToken={token}"),
        200,
        "batch.jobs.list",
    );
    assert_eq!(next["jobs"][0]["status"]["runDuration"], "4.75s");
    assert!(next["jobs"][0]["status"].get("statusEvents").is_none());
    get(&format!("{base}/absent"), 404, "batch.jobs.get");
    get(
        &base.replace("us-central1", "unknown"),
        404,
        "batch.jobs.list",
    );
    get(&format!("{base}/c"), 501, "batch.jobs.get");
    get(&format!("{base}?orderBy=name"), 501, "batch.jobs.list");
    assert_eq!(
        get(
            &base.replace("us-central1", "us-east1"),
            200,
            "batch.jobs.list"
        ),
        json!({"jobs":[]})
    );
    assert!(!owns("/batch/storage/v1"));
    // This saved RUNNING state is a fixture only. No worker can settle it.
    for request in [
        http::Request::post(format!("{base}/b:cancel")),
        http::Request::delete(format!("{base}/b")),
    ] {
        let reply = handle(
            &mut db,
            &Clock,
            crate::OWNER.get(),
            &request.body(Vec::new()).unwrap(),
        );
        assert_eq!(reply.status(), 501);
    }
    let create = http::Request::post(base).body(Vec::new()).unwrap();
    assert_eq!(
        handle(&mut db, &Clock, crate::OWNER.get(), &create).status(),
        501
    );
    Ok(())
}

#[test]
fn batch_get_body_and_alt_match_the_go_reader() -> Result<()> {
    let mut db = Connection::open_in_memory()?;
    db.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
    db.execute_batch("PRAGMA query_only=ON")?;
    let base = format!("/batch/v1/{}/jobs", parent("us-central1"));
    for (suffix, permission, accepted) in [
        ("", "batch.jobs.list", 200),
        ("/absent", "batch.jobs.get", 404),
    ] {
        let mut get = |query: &str, body: Vec<u8>, status: u16, error: Option<&str>| {
            let request = http::Request::get(format!("{base}{suffix}{query}"))
                .body(body)
                .unwrap();
            let reply = handle(&mut db, &Clock, crate::OWNER.get(), &request);
            assert_eq!(reply.status(), status, "{suffix}{query}");
            assert_eq!(reply.headers()["x-simulator-gcp-permission"], permission);
            if let Some(message) = error {
                let value: Value = serde_json::from_slice(reply.body()).unwrap();
                assert_eq!(
                    value,
                    json!({"error":{"code":400,"status":"INVALID_ARGUMENT","message":message}})
                );
            }
        };
        get(
            "?alt=json&prettyPrint=false",
            " \t\n\u{3000}".as_bytes().to_vec(),
            accepted,
            None,
        );
        get("", vec![b' '; 64 << 10], accepted, None);
        get(
            "",
            vec![b' '; (64 << 10) + 1],
            400,
            Some("The request body is larger than 64 KiB or could not be read."),
        );
        get(
            "",
            b" {} ".to_vec(),
            400,
            Some("The request body must be empty."),
        );
        get(
            "?alt=json%3Benum-encoding%3Dint",
            vec![],
            400,
            Some(r#"Query parameter "alt" is not supported by this method of the simulator."#),
        );
        get(
            "?%24alt=json",
            b"{}".to_vec(),
            400,
            Some(r#"Query parameter "$alt" is not supported by this method of the simulator."#),
        );
        get(
            "?alt=json&alt=json",
            vec![],
            400,
            Some("Query parameter alt must appear once."),
        );
    }
    Ok(())
}
