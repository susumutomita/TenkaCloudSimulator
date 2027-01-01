#![cfg(all(feature = "gcp-eventarc", not(target_family = "wasm")))]
//! A trigger over new starts of the same state, and its worker.
use http::{Request, header};
use serde_json::{Value, json};
use std::sync::atomic::{AtomicBool, Ordering};
use tenka_simulator::{NativeHost, Simulator, schema};

const PARENT: &str = "eventarc/v1/projects/tenkacloud-local/locations/us";
const FINALIZED: &str = "google.cloud.storage.object.v1.finalized";

fn send(sim: &Simulator<NativeHost>, method: &str, path: &str, body: Value) -> (u16, Value) {
    let reply = sim.handle(
        Request::builder()
            .method(method)
            .uri(format!("/_simulator/{path}"))
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json")
            .body(if body.is_null() {
                vec![]
            } else {
                body.to_string().into_bytes()
            })
            .unwrap(),
    );
    let value = serde_json::from_slice(reply.body()).unwrap_or_default();
    (reply.status().as_u16(), value)
}

#[test]
#[allow(clippy::disallowed_methods)] // The worker needs a thread and real time.
fn a_trigger_keeps_its_events_over_a_start_and_reports_a_lost_one() {
    let dir = tempfile::tempdir().unwrap();
    let start = |change: &str| {
        let host = NativeHost::default();
        let db = schema::open(&dir.path().join("state.db"), &Default::default(), &host).unwrap();
        db.execute_batch(change).unwrap();
        Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap()
    };
    let google = |path: &str| format!("providers/gcp/{path}");
    let upload = google("upload/storage/v1/b/uploads/o?uploadType=media&name=a.json");
    let triggers = google(&format!("{PARENT}/triggers"));
    let trigger = |bucket: &str| {
        json!({
            "eventFilters": [{"attribute": "type", "value": FINALIZED}, {"attribute": "bucket", "value": bucket}],
            "destination": {"workflow": "projects/tenkacloud-local/locations/us-central1/workflows/greet"},
            "labels": {"team": "a"},
        })
    };

    let sim = start(
        "INSERT INTO gcp_workflows(project,location,id,description,labels,log_level,history_level,revision,created,updated)
         VALUES('tenkacloud-local','us-central1','greet','','null','','',1,'','');",
    );
    let about = &send(&sim, "GET", "v1/capabilities", Value::Null).1["gcpEventarc"];
    assert_eq!(about["methods"].as_array().unwrap().len(), 11);
    assert_eq!(about["eventTypes"][0], FINALIZED);
    let bucket = google("storage/v1/b?project=tenkacloud-local");
    assert_eq!(
        send(&sim, "POST", &bucket, json!({"name": "uploads"})).0,
        200
    );
    let create = format!("{triggers}?triggerId=made");
    let (code, refused) = send(&sim, "POST", &create, trigger("missing"));
    assert_eq!(
        (code, refused["error"]["message"].as_str()),
        (
            400,
            Some("The bucket \"missing\" does not exist in the project.")
        )
    );
    let (code, made) = send(&sim, "POST", &create, trigger("uploads"));
    assert_eq!(
        (code, &made["response"]["labels"]["team"]),
        (200, &json!("a"))
    );
    assert_eq!(send(&sim, "POST", &create, trigger("uploads")).0, 409);
    assert_eq!(send(&sim, "POST", &upload, json!(1)).0, 200);
    drop(sim);

    // An older version can have left SQL triggers that do something else.
    drop(start(
        "DROP TRIGGER gcp_eventarc_replaced;
         CREATE TRIGGER gcp_eventarc_replaced AFTER UPDATE ON gcp_storage_objects BEGIN SELECT 1; END;",
    ));
    let sim = start("UPDATE gcp_eventarc_deliveries SET at='2026-01-01T00:00:00.000Z';");
    let closing = AtomicBool::new(false);
    std::thread::scope(|scope| {
        for worker in sim.google_workers() {
            if worker.name == "Eventarc" {
                let (sim, closing) = (&sim, &closing);
                scope.spawn(move || {
                    sim.run_google_worker(worker, &|| closing.load(Ordering::Relaxed))
                });
            }
        }
        let name = format!("{triggers}/made");
        let lost = (0..200).find_map(|_| {
            std::thread::sleep(std::time::Duration::from_millis(50));
            let now = send(&sim, "GET", &name, Value::Null).1;
            now.get("conditions").cloned()
        });
        closing.store(true, Ordering::Relaxed);
        assert_eq!(
            lost.unwrap()["delivery"],
            json!({"code": "DEADLINE_EXCEEDED", "message": "Event 1 was not delivered: it is older than 24 hours."})
        );
    });
    assert_eq!(send(&sim, "POST", &upload, json!(2)).0, 200);
    drop(sim);
    let count = "SELECT COUNT(*) FROM gcp_eventarc_deliveries";
    let waiting = rusqlite::Connection::open(dir.path().join("state.db"))
        .and_then(|db| db.query_row(count, [], |r| r.get::<_, i64>(0)));
    assert_eq!(waiting, Ok(1), "the new start has its own SQL triggers");
    let sim = start("");
    let (code, done) = send(&sim, "DELETE", &format!("{triggers}/made"), Value::Null);
    assert_eq!((code, &done["metadata"]["verb"]), (200, &json!("delete")));
    assert_eq!(send(&sim, "GET", &triggers, Value::Null), (200, json!({})));
}
