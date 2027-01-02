//! What the forwarding of requests asks of the other parts. A start that does not
//! need a part leaves it out.
use crate::{
    Input, Reply,
    browser::site::Site,
    clock::Ctx,
    emulator::{Call, OBJECT_LIMIT},
    form::Form,
    grants::Grant,
    provision::{
        ImageFunction, Word,
        json::{Html, write_string},
        new_fault,
    },
    sign::{Signature, Signer},
};
use anyhow::{Context, Result};
use http::{HeaderValue, Method, StatusCode, header::CONTENT_TYPE};
use std::{
    collections::BTreeMap,
    sync::{Arc, OnceLock},
};
use tenka_sim_rules::aws::codebuild::RoleSession;

/// Sends a request with this content once more, or for the first time.
pub type Send<'a> = &'a dyn Fn(Vec<u8>) -> Result<Reply>;

/// The stacks of the emulator that Tenka completes.
pub trait Stacks: Sync + std::marker::Send {
    /// Returns the content to send for a CloudFormation request, and gets ready for
    /// what the stack will ask of Tenka. `form` is the one in `body`.
    fn prepare(
        &self,
        ctx: &Ctx,
        caller: &Signer,
        region: &str,
        form: &mut Form,
        body: Vec<u8>,
    ) -> Result<Vec<u8>>;

    /// Gives back the template that the owner of a stack wrote, if Tenka prepared
    /// the one in this answer to GetTemplate.
    fn restore(&self, ctx: &Ctx, region: &str, question: &Form, answer: &[u8]) -> Result<Vec<u8>>;

    /// Whether the request can change the code of a function that Tenka runs.
    fn changes_code(&self, request: &Input, service: &str) -> bool;

    /// Completes a change of such a function after the emulator answered.
    fn change_code(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        body: &[u8],
        answer: Reply,
        send: Send<'_>,
    ) -> Result<Reply>;
}

/// Changes of the code of functions that Tenka runs. Who implements `Stacks` passes its
/// two methods of these names on.
pub trait CodeChanges: Sync + std::marker::Send {
    fn changes_code(&self, request: &Input, service: &str) -> bool;
    fn change_code(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        body: &[u8],
        answer: Reply,
        send: Send<'_>,
    ) -> Result<Reply>;
}

/// A role that stands in for the caller of one change of a stack.
pub trait StandIn: std::marker::Send {
    fn signer(&self) -> &Signer;
    /// The change was sent. `refused` tells that nothing uses the role.
    fn sent(&self, refused: bool);
}

pub type StoodIn = Box<dyn StandIn>;

/// The conditions in the policies of roles that the emulator does not evaluate.
pub trait Conditions: Sync + std::marker::Send {
    /// The stand-in for a change of a stack, if one is needed, and its content.
    fn for_change(
        &self,
        ctx: &Ctx,
        region: &str,
        caller: &Grant,
        body: Vec<u8>,
    ) -> Result<(Option<StoodIn>, Vec<u8>)>;

    /// Whether a refused request of this session can be sent once more.
    fn repeatable(&self, request: &Input, signature: &Signature, caller: &Grant) -> bool;

    /// Sends it once more if Tenka knows that the policies allow it.
    fn repeat(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        caller: &Grant,
        body: &[u8],
        answer: Reply,
    ) -> Result<Reply>;
}

/// A request of a role for a service of Tenka.
#[derive(Clone, Debug, Default)]
pub struct OwnedCall<'a> {
    pub region: &'a str,
    pub service: &'a str,
    /// The whole X-Amz-Target.
    pub target: &'a str,
    /// The name of the role's session, or empty. A build that starts another one is
    /// known by it.
    pub session: &'a str,
    pub body: Vec<u8>,
}

