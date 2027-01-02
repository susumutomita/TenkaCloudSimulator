// This participant can inspect status but cannot start an environment.
use super::*;
use std::sync::Arc;
use tenka_sim_aws::cloudshell::{
    CloudShell, Error, Identity, Launching, Machines, Policy, Result, Role, Visit,
};
use tenka_sim_guest::qga::Context;

struct Fixture;
impl Identity for Fixture {
    fn arn(&self) -> &str {
        "simulated:participant"
    }
    fn user_id(&self) -> &str {
        "participant"
    }
    fn role(&self) -> &str {
        "local"
    }
    fn snapshot(&self, _: &Context) -> Result<Policy> {
        Ok(Box::new(|action, _, user| {
            user == "participant" && action == "cloudshell:GetEnvironmentStatus"
        }))
    }
    fn issue(&self, _: &Context, _: &Context, _: &Context) -> Result<String> {
        unreachable!()
    }
}
impl Machines for Fixture {
    fn launch<'a>(&'a self, _: &'a Context, _: &'a str, _: Role) -> Launching<'a> {
        unreachable!()
    }
}

#[tokio::test]
async fn authenticated_visit_and_revocation_bind_control_and_opening() {
    let ctx = Context::default();
    let alive = Arc::new(Context::default());
    let shell = Arc::new(CloudShell::new(ctx.clone(), Arc::new(Fixture)));
    let visit = Visit::bind(&ctx, Arc::new(Fixture), "us-east-1", alive.clone()).unwrap();
    let call = |method: &str, who: Option<&Visit>| {
        let mut req = Request::builder()
            .method(method)
            .uri(ROOT)
            .body(vec![])
            .unwrap();
        handle(&ctx, &shell, who, &mut req, |_, _| unreachable!()).unwrap()
    };
    assert_eq!(call("GET", None).status(), 403);
    assert_eq!(call("GET", Some(&visit)).status(), 200);
    assert_eq!(call("DELETE", Some(&visit)).status(), 403);
    let denied = call("POST", Some(&visit));
    assert_eq!(denied.status(), 403);
    assert!(String::from_utf8_lossy(denied.body()).contains("cloudshell:CreateEnvironment"));

    let mut req = Request::get(CHANNEL)
        .header("origin", "http://localhost")
        .header("connection", "Upgrade")
        .header("upgrade", "websocket")
        .header("sec-websocket-key", "dGhlIHNhbXBsZSBub25jZQ==")
        .header("sec-websocket-version", "13")
        .body(vec![])
        .unwrap();
    let mut pending = None;
    let response = handle(&ctx, &shell, Some(&visit), &mut req, |_, opening| {
        pending = Some(opening);
        Response::builder().status(101).body(vec![]).unwrap()
    })
    .unwrap();
    assert_eq!(response.status(), 101);
    alive.cancel();
    assert_eq!(call("GET", Some(&visit)).status(), 403);
    assert!(matches!(
        pending.unwrap().attach(&ctx, "", 24, 80).await,
        Err(Error::Visit)
    ));
}
