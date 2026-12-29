use super::*;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::SeqCst};
use tokio::time::advance;

#[derive(Default)]
struct Fixture {
    issued: AtomicU64,
    refuse: AtomicBool,
}
impl Routes for Fixture {
    fn random(&self, bytes: &mut [u8; 32]) -> Result<()> {
        anyhow::ensure!(!self.refuse.load(SeqCst), "unavailable");
        bytes[..8].copy_from_slice(&self.issued.fetch_add(1, SeqCst).to_be_bytes());
        Ok(())
    }
    fn api(
        &self,
        ctx: &Context,
        instance: &str,
        r: &Request<Vec<u8>>,
    ) -> Option<Response<Vec<u8>>> {
        assert_eq!(instance, "i-local");
        assert!(!ctx.is_cancelled());
        (r.uri().path() == "/fixture").then(|| Response::new(b"local".to_vec()))
    }
    fn role(&self, _: &Context, path: &str) -> Result<Option<String>> {
        match path {
            "/fixture-role" => Ok(Some("local".into())),
            "/failed" => anyhow::bail!("fixture error detail"),
            _ => Ok(None),
        }
    }
    fn engine(&self, _: &Context, r: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        Some(Response::new(r.body().clone()))
    }
    fn shell(&self, _: &Context, _: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
        None
    }
}
fn service(ctx: &Context, secs: u64) -> Result<Service<Fixture>> {
    let owner = Owner {
        account: "000000000000".into(),
        region: "us-east-1".into(),
        instance: "i-local".into(),
        deployment: "stack".into(),
        profile_name: String::new(),
        profile_id: String::new(),
    };
    Service::new(
        ctx,
        Instant::now() + Duration::from_secs(secs),
        owner,
        Ipv4Addr::new(10, 99, 1, 4),
        2,
        Fixture::default(),
    )
}
type S = Service<Fixture>;
fn call(s: &S, method: &str, path: &str, token: &str) -> Response<Vec<u8>> {
    let r = Request::builder()
        .method(method)
        .uri(path)
        .header(TOKEN, token)
        .body(b"test".to_vec())
        .unwrap();
    s.handle(&Context::default(), &r, |_| unreachable!())
}
fn issue(s: &S, ttl: &str) -> String {
    let r = Request::put("/latest/api/token")
        .header(TTL, ttl)
        .body(vec![])
        .unwrap();
    let mut hops = None;
    let response = s.handle(&Context::default(), &r, |n| hops = Some(n));
    assert_eq!(hops, Some(2));
    assert_eq!(response.status(), 200);
    assert_eq!(
        response.headers()[TTL],
        ttl.parse::<u64>().unwrap().to_string()
    );
    assert_eq!(response.headers()["cache-control"], "no-store");
    let value = String::from_utf8(response.into_body()).unwrap();
    assert_eq!(value.len(), 64);
    assert!(value.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f')));
    value
}

#[tokio::test(start_paused = true)]
async fn local_identity_and_revocation() -> Result<()> {
    let ctx = Context::default();
    let s = service(&ctx, 60)?;
    let path = "/latest/meta-data/instance-id";
    assert_eq!(call(&s, "GET", path, "").status(), 401);
    let t = issue(&s, "300");
    for (p, value) in [
        ("instance-id", "i-local"),
        ("public-hostname", "i-local.simulator.invalid"),
        ("local-ipv4", "10.99.1.4"),
        ("placement/region", "us-east-1"),
        ("%69nstance-id?query=1", "i-local"),
    ] {
        let resp = call(&s, "GET", &format!("/latest/meta-data/{p}"), &t);
        assert_eq!(resp.status(), 200);
        assert_eq!(resp.body(), value.as_bytes());
        assert_eq!(resp.headers()["cache-control"], "no-store");
    }
    let other = service(&Context::default(), 60)?;
    assert_eq!(call(&other, "GET", path, &t).status(), 401);
    assert_eq!(
        call(&s, "GET", "/latest/meta-data/iam/security-credentials/", &t).status(),
        404
    );
    ctx.cancel();
    assert_eq!(call(&s, "GET", path, &t).status(), 503);
    assert!(s.lifetime().is_cancelled());
    assert!(!other.lifetime().is_cancelled());
    Ok(())
}

#[tokio::test(start_paused = true)]
async fn invalid_requests_and_entropy_failure_do_not_issue() -> Result<()> {
    let s = service(&Context::default(), 60)?;
    for (method, ttl, forwarded) in [
        ("GET", "10", ""),
        ("PUT", "", ""),
        ("PUT", "21601", ""),
        ("PUT", "0", ""),
        ("PUT", "-1", ""),
        ("PUT", "12x", ""),
        ("PUT", "1", "local"),
        ("PUT", "18446744073709551617", ""),
    ] {
        let r = Request::builder()
            .method(method)
            .uri("/latest/api/token")
            .header(TTL, ttl)
            .header("x-forwarded-for", forwarded)
            .body(vec![])?;
        let res = s.handle(&Context::default(), &r, |_| unreachable!());
        assert_eq!(res.status(), 400);
        assert_eq!(res.body(), b"invalid token request\n");
        assert_eq!(res.headers()["x-content-type-options"], "nosniff");
        assert_eq!(res.headers()["cache-control"], "no-store");
    }
    assert_eq!(s.routes.issued.load(SeqCst), 0);
    s.routes.refuse.store(true, SeqCst);
    let r = Request::put("/latest/api/token")
        .header(TTL, "10")
        .body(vec![])?;
    assert_eq!(
        s.handle(&Context::default(), &r, |_| unreachable!())
            .status(),
        500
    );
    assert_eq!(call(&s, "GET", "/", "").status(), 401);
    Ok(())
}

#[tokio::test(start_paused = true)]
async fn dispatch_order_is_preserved() -> Result<()> {
    let s = service(&Context::default(), 60)?;
    let api = call(&s, "POST", "/fixture", "");
    assert_eq!(api.body(), b"local");
    assert!(!api.headers().contains_key("cache-control"));
    for path in [
        "/_simulator/database",
        "/_simulator/cloudshell",
        "/fixture-role",
    ] {
        assert_eq!(call(&s, "PUT", path, "").status(), 401);
    }
    let t = issue(&s, "+001");
    let res = call(&s, "POST", "/_simulator/database", &t);
    assert_eq!(res.body(), b"test");
    assert_eq!(res.headers()["cache-control"], "no-store");
    assert_eq!(call(&s, "PUT", "/_simulator/cloudshell", &t).status(), 404);
    assert_eq!(call(&s, "POST", "/fixture-role", &t).status(), 405);
    assert_eq!(call(&s, "GET", "/fixture-role", &t).body(), b"local");
    let res = call(&s, "GET", "/failed", &t);
    assert_eq!(res.status(), 500);
    assert_eq!(res.body(), b"credentials unavailable\n");
    s.close();
    let res = call(&s, "POST", "/fixture", "");
    assert_eq!(res.status(), 503);
    assert!(!res.headers().contains_key("cache-control"));
    Ok(())
}

#[tokio::test(start_paused = true)]
async fn expiration_and_earlier_parent_win() -> Result<()> {
    let ctx = Context::until(Instant::now() + Duration::from_secs(4));
    assert!(service(&ctx, 86401).is_err());
    assert!(service(&ctx, 0).is_err());
    let s = service(&ctx, 60)?;
    let t = issue(&s, "1");
    let path = "/latest/meta-data/instance-id";
    advance(Duration::from_millis(999)).await;
    assert_eq!(call(&s, "GET", path, &t).status(), 200);
    advance(Duration::from_millis(1)).await;
    assert_eq!(call(&s, "GET", path, &t).status(), 401);
    let t = issue(&s, "21600");
    assert_eq!(
        s.tokens.lock().unwrap().expires.get(&t).copied(),
        ctx.deadline()
    );
    advance(Duration::from_secs(3)).await;
    assert_eq!(call(&s, "GET", path, &t).status(), 503);
    Ok(())
}

#[tokio::test(start_paused = true)]
async fn evicts_expired_then_oldest_active() -> Result<()> {
    let s = service(&Context::default(), 60)?;
    let path = "/latest/meta-data/instance-id";
    let first = issue(&s, "60");
    let expired = issue(&s, "1");
    for _ in 2..4096 {
        issue(&s, "60");
    }
    advance(Duration::from_secs(1)).await;
    let last = issue(&s, "60");
    assert_eq!(call(&s, "GET", path, &expired).status(), 401);
    assert_eq!(call(&s, "GET", path, &first).status(), 200);
    issue(&s, "60");
    assert_eq!(call(&s, "GET", path, &first).status(), 401);
    assert_eq!(call(&s, "GET", path, &last).status(), 200);
    let saved = s.tokens.lock().unwrap();
    assert_eq!((saved.issued.len(), saved.expires.len()), (4096, 4096));
    Ok(())
}
