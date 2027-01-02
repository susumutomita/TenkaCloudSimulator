#![cfg(all(feature = "gcp-batch", not(target_family = "wasm")))]
//! Exercise the registered provider with local state and no job worker.
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

fn seed(db: &rusqlite::Connection, count: i64) -> Value {
    let spec = json!({"taskGroups":[{"taskCount":count.to_string(),"taskSpec":{
        "runnables":[{"script":{"text":"#!/usr/bin/env python3\n# local fixture"}}]
    }}]});
    db.execute(
        "INSERT INTO gcp_batch_jobs(project, location, id, uid, priority, state, spec, events, created, updated)
         VALUES(?,'us-central1','sample','uid-a',0,'QUEUED',?,'[]','2026-01-01T00:00:00.000000Z','2026-01-01T00:00:00.000000Z')",
        [tenka_sim_gcp::PROJECT.get(), &spec.to_string()],
    ).unwrap();
    let seq = db.last_insert_rowid();
    for index in 0..count {
        db.execute(
            "INSERT INTO gcp_batch_tasks(job, task, state, events) VALUES(?,?,'PENDING','[]')",
            [seq, index],
        )
        .unwrap();
    }
    spec
}

#[test]
fn batch_reads_a_saved_job_at_the_provider_path() {
    let host = NativeHost::default();
    let db = schema::memory(&schema::Options::default(), &host).unwrap();
    let spec = seed(&db, 1);
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
    let caps = sim.handle(
        Request::get("/_simulator/v1/capabilities")
            .header(header::HOST, "127.0.0.1:9000")
            .body(Vec::new())
            .unwrap(),
    );
    let caps: Value = serde_json::from_slice(caps.body()).unwrap();
    assert_eq!(
        caps["gcpBatch"]["methods"],
        json!([
            "projects.locations.jobs.cancel",
            "projects.locations.jobs.delete",
            "projects.locations.jobs.get",
            "projects.locations.jobs.list",
            "projects.locations.jobs.taskGroups.tasks.get",
            "projects.locations.jobs.taskGroups.tasks.list",
            "projects.locations.operations.get",
        ])
    );
    let name = format!(
        "projects/{}/locations/us-central1/jobs",
        tenka_sim_gcp::PROJECT.get()
    );
    let get = |suffix: &str| {
        let reply = sim.handle(
            Request::get(format!("/_simulator/providers/gcp/batch/v1/{name}{suffix}"))
                .header(header::HOST, "127.0.0.1:9000")
                .body(vec![])
                .unwrap(),
        );
        assert_eq!(reply.status(), 200);
        serde_json::from_slice::<Value>(reply.body()).unwrap()
    };
    let job = get("/sample");
    assert_eq!(job["name"], format!("{name}/sample"));
    assert_eq!(
        job["taskGroups"][0]["taskSpec"],
        spec["taskGroups"][0]["taskSpec"]
    );
    assert_eq!(
        job["status"]["taskGroups"]["group0"]["counts"]["PENDING"],
        "1"
    );
    assert!(job["status"].get("runDuration").is_none());
    assert_eq!(get(""), json!({"jobs":[job]}));
}

