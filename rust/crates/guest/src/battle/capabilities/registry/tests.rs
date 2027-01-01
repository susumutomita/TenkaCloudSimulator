use super::*;
use crate::probe::{
    operation,
    scope::{self, Service},
    wire,
};
use std::sync::atomic::{AtomicBool, Ordering::SeqCst};

struct Vm {
    launch: Launch,
    ready: AtomicBool,
    joined: AtomicBool,
    waited: AtomicBool,
}
impl Source for Vm {
    fn launch(&self) -> anyhow::Result<Launch> {
        Ok(self.launch.clone())
    }
    fn ready(&self) -> bool {
        self.ready.load(SeqCst)
    }
    async fn seal(&self, ctx: &Context) -> bool {
        assert!(ctx.deadline().is_some());
        self.ready.swap(false, SeqCst)
    }
    async fn wait_cleanup(&self, _: &Context) -> bool {
        self.waited.store(true, SeqCst);
        self.joined.load(SeqCst)
    }
}
struct Idle;
impl operation::Backend for Idle {
    fn now(&self) -> wire::Time {
        unreachable!()
    }
    fn admission(&self) -> crate::probe::Result<()> {
        Ok(())
    }
    fn dispatch(&self, _: Context, _: operation::Worker) {
        unreachable!()
    }
}
fn vm() -> Arc<Vm> {
    let binding = scope::fixture().binding();
    let services = vec![
        Service {
            name: "frontend".into(),
            port: 80,
            path: "/".into(),
        },
        Service {
            name: "api".into(),
            port: 8080,
            path: "/healthz".into(),
        },
    ];
    let scope = operation::Registry::new(vec![80, 8080], Arc::new(Idle))
        .bind(binding, &services)
        .unwrap();
    Arc::new(Vm {
        launch: Launch {
            stack: "stack".into(),
            instance: "instance".into(),
            lease: "lease".into(),
            scope,
            binding,
            services,
            nic: ProbeNic {
                local_ip: [10, 1, 0, 1].into(),
                peer_ip: [10, 1, 0, 2].into(),
                local_mac: [2, 0, 0, 0, 0, 1],
                peer_mac: [2, 0, 0, 0, 0, 2],
                service_ports: vec![80, 8080],
            },
        },
        ready: true.into(),
        joined: false.into(),
        waited: false.into(),
    })
}
fn owner() -> Deployment {
    Deployment {
        event_id: "event".into(),
        team_id: "team".into(),
        job_id: "job".into(),
        stack_id: "stack".into(),
        instance_id: "instance".into(),
        unit_hash: "a".repeat(64),
        deployed_at: 1,
    }
}
fn registry() -> Registry<Vm> {
    Registry::new(
        "http://127.0.0.1:4566",
        CommandClock {
            domain: "qualified".into(),
            valid_from_ms: 1,
            valid_until_ms: 5000,
        },
        None,
        || 123,
        || Ok([7; 32]),
    )
    .unwrap()
}

#[tokio::test]
async fn generation_and_seal_are_retained() {
    let ctx = Context::default();
    let o = owner();
    let src = vm();
    let r = registry();
    assert!(r.resolve(&ctx, &o).is_err());
    r.register_provider(src.clone()).unwrap();
    r.register_provider(src.clone()).unwrap();
    assert!(r.register_provider(vm()).is_err());
    let receipt = r.resolve(&ctx, &o).unwrap();
    assert_eq!(receipt, r.resolve(&ctx, &o).unwrap());
    assert_eq!(receipt.handle.len(), 64);
    assert_eq!(
        receipt.slots["frontend"].binding.target.local_mac,
        "02:00:00:00:00:01"
    );
    assert!(receipt.binding.endpoints["api"].ends_with(&format!("/{}/api", receipt.handle)));
    let mut changed = o.clone();
    changed.job_id.push('x');
    assert!(r.resolve(&ctx, &changed).is_err());
    assert_eq!(r.seal(&ctx, &o).await.unwrap(), (true, false));
    assert!(r.resolve(&ctx, &o).is_err());
    src.waited.store(false, SeqCst);
    assert_eq!(r.seal(&ctx, &o).await.unwrap(), (false, false));
    assert!(src.waited.load(SeqCst));
    let key = "a".repeat(32);
    let read = serde_json::json!({"version":1,"command":"read","key":key,"service":"api","binding":receipt.slots["api"].wire_binding});
    assert!(
        r.dispatch(
            &receipt.handle,
            "api",
            "read",
            &serde_json::to_vec(&read).unwrap()
        )
        .unwrap()
        .is_none()
    );
    assert_eq!(
        r.dispatch(&receipt.handle, "api", "start", b"{}")
            .unwrap_err()
            .0,
        400
    );
    assert_eq!(
        r.dispatch("absent", "api", "start", b"{}").unwrap_err().0,
        409
    );
    let mut start = read;
    start["command"] = "start".into();
    start["deadline"] = serde_json::json!({"domain":"qualified","epochMs":124});
    assert_eq!(
        r.dispatch(
            &receipt.handle,
            "api",
            "start",
            &serde_json::to_vec(&start).unwrap()
        )
        .unwrap_err()
        .0,
        409
    );
}

