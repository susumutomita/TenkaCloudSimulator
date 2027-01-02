//! StartSession, ResumeSession and TerminateSession for a client that signs
//! its requests, such as the AWS CLI with session-manager-plugin.
//! https://docs.aws.amazon.com/systems-manager/latest/APIReference/API_StartSession.html
use super::{Caller, Error, Result, Sessions, Ticket};
use crate::{
    sdk::Verified,
    shared::{Principal, header},
    ssm::{channel::opening, documents::strict},
};
use http::{Request, Response};
use serde_json::{Value, json};
use std::sync::Arc;
use tenka_sim_guest::{battle::instance::sessions::Provider, qga::Context};
use tenka_sim_rules::{
    parameters::{self as rules, Failure},
    sdk,
};

const JSON: &str = "application/x-amz-json-1.1";
const BODY: usize = 16 << 10;

#[derive(Debug, PartialEq, Eq)]
enum Ask {
    Start { target: String, document: String },
    Resume(String),
    Terminate(String),
}

/// Exactly the fields of the operation, each at most once and a text.
fn fields<const N: usize>(body: &[u8], names: [&str; N]) -> Option<[String; N]> {
    let Value::Object(mut given) = strict::parse(body).ok()? else {
        return None;
    };
    let mut values = [const { String::new() }; N];
    for (value, name) in values.iter_mut().zip(names) {
        match given.remove(name) {
            Some(Value::String(text)) => *value = text,
            Some(_) => return None,
            None => {}
        }
    }
    given.is_empty().then_some(values)
}

fn ask(operation: &str, body: &[u8]) -> rules::Result<Ask> {
    let bounded =
        || Failure::invalid("Expected bounded unique string fields for this session operation.");
    if body.len() > BODY {
        return Err(bounded());
    }
    if operation == "AmazonSSM.StartSession" {
        let [target, document] = fields(body, ["Target", "DocumentName"]).ok_or_else(bounded)?;
        if target.is_empty() || target.len() > 64 {
            return Err(Failure::invalid("A target instance is required."));
        }
        return Ok(Ask::Start { target, document });
    }
    let [id] = fields(body, ["SessionId"]).ok_or_else(bounded)?;
    if id.is_empty() || id.len() > 96 {
        return Err(Failure::invalid("A bounded SessionId is required."));
    }
    match operation {
        "AmazonSSM.ResumeSession" => Ok(Ask::Resume(id)),
        _ => Ok(Ask::Terminate(id)),
    }
}

/// The region of the signature, and what the client wants.
fn read(request: &Request<Vec<u8>>) -> rules::Result<(&str, Ask)> {
    let once = |name| request.headers().get_all(name).iter().count() == 1;
    if request.method() != "POST"
        || request.uri().path() != "/"
        || request.uri().query().is_some_and(|q| !q.is_empty())
        || !once("content-type")
        || !once("x-amz-target")
        || header(request, "content-type") != JSON
    {
        return Err(Failure::invalid(
            "Use the native regional SSM root POST endpoint.",
        ));
    }
    let proven = request
        .extensions()
        .get::<Verified>()
        .map(Verified::service);
    let signature = sdk::parse(header(request, "authorization"))
        .filter(|s| s.service == sdk::Service::Ssm && proven == Some(s.service))
        .ok_or_else(|| Failure::denied("Signed SSM scope required."))?;
    let region = header(request, "x-simulator-region");
    if !region.is_empty() && region != signature.region {
        return Err(Failure::invalid("Region header and signed scope disagree."));
    }
    let ask = ask(header(request, "x-amz-target"), request.body())?;
    Ok((signature.region, ask))
}

impl<P: Provider> Sessions<P> {
    /// Answers one of the three operations. `tls` says how the client reached
    /// this simulator, for the address of its data channel.
    pub async fn native(
        self: &Arc<Self>,
        ctx: &Context,
        principal: Principal<'_>,
        request: &Request<Vec<u8>>,
        tls: bool,
    ) -> Response<Vec<u8>> {
        match self.operate(ctx, principal, request, tls).await {
            Ok(body) => Response::builder()
                .header("content-type", JSON)
                .body(format!("{body}\n").into_bytes())
                .expect("fixed headers"),
            Err(e) => {
                if let Error::Internal(e) = &e {
                    self.host.log(&format!("A session did not work: {e:#}"));
                }
                crate::ssm::error(e.failure())
            }
        }
    }

    async fn operate(
        self: &Arc<Self>,
        ctx: &Context,
        principal: Principal<'_>,
        request: &Request<Vec<u8>>,
        tls: bool,
    ) -> Result<Value> {
        let session = {
            let db = self.db.lock().map_err(|_| super::unusable())?;
            crate::ssm::caller(&db, &*self.host, principal, request)
                .map_err(Error::Refused)?
                .clone()
        };
        let caller = Caller {
            session,
            bound: None,
        };
        let (region, ask) = read(request).map_err(Error::Refused)?;
        // The host that the client used, so that it also works in a machine.
        let host = header(request, "host");
        let opened = |t: Ticket| {
            json!({
                "SessionId": t.session,
                "StreamUrl": opening::url(host, tls, &t.session),
                "TokenValue": t.token
            })
        };
        match ask {
            Ask::Start { target, document } => self
                .start(ctx, &caller, region, &target, &document)
                .await
                .map(opened),
            Ask::Resume(id) => self.resume(&caller, region, &id).await.map(opened),
            Ask::Terminate(id) => {
                self.terminate(ctx, &caller, region, &id).await?;
                Ok(json!({"SessionId": id}))
            }
        }
    }
}

#[test]
fn the_fields_of_an_operation_are_exact() {
    let start = |body: &str| ask("AmazonSSM.StartSession", body.as_bytes());
    assert_eq!(
        start(r#"{"Target":"i-1","DocumentName":"D"}"#).unwrap(),
        Ask::Start {
            target: "i-1".into(),
            document: "D".into()
        }
    );
    for refused in [
        "{}",
        r#"{"Target":""}"#,
        r#"{"Target":1}"#,
        r#"{"Target":"i-1","target":"i-1"}"#,
        r#"{"Target":"i-1","Target":"i-1"}"#,
        r#"{"Target":"i-1","Parameters":{}}"#,
        r#"{"Target":"i-1"}{}"#,
        r#"["i-1"]"#,
    ] {
        assert!(start(refused).is_err(), "{refused}");
    }
    let id = r#"{"SessionId":"s"}"#.as_bytes();
    assert_eq!(
        ask("AmazonSSM.ResumeSession", id).unwrap(),
        Ask::Resume("s".into())
    );
    assert_eq!(
        ask("AmazonSSM.TerminateSession", id).unwrap(),
        Ask::Terminate("s".into())
    );
    assert!(ask("AmazonSSM.ResumeSession", b"{}").is_err());
}
