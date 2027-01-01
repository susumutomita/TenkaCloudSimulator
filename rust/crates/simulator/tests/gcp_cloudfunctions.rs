#![cfg(all(
    feature = "gcp-cloudfunctions",
    feature = "python",
    not(target_family = "wasm")
))]
//! A deployed function: its calls, its events and what a new start keeps.
use http::{Request, header};
use serde_json::{Value, json};
use std::sync::atomic::{AtomicBool, Ordering};
use tenka_sim_python::package::pack;
use tenka_simulator::{NativeHost, Simulator, schema};

const FUNCTIONS: &str =
    "cloudfunctions/v2/projects/tenkacloud-local/locations/us-central1/functions";
const SERVED: &str = "cloudfunctions/us-central1-tenkacloud-local.cloudfunctions.net";
const MAIN: &[u8] = b"import os, functions_framework
def order(request):
    return f\"{request.method} {request.path} {request.args['n']} {os.environ['SHOP']}\", 201, {'ETag': 'e', 'X-Other': 'x'}
@functions_framework.cloud_event
def seen(event):
    raise ValueError(event['subject'] + ' ' + event.data['bucket'])
";

type Sim = Simulator<NativeHost>;

fn send(sim: &Sim, method: &str, path: &str, body: Vec<u8>) -> http::Response<Vec<u8>> {
    sim.handle(
        Request::builder()
            .method(method)
            .uri(format!("/_simulator/providers/gcp/{path}"))
            .header(header::HOST, "127.0.0.1:9000")
            .header(header::CONTENT_TYPE, "application/json")
            .body(body)
            .unwrap(),
    )
}

fn call(sim: &Sim, method: &str, path: &str, body: Value) -> (u16, Value) {
    let body = match body {
        Value::Null => vec![],
        body => body.to_string().into_bytes(),
    };
    let reply = send(sim, method, path, body);
    let value = serde_json::from_slice(reply.body()).unwrap_or_default();
    (reply.status().as_u16(), value)
}

fn upload(sim: &Sim, bucket: &str, name: &str, data: Vec<u8>) {
    let path = format!("upload/storage/v1/b/{bucket}/o?uploadType=media&name={name}");
    assert_eq!(send(sim, "POST", &path, data).status(), 200);
}

fn function(source: &str, entry: &str) -> Value {
    json!({
        "buildConfig": {"runtime": "python312", "entryPoint": entry,
            "source": {"storageSource": {"bucket": "sources", "object": source}}},
        "serviceConfig": {"environmentVariables": {"SHOP": "north"}},
    })
}

#[test]
#[allow(clippy::disallowed_methods)] // The worker needs a thread and real time.
fn a_function_answers_calls_and_events_and_survives_a_start() {
    let dir = tempfile::tempdir().unwrap();
    let start = || {
        let host = NativeHost::default();
        let db = schema::open(&dir.path().join("state.db"), &Default::default(), &host).unwrap();
        Simulator::development(host, "127.0.0.1:9000".parse().unwrap(), db).unwrap()
    };
    let sim = start();
    for name in ["sources", "inbox"] {
        let path = "storage/v1/b?project=tenkacloud-local";
        assert_eq!(call(&sim, "POST", path, json!({"name": name})).0, 200);
    }
    let needs: &[u8] = b"flask\nnumpy==2.0\n";
    for (name, files) in [
        ("good.zip", vec![("main.py", MAIN)]),
        (
            "numpy.zip",
            vec![("main.py", MAIN), ("requirements.txt", needs)],
        ),
    ] {
        upload(&sim, "sources", name, pack(files).unwrap());
    }
    let create =
        |id: &str, body: Value| call(&sim, "POST", &format!("{FUNCTIONS}?functionId={id}"), body);

    // What could never run is refused, and nothing of it stays.
    for (source, entry, why) in [
        ("numpy.zip", "order", "it cannot serve \"numpy==2.0\""),
        ("good.zip", "none", "main.py has no function none"),
    ] {
        let (code, refused) = create("shop", function(source, entry));
        let message = refused["error"]["message"].as_str().unwrap();
        assert!(code == 400 && message.contains(why), "{refused}");
    }
    assert_eq!(call(&sim, "GET", FUNCTIONS, Value::Null), (200, json!({})));

    let (code, made) = create("shop", function("good.zip", "order"));
    assert_eq!((code, &made["response"]["state"]), (200, &json!("ACTIVE")));
    let reply = send(&sim, "PUT", &format!("{SERVED}/shop/a%20b?n=5"), vec![]);
    let text = String::from_utf8_lossy(reply.body());
    assert_eq!((reply.status().as_u16(), &*text), (201, "PUT /a b 5 north"));
    assert_eq!(reply.headers()[header::ETAG], "e");
    assert!(!reply.headers().contains_key("x-other"));
    assert_eq!(
        send(&sim, "GET", &format!("{SERVED}/none"), vec![]).status(),
        404
    );

    let mut watcher = function("good.zip", "seen");
    watcher["eventTrigger"] = json!({"triggerRegion": "us",
        "eventType": "google.cloud.storage.object.v1.finalized",
        "eventFilters": [{"attribute": "bucket", "value": "inbox"}]});
    let (code, made) = create("seen", watcher);
    assert_eq!(code, 200, "{made}");
    let trigger = made["response"]["eventTrigger"]["trigger"]
        .as_str()
        .unwrap();
    let trigger = format!("eventarc/v1/{trigger}");
    upload(&sim, "inbox", "a.txt", b"a".to_vec());
    let closing = AtomicBool::new(false);
    let failed = std::thread::scope(|scope| {
        for worker in sim.google_workers() {
            if worker.name == "Eventarc" {
                scope.spawn(|| sim.run_google_worker(worker, &|| closing.load(Ordering::Relaxed)));
            }
        }
        let failed = (0..600).find_map(|_| {
            std::thread::sleep(std::time::Duration::from_millis(50));
            let now = call(&sim, "GET", &trigger, Value::Null).1;
            now.get("conditions").cloned()
        });
        closing.store(true, Ordering::Relaxed);
        failed.unwrap()
    });
    assert_eq!(
        failed["delivery"]["message"],
        "Event 1 was not delivered: the function answered with 500. ValueError: objects/a.txt inbox"
    );

    let before = call(&sim, "GET", FUNCTIONS, Value::Null);
    drop(sim);
    let sim = start();
    assert_eq!(call(&sim, "GET", FUNCTIONS, Value::Null), before);
    let path = format!("{FUNCTIONS}/seen");
    assert_eq!(call(&sim, "DELETE", &path, Value::Null).0, 200);
    assert_eq!(call(&sim, "GET", &path, Value::Null).0, 404);
    assert_eq!(call(&sim, "GET", &trigger, Value::Null).0, 404);
}
