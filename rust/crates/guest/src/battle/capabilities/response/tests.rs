use super::*;
use crate::battle::capabilities::{Binding, Lease, PATH, check_command};
use std::cell::Cell;

#[derive(Default)]
struct Memory {
    clock: Option<Clock>,
    joined: Cell<bool>,
    sealed: Cell<bool>,
    calls: Cell<usize>,
}
impl Backend for Memory {
    fn configured(&self) -> bool {
        false
    }
    fn clock_domain(&self) -> &str {
        "qualified"
    }
    fn monotonic(&self) -> Option<&Clock> {
        self.clock.as_ref()
    }
    fn resolve(&self, _: &Context, owner: &Deployment) -> Result<Receipt, Error> {
        if self.sealed.get() {
            return Err(Error(409, "Battle receipt not ready"));
        }
        Ok(Receipt {
            version: 1,
            clock_domain: "qualified".into(),
            handle: "mock".into(),
            binding: Binding {
                owner: owner.clone(),
                lease: Lease {
                    id: "fixture".into(),
                    incarnation: "generation".into(),
                },
                endpoints: Default::default(),
            },
            slots: Default::default(),
        })
    }
    async fn seal(&self, _: &Context, _: &Deployment) -> Result<(bool, bool), Error> {
        self.sealed.set(true);
        Ok((true, self.joined.get()))
    }
    fn dispatch(
        &self,
        handle: &str,
        slot: &str,
        action: &str,
        raw: &[u8],
    ) -> Result<Option<Snapshot>, Error> {
        check_command(
            action,
            raw,
            handle == "mock" && slot == "frontend",
            self.sealed.get(),
        )?;
        self.calls.set(self.calls.get() + 1);
        Ok(None)
    }
}

fn request(suffix: &str, body: impl Into<Vec<u8>>) -> Request<Vec<u8>> {
    Request::post(format!("{PATH}/{suffix}"))
        .header("X-Simulator-Access-Role", "operator")
        .body(body.into())
        .unwrap()
}

async fn post(backend: &Memory, suffix: &str, body: impl Into<Vec<u8>>) -> Response<Vec<u8>> {
    serve(backend, &Context::default(), true, request(suffix, body)).await
}

#[tokio::test]
async fn operator_and_query_before_lookup() {
    let state = Memory::default();
    for suffix in [
        "availability",
        "resolve",
        "clock",
        "seal",
        "mock/frontend/read",
        "mock/frontend/start",
    ] {
        let req = request(suffix, b"{}");
        let r = serve(&state, &Context::default(), false, req).await;
        assert_eq!(r.status(), 403);
        assert_eq!(r.headers()["cache-control"], "no-store");
        assert_eq!(r.headers()["x-content-type-options"], "nosniff");
        assert_eq!(r.headers()["content-type"], "text/plain; charset=utf-8");
        assert_eq!(r.body(), b"Operator authentication required\n");
        let q = post(&state, &format!("{suffix}?modified=1"), b"{").await;
        assert_eq!(q.status(), 400);
        assert_eq!(q.body(), b"Invalid Battle request\n");
    }
    assert_eq!(state.calls.get(), 0);
    assert!(!state.sealed.get());
    let r = post(&state, "%61vailability", br#"{"version":1}"#).await;
    assert_eq!(r.status(), 200);
    assert_eq!(r.headers()["content-type"], "application/json");
    assert_eq!(
        r.body(),
        b"{\"clockDomain\":\"qualified\",\"configured\":false,\"protocolVersion\":1}\n"
    );
    assert_eq!(
        post(&state, "unknown", b"{}").await.body(),
        b"404 page not found\n"
    );
}

#[tokio::test]
async fn receipt_and_repeated_seal_with_retained_reads() {
    let state = Memory::default();
    let owner = Deployment {
        event_id: "<&>\u{2028}\u{2029}e".into(),
        team_id: "t".into(),
        job_id: "j".into(),
        unit_hash: "a".repeat(64),
        deployed_at: 1,
        stack_id: "s".into(),
        instance_id: "i".into(),
    };
    let correlation = serde_json::json!({"version":1,"owner":owner,"key":owner.key()}).to_string();
    let receipt = post(&state, "resolve", correlation.clone()).await;
    assert_eq!(receipt.status(), 200);
    let raw = std::str::from_utf8(receipt.body()).unwrap();
    assert!(raw.starts_with(r#"{"version":1,"handle":"mock","clockDomain":"qualified","binding":{"owner":{"eventId":"\u003c\u0026\u003e\u2028\u2029e","#));
    assert!(raw.ends_with("\"slots\":{}}\n"));
    let seal = post(&state, "seal", correlation.clone()).await;
    assert_eq!(seal.body(), b"{\"joined\":false,\"sealed\":true}\n");
    assert_eq!(
        post(&state, "resolve", correlation.clone()).await.status(),
        409
    );
    let mut command = serde_json::json!({"version":1,"command":"read","binding":{"owner":"1".repeat(64),"deployment":"2".repeat(64),"lease":"3".repeat(64),"backendIncarnation":"4".repeat(64)},"service":"web","key":"a".repeat(32)});
    let read = post(&state, "mock/frontend/read", command.to_string()).await;
    assert_eq!(read.body(), b"null\n");
    command["command"] = serde_json::json!("start");
    command["deadline"] = serde_json::json!({"domain":"qualified","epochMs":1});
    let start = post(&state, "mock/frontend/start", command.to_string()).await;
    assert_eq!(start.status(), 409);
    assert_eq!(start.body(), b"Battle admission sealed\n");
    assert_eq!(state.calls.get(), 1);
    state.joined.set(true);
    assert_eq!(
        post(&state, "seal", correlation).await.body(),
        b"{\"joined\":true,\"sealed\":true}\n"
    );
}

#[tokio::test]
async fn signed_envelope_precedes_actor_check() {
    let state = Memory {
        clock: Some(crate::probeclock::new(&[1; 48][..]).unwrap()),
        ..Default::default()
    };
    let ctx = Context::default();
    let r = serve(&state, &ctx, false, request("clock", b"{}")).await;
    assert_eq!(r.body(), b"Clock nonce required\n");
    assert!(!r.headers().contains_key("cache-control"));
    let make = || {
        let mut req = request(
            "%63lock",
            serde_json::json!({"version":2,"nonce":"a".repeat(64)}).to_string(),
        );
        req.headers_mut()
            .insert("x-simulator-clock-nonce", "b".repeat(64).parse().unwrap());
        req
    };
    let r = serve(&state, &ctx, false, make()).await;
    let expected = state.monotonic().unwrap().signed_handler(make(), |_| {
        error(Error(403, "Operator authentication required"))
    });
    assert_eq!(r.status(), 403);
    assert_eq!(r.headers(), expected.headers());
    assert_eq!(r.body(), expected.body());
    let sample = serve(&state, &ctx, true, make()).await;
    assert_eq!(sample.status(), 200);
    assert_eq!(sample.headers()["x-simulator-clock-mac"].len(), 64);
    let sample: serde_json::Value = serde_json::from_slice(sample.body()).unwrap();
    assert_eq!(sample["version"], 2);
    assert_eq!(sample["nonce"], "a".repeat(64));
}