/// Serves such a request. Its caller has checked that the role may do this.
pub trait Owned: Sync + std::marker::Send {
    /// The answer has the content type of the service and no other header.
    fn serve(&self, ctx: &Ctx, call: OwnedCall<'_>) -> Reply;
}

/// The services of Tenka for the roles of the emulator. The policies of a role
/// decide before anything is served.
pub trait OwnedCalls: Sync + std::marker::Send {
    /// The services that roles can use.
    fn services(&self) -> &[&'static str];

    fn serves(&self, service: &str) -> bool {
        self.services().contains(&service)
    }

    /// Serves a request that a client signed with the credentials of a role. The
    /// session is live and the headers are in order.
    fn answer(&self, ctx: &Ctx, request: &Input, signature: &Signature, caller: &Grant) -> Reply;

    /// The role behind the ID of a session, `AROA…:name`.
    fn caller(&self, ctx: &Ctx, region: &str, session: &str) -> Result<Principal>;

    /// Serves a request of a caller whom somebody else has identified.
    fn call(&self, ctx: &Ctx, caller: &Principal, method: &Method, call: OwnedCall<'_>) -> Reply;
}

/// The settings that the operator made once and that outlive the emulator.
pub trait Settings: Sync + std::marker::Send {
    /// Whether the operation can change one of them.
    fn changes(&self, service: &str, target: &str) -> bool;
    /// Sends the request and keeps what it changed.
    fn through(
        &self,
        ctx: &Ctx,
        signature: &Signature,
        target: &str,
        body: &[u8],
        send: &dyn Fn() -> Result<Reply>,
    ) -> Result<Reply>;
}

/// The hosted zones whose IDs templates and requests already name.
pub trait Zones: Sync + std::marker::Send {
    /// The request with the emulator's IDs.
    fn enter(&self, ctx: &Ctx, request: &Input) -> Result<Input>;
    /// The answer with the IDs of the caller. `asked` is the request before `enter`.
    fn leave(&self, asked: &Input, answer: Reply) -> Reply;
    /// A template with the emulator's IDs. It is the same text if it names no zone.
    fn template(&self, ctx: &Ctx, source: &[u8]) -> Result<Vec<u8>>;
    /// The same for the values of the parameters of a stack.
    fn parameters(&self, ctx: &Ctx, form: &mut Form, body: Vec<u8>) -> Result<Vec<u8>>;
}

/// The names under which a browser reaches the emulator.
pub trait Names: Sync + std::marker::Send {
    /// An answer of CloudFront with the names of its distributions.
    fn distributions(&self, answer: Vec<u8>) -> Vec<u8>;
    /// An answer of CloudWatch Logs with the names in the access records.
    fn records(&self, target: &str, body: &[u8], answer: Vec<u8>) -> Vec<u8>;
    /// Opens the ports of the function URLs in an answer of Lambda.
    fn function_urls(&self, answer: &[u8]);
    /// Opens the port of the container registry of a region.
    fn registry(&self, ctx: &Ctx, region: &str);
}

/// The services that belong to this computer under the name that AWS gives them, or
/// at 127.0.0.1 with a port.
pub type Sites = BTreeMap<String, Arc<dyn Site>>;

/// What a browser or a container reaches by an address.
pub trait Addresses: Sync + std::marker::Send {
    /// The names that a certificate for these addresses needs, such as
    /// "*.cloudfront.net", and 127.0.0.1. None if Tenka serves none of them.
    fn zones(&self) -> Vec<String>;
    /// The distributions that exist now. Nothing if the emulator does not answer, or
    /// if nobody asked for them.
    fn distributions(&self, ctx: &Ctx) -> Option<Sites>;
    /// The APIs, the sign-in domains, the documents of the user pools and the
    /// services that a sign-in leads to. Nothing as above.
    fn entries(&self, ctx: &Ctx) -> Option<Sites>;
    /// Answers the requests for the hosts in `browser::entra::HOSTS` from the local
    /// Entra directory, if the operator has one. It can start and end at any time.
    fn entra(&self) -> Option<Arc<dyn Site>>;
}

/// The container registry of a region in the emulator.
#[derive(Clone)]
pub struct Registry {
    /// The host in the URI of a repository, and its port.
    pub name: String,
    pub port: u16,
    /// Passes the requests to the emulator. A client on this machine can also name
    /// localhost with the port.
    pub service: Arc<dyn Site>,
}

pub trait Registries: Sync + std::marker::Send {
    fn registry(&self, ctx: &Ctx, region: &str) -> Result<Option<Registry>>;
}

/// The federated sign-in of the user pools.
pub trait SignIns: Sync + std::marker::Send {
    /// Tenka's answer to GetSigningCertificate, in place of the emulator's.
    fn certificate(&self, target: &str, status: u16) -> Option<Vec<u8>>;
}

/// The lines about the stacks and builds of a start.
pub trait Progress: Sync + std::marker::Send {
    fn called(&self, region: &str, form: &Form);
}

/// A role and, if they are known, the ID that the role had and the name of the
/// session.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Principal {
    pub arn: String,
    pub id: String,
    pub session: String,
    /// An AWS service asks in the name of the role.
    pub forwarded: bool,
    /// Text condition keys that only this request has, in lower case.
    pub stated: BTreeMap<String, String>,
}

/// A policy needs a condition key that Tenka cannot state. It is in the chain of
/// the error that `Policies::refusal` returns.
#[derive(Debug)]
pub struct Undetermined;

impl std::fmt::Display for Undetermined {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("TenkaCloud Simulator cannot determine")
    }
}

impl std::error::Error for Undetermined {}

/// What the policies of a role in the emulator allow.
pub trait Policies: Sync + std::marker::Send {
    /// The first resource on which the role may not perform `action`. It is an
    /// error if the role changed or if its policies ask for something that Tenka
    /// cannot state.
    fn refusal(
        &self,
        ctx: &Ctx,
        region: &str,
        principal: &Principal,
        action: &str,
        resources: &[String],
    ) -> Result<Option<String>>;