#[tokio::test]
async fn completed_stack_is_required_for_resolution_but_not_cleanup() {
    let ctx = Context::default();
    let o = owner();
    let src = vm();
    let r = registry().with_driver(|_, _| false);
    r.register_provider(src.clone()).unwrap();
    assert_eq!(
        r.resolve(&ctx, &o).unwrap_err().1,
        "Battle canonical deployment is not ready"
    );
    src.joined.store(true, SeqCst);
    assert_eq!(r.seal(&ctx, &o).await.unwrap(), (true, true));
}

// Go 0044818b, httptest.NewRecorder, empty registry, synthetic actors.
// Hash the status, content type, caching and sniffing headers, then hex body
// in the order below. No volatile headers or host paths are part of the digest.
#[tokio::test]
async fn empty_registry_matches_go_responses() {
    use crate::battle::capabilities::{PATH, response};
    use sha2::{Digest, Sha256};
    let r = registry();
    let ctx = Context::default();
    let mut bodies: Vec<String> = [
        "",
        "{}",
        "[]",
        "null",
        "{} {}",
        r#"{"version":1}"#,
        r#"{"version":2}"#,
        r#"{"version":1.0}"#,
        r#"{"Version":1}"#,
        r#"{"version":1,"version":1}"#,
        r#"{"version":1,"other":null}"#,
    ]
    .into_iter()
    .map(String::from)
    .collect();
    bodies.push(" ".repeat(8192) + "{}");
    let examples: Vec<serde_json::Value> = serde_json::from_str(include_str!(
        "../../../../../../../internal/server/testdata/battle-deployment-key-v1.json"
    ))
    .unwrap();
    for mut case in examples {
        case["version"] = 1.into();
        bodies.push(case.to_string())
    }
    let mut digest = Sha256::new();
    for operator in [true, false] {
        for method in ["POST", "GET"] {
            for suffix in [
                "clock",
                "availability",
                "%61vailability",
                "availability?x=1",
                "unknown",
                "resolve",
                "seal",
                "none/frontend/read",
                "none/api/start",
            ] {
                for body in &bodies {
                    let req = http::Request::builder()
                        .method(method)
                        .uri(format!("{PATH}/{suffix}"))
                        .body(body.as_bytes().to_owned())
                        .unwrap();
                    let w = response::handle(&r, &ctx, operator, req).await;
                    let h = |s: &str| {
                        w.headers()
                            .get(s)
                            .map(|v| v.to_str().unwrap())
                            .unwrap_or("")
                    };
                    digest.update(format!(
                        "{}|{}|{}|{}|{}\n",
                        w.status().as_u16(),
                        h("content-type"),
                        h("cache-control"),
                        h("x-content-type-options"),
                        w.body()
                            .iter()
                            .map(|b| format!("{b:02x}"))
                            .collect::<String>()
                    ));
                }
            }
        }
    }
    assert_eq!(
        format!("{:x}", digest.finalize()),
        "07721b2b3a7d69144babd3a89bbf4b6f46557ce3038a2b7ade3483d0867f169d"
    );
}

#[tokio::test]
async fn registered_provider_resolves_and_joins_through_handler() {
    use crate::battle::capabilities::{PATH, response};
    use serde_json::{Value, json};

    let ctx = Context::default();
    let owner = owner();
    let src = vm();
    let registry = registry();
    registry.register_provider(src.clone()).unwrap();
    let request = |action: &str| {
        http::Request::post(format!("{PATH}/{action}"))
            .body(
                serde_json::to_vec(&json!({
                    "version": 1, "key": owner.key(), "owner": owner
                }))
                .unwrap(),
            )
            .unwrap()
    };
    let resolved = response::handle(&registry, &ctx, true, request("resolve")).await;
    assert_eq!(resolved.status(), 200);
    let receipt: Value = serde_json::from_slice(resolved.body()).unwrap();
    assert_eq!(receipt["binding"]["owner"], json!(owner));
    assert!(!src.waited.load(SeqCst));

    src.joined.store(true, SeqCst);
    let stopped = response::handle(&registry, &ctx, true, request("seal")).await;
    assert_eq!(stopped.status(), 200);
    let result: Value = serde_json::from_slice(stopped.body()).unwrap();
    assert_eq!(result, json!({"sealed": true, "joined": true}));
    assert!(!src.ready());
    assert!(src.waited.load(SeqCst));
}