#[test]
fn saved_tasks_and_operations_survive_reopen() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("state.db");
    let open = || schema::open(&path, &Default::default(), &NativeHost::default()).unwrap();
    let parent = format!(
        "projects/{}/locations/us-central1",
        tenka_sim_gcp::PROJECT.get()
    );
    let jobs = format!("{parent}/jobs");
    let job = format!("{jobs}/sample");
    let cancel = format!("{job}:cancel");
    let tasks = format!("{job}/taskGroups/group0/tasks");
    // Each request opens a new simulator on the same local SQLite file.
    let call = |method: &str, resource: &str, body: &str, code: u16, permission: &str| {
        let sim = Simulator::development(
            NativeHost::default(),
            "127.0.0.1:9000".parse().unwrap(),
            open(),
        )
        .unwrap();
        let response = sim.handle(
            Request::builder()
                .method(method)
                .uri(format!("/_simulator/providers/gcp/batch/v1/{resource}"))
                .header(header::HOST, "127.0.0.1:9000")
                .header(header::CONTENT_TYPE, "application/json")
                .body(body.as_bytes().to_vec())
                .unwrap(),
        );
        assert_eq!(
            response.status(),
            code,
            "{method} {resource} {:?}",
            String::from_utf8_lossy(response.body())
        );
        assert_eq!(response.headers()["x-simulator-gcp-permission"], permission);
        serde_json::from_slice::<Value>(response.body()).unwrap()
    };
    let get = |name: &str, permission: &str| call("GET", name, "", 200, permission);
    // Empty state has no implicit parent or operation.
    assert_eq!(get(&jobs, "batch.jobs.list"), json!({"jobs":[]}));
    call("GET", &tasks, "", 404, "batch.tasks.list");
    call(
        "GET",
        &format!("{parent}/operations/absent"),
        "",
        404,
        "batch.operations.get",
    );
    call("POST", &cancel, "{}", 404, "");
    call("DELETE", &job, "", 404, "batch.jobs.delete");

    // The parent comes from a synthetic SQLite fixture. No job is submitted to a worker.
    seed(&open(), 2);
    let first = get(&format!("{tasks}?pageSize=1"), "batch.tasks.list");
    let token = first["nextPageToken"].as_str().unwrap();
    let second = get(
        &format!("{tasks}?pageSize=1&pageToken={token}"),
        "batch.tasks.list",
    );
    assert!(second.get("nextPageToken").is_none());
    assert_eq!(
        second["tasks"][0],
        get(&format!("{tasks}/1"), "batch.tasks.get")
    );
    assert_eq!(
        first["tasks"][0]["status"],
        json!({"state":"PENDING","statusEvents":[]})
    );
    call("GET", &format!("{tasks}/2"), "", 404, "batch.tasks.get");
    call("POST", &cancel, r#"{"requestId":"sample"}"#, 400, "");
    assert_eq!(get(&job, "batch.jobs.get")["status"]["state"], "QUEUED");
    let cancelled = call("POST", &cancel, "{}", 200, "");
    assert_eq!(cancelled["done"], true);
    assert_eq!(cancelled["metadata"]["target"], job);
    assert_eq!(cancelled["metadata"]["verb"], "cancel");
    assert_eq!(
        cancelled["response"]["@type"],
        "type.googleapis.com/google.cloud.batch.v1.CancelJobResponse"
    );
    let status = get(&job, "batch.jobs.get")["status"].clone();
    assert_eq!(status["state"], "CANCELLED");
    assert_eq!(
        status["taskGroups"]["group0"]["counts"],
        json!({"UNEXECUTED":"2"})
    );
    assert_eq!(status["statusEvents"].as_array().unwrap().len(), 2);
    for t in get(&tasks, "batch.tasks.list")["tasks"].as_array().unwrap() {
        assert_eq!(t["status"]["state"], "UNEXECUTED");
        assert_eq!(t["status"]["statusEvents"][0]["taskState"], "UNEXECUTED");
    }
    let repeated = call("POST", &cancel, "", 400, "");
    assert_eq!(repeated["error"]["status"], "FAILED_PRECONDITION");
    let deleted = call("DELETE", &job, "", 200, "batch.jobs.delete");
    assert_eq!(deleted["metadata"]["verb"], "delete");
    assert_eq!(
        deleted["response"]["@type"],
        "type.googleapis.com/google.protobuf.Empty"
    );
    assert_eq!(get(&jobs, "batch.jobs.list"), json!({"jobs":[]}));
    call("GET", &job, "", 404, "batch.jobs.get");
    call("GET", &tasks, "", 404, "batch.tasks.list");
    for op in [cancelled, deleted] {
        assert_eq!(
            get(op["name"].as_str().unwrap(), "batch.operations.get"),
            op
        );
    }
    let db = open();
    assert_eq!(
        db.query_row("SELECT count(*) FROM gcp_batch_tasks", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        0
    );
    assert_eq!(
        db.query_row("SELECT count(*) FROM gcp_batch_operations", [], |r| r
            .get::<_, i64>(0))
            .unwrap(),
        2
    );
}