    /// The role that has this ARN now, for a session with this name.
    fn principal(&self, ctx: &Ctx, region: &str, arn: &str, session: &str) -> Result<Principal>;

    /// Refuses what a role may not do. Everybody who may read the events of a stack
    /// can read the reason. `role` describes the role in it, and `field` names the
    /// property that the resources come from.
    #[expect(clippy::too_many_arguments, reason = "the parts of one question")]
    fn permit(
        &self,
        ctx: &Ctx,
        region: &str,
        principal: &Principal,
        role: &'static str,
        action: &'static str,
        field: &'static str,
        resources: &[String],
    ) -> Result<()> {
        let kind = match self.refusal(ctx, region, principal, action, resources) {
            Ok(None) => return Ok(()),
            Ok(Some(_)) => "is not allowed to do this",
            Err(error) if error.chain().any(|e| e.is::<Undetermined>()) => {
                "has a policy with a condition that TenkaCloud Simulator cannot determine"
            }
            Err(_) => {
                let kind = Word::received(format!("the permissions of {role} cannot be read"));
                return Err(new_fault(action, field, kind).into());
            }
        };
        Err(new_fault(action, field, Word::received(format!("{role} {kind}"))).into())
    }
}

/// What the functions of a stack need from Tenka while they run.
pub trait Functions: Sync + std::marker::Send {
    /// Prepares the way for the requests that the functions of a region send to
    /// Tenka. Every step can be repeated, so that a new emulator gets them too.
    fn open(&self, ctx: &Ctx, region: &str) -> Result<()>;

    /// Whether this simulator runs functions with a container image.
    fn runs_images(&self) -> bool;

    /// Finds the image of each function, for which Tenka writes a stand-in, and
    /// starts to copy it. The request fails early if an image is missing.
    fn find_images(
        &self,
        ctx: &Ctx,
        region: &str,
        account: &str,
        functions: &mut [ImageFunction],
    ) -> Result<()>;
}

/// The zip files of public layers that the emulator lacks.
pub trait PublicLayers: Sync + std::marker::Send {
    /// Nothing if nobody states this layer version.
    fn archive(&self, ctx: &Ctx, arn: &str) -> Result<Option<Vec<u8>>>;

