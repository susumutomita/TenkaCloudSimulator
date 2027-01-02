#![cfg(all(feature = "gcp-batch", not(target_family = "wasm")))]
//! Exercise the registered provider with local state and no job worker.
use http::{Request, header};
use serde_json::{Value, json};
use tenka_simulator::{NativeHost, Simulator, schema};

#[test]
fn batch_reads_a_saved_job_at_the_provider_path() {
    let host = NativeHost::default();
    let db = schema::memory(&schema::Options::default(), &host).unwrap();
    let spec = json!({"taskGroups":[{"taskCount":"1","taskSpec":{
        "runnables":[{"script":{"text":"#!/usr/bin/env python3\n# local fixture"}}]
    }}]});
    db.execute(
        "INSERT INTO gcp_batch_jobs(project, location, id, uid, priority, state, spec, events, created, updated)
         VALUES(?,'us-central1','sample','uid-a',0,'QUEUED',?,'[]','2026-01-01T00:00:00.000000Z','2026-01-01T00:00:00.000000Z')",
        [tenka_sim_gcp::PROJECT.get(), &spec.to_string()],
    ).unwrap();
    db.execute("INSERT INTO gcp_batch_tasks(job, task, state, events) VALUES(last_insert_rowid(),0,'PENDING','[]')",[]).unwrap();
    let sim = Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap();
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