    /// The versions of the same layer that `archive` has. The failure for an unknown
    /// version names them: "…, only 44 and 45 of the same layer".
    fn similar(&self, arn: &str) -> Vec<String> {
        let _ = arn;
        Vec::new()
    }
}

/// One image for one architecture in the registry of the emulator.
pub trait Image: Sync + std::marker::Send {
    /// The name with the digest, which can be the one of a list of images.
    fn pinned(&self) -> &str;
    /// The digest of the image itself.
    fn digest(&self) -> &str;
    /// As container registries name it: `amd64` or `arm64`.
    fn architecture(&self) -> &str;
    fn entrypoint(&self) -> &[String];
    fn command(&self) -> &[String];

    /// The name of the image in the container engine.
    fn name(&self) -> String {
        let digest = self.digest();
        let digest = digest.strip_prefix("sha256:").unwrap_or(digest);
        format!("tenkacloud-function:{digest}")
    }

    /// Copies the image into the container engine, which needs no access to the
    /// registry. `engine` is its command `load --quiet`.
    fn load(&self, ctx: &Ctx, engine: tokio::process::Command) -> Result<()>;
}

/// The images of functions in the registries of the emulator.
pub trait Images: Sync + std::marker::Send {
    /// Reads what an image consists of. The operator reads it, as the Lambda service
    /// does with its own permission for the repository. `architecture` is the one of
    /// the function: `x86_64` or `arm64`.
    fn find(
        &self,
        ctx: &Ctx,
        uri: &str,
        account: &str,
        architecture: &str,
    ) -> Result<Arc<dyn Image>>;
}

/// The builds of Tenka that state machines of the emulator start.
pub trait Builds: Sync + std::marker::Send {
    /// The ARN of the activity that takes the tasks of a region.
    fn open(&self, ctx: &Ctx, region: &str) -> Result<String>;
    /// The ARN that the emulator gives to this simulator.
    fn identity(&self, ctx: &Ctx, region: &str) -> Result<String>;
}

/// Which distributions of the emulator have a domain name. The others keep the
/// address that the emulator has for them.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Naming {
    #[default]
    None,
    /// Those with an origin other than Amazon S3.
    Dynamic,
    All,
}

/// The tags that CloudFormation itself gives to what a request creates.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct StackTags(pub BTreeMap<String, String>);

type Handler = Box<dyn Fn(Input) -> Reply + std::marker::Send + Sync>;

/// The simulator itself, for the requests that its parts send to it as its
/// operator. The program connects it before the first request.
#[derive(Clone, Default)]
pub struct Own(Arc<OnceLock<(String, Signer, Handler)>>);

impl Own {
    /// `host` is the address of the listener and `secret` the operator token.
    pub fn connect(
        &self,
        host: String,
        secret: &str,
        handler: impl Fn(Input) -> Reply + std::marker::Send + Sync + 'static,
    ) {
        let signer = Signer {
            key: tenka_sim_rules::sdk::OPERATOR.into(),
            secret: secret.into(),
            token: String::new(),
        };
        let _ = self.0.set((host, signer, Box::new(handler)));
    }

    pub fn host(&self) -> Option<&str> {
        self.0.get().map(|(host, ..)| host.as_str())
    }

    /// Signs and serves a request of the operator.
    pub fn call(&self, call: Call<'_>) -> Result<Reply> {
        let (host, signer, handler) = self.0.get().context("the simulator is not ready yet")?;
        Ok(handler(call.compose(host, signer)?))
    }

    /// The same for a resource of a stack. Nobody outside of this program can attach
    /// these tags to a request.
    pub fn call_for_stack(&self, call: Call<'_>, tags: BTreeMap<String, String>) -> Result<Reply> {
        let (host, signer, handler) = self.0.get().context("the simulator is not ready yet")?;
        let mut request = call.compose(host, signer)?;
        request.extensions_mut().insert(StackTags(tags));
        Ok(handler(request))
    }
}

impl Owned for Own {
    /// The request passes the same checks as one of an SDK.
    fn serve(&self, ctx: &Ctx, call: OwnedCall<'_>) -> Reply {
        let sent = || -> Result<Reply> {
            ctx.check()?;
            let (host, signer, handler) = self.0.get().context("the simulator is not ready yet")?;
            let mut request = Call::new(call.region, call.service, Method::POST, "/")
                .header("content-type", OWNED_MEDIA)
                .header("x-amz-target", call.target)
                .body(call.body)
                .compose(host, signer)?;
            let session = RoleSession(call.session.into());
            request.extensions_mut().insert(session);
            Ok(handler(request))
        };
        let answer = sent()
            .ok()
            .filter(|answer| answer.body().len() <= OBJECT_LIMIT);
        let Some(answer) = answer else {
            return owned_failure(
                StatusCode::INTERNAL_SERVER_ERROR,
                "InternalFailure",
                "TenkaCloud Simulator has no answer.",
            );
        };
        let (head, body) = answer.into_parts();
        let mut reply = Reply::new(body);
        *reply.status_mut() = head.status;
        if let Some(media) = head.headers.get(CONTENT_TYPE) {
            reply.headers_mut().insert(CONTENT_TYPE, media.clone());
        }
        reply
    }
}

/// The largest request of a role for one of these services.
pub const OWNED_LIMIT: usize = 1 << 20;

/// The form of the requests and answers of these services.
pub const OWNED_MEDIA: &str = "application/x-amz-json-1.1";

/// A failure as these services state it.
pub fn owned_failure(status: StatusCode, code: &str, message: &str) -> Reply {
    let mut body = String::from(r#"{"__type":"#);
    write_string(code, Html::Escape, &mut body);
    body.push_str(r#","message":"#);
    write_string(message, Html::Escape, &mut body);
    body.push('}');
    let mut reply = Reply::new(body.into_bytes());
    *reply.status_mut() = status;
    let media = HeaderValue::from_static(OWNED_MEDIA);
    reply.headers_mut().insert(CONTENT_TYPE, media);
    reply
}

/// The parts of one start.
#[derive(Clone, Default)]
pub struct Ports {
    pub stacks: Option<Arc<dyn Stacks>>,
    pub conditions: Option<Arc<dyn Conditions>>,
    pub calls: Option<Arc<dyn OwnedCalls>>,
    pub settings: Option<Arc<dyn Settings>>,
    pub zones: Option<Arc<dyn Zones>>,
    pub names: Option<Arc<dyn Names>>,
    pub sign_ins: Option<Arc<dyn SignIns>>,
    pub progress: Option<Arc<dyn Progress>>,
}

#[test]
fn a_part_calls_a_service_as_the_operator_with_the_session_of_the_role() {
    let own = Own::default();
    let ctx = Ctx::lasting(std::time::Duration::from_secs(5));
    let call = |target| OwnedCall {
        region: "eu-west-1",
        service: "codebuild",
        target,
        session: "nightly",
        body: b"{}".to_vec(),
    };
    assert_eq!(own.serve(&ctx, call("x")).status(), 500);
    own.connect("127.0.0.1:1".into(), "secret", |request| {
        let header = |name: &str| request.headers()[name].to_str().unwrap().to_owned();
        assert!(header("authorization").contains("/eu-west-1/codebuild/aws4_request"));
        let session = request.extensions().get::<RoleSession>().unwrap();
        let long = header("x-amz-target") == "long";
        let body = vec![b'x'; if long { OBJECT_LIMIT + 1 } else { 3 }];
        let reply = http::Response::builder().header("x-private", "1");
        reply.header("content-type", &session.0).body(body).unwrap()
    });
    let reply = own.serve(&ctx, call("x"));
    assert_eq!(reply.headers().len(), 1);
    assert_eq!(reply.headers()[CONTENT_TYPE], "nightly");
    assert_eq!(own.serve(&ctx, call("long")).status(), 500);
}
