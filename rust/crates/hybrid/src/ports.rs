//! What the forwarding of requests asks of the other parts. A start that does not
//! need a part leaves it out.
use crate::{
    Input, Reply,
    clock::Ctx,
    emulator::Call,
    form::Form,
    grants::Grant,
    sign::{Signature, Signer},
};
use anyhow::{Context, Result};
use std::sync::{Arc, OnceLock};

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
    fn restore(&self, ctx: &Ctx, region: &str, question: &Form, answer: &[u8])
    -> Result<Vec<u8>>;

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

/// A role that stands in for the caller of one change of a stack.
pub trait StandIn: std::marker::Send {
    fn signer(&self) -> &Signer;
    /// The change was sent. `refused` tells that nothing uses the role.
    fn sent(&self, refused: bool);
}

/// The conditions in the policies of roles that the emulator does not evaluate.
pub trait Conditions: Sync + std::marker::Send {
    /// The stand-in for a change of a stack, if one is needed, and its content.
    fn for_change(
        &self,
        ctx: &Ctx,
        region: &str,
        caller: &Grant,
        body: Vec<u8>,
    ) -> Result<(Option<Box<dyn StandIn>>, Vec<u8>)>;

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

/// The services of Tenka for the roles of the emulator.
pub trait OwnedCalls: Sync + std::marker::Send {
    fn serves(&self, service: &str) -> bool;
    fn answer(&self, ctx: &Ctx, request: &Input, signature: &Signature, caller: &Grant) -> Reply;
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

/// The federated sign-in of the user pools.
pub trait SignIns: Sync + std::marker::Send {
    /// Tenka's answer to GetSigningCertificate, in place of the emulator's.
    fn certificate(&self, target: &str, status: u16) -> Option<Vec<u8>>;
}

/// The lines about the stacks and builds of a start.
pub trait Progress: Sync + std::marker::Send {
    fn called(&self, region: &str, form: &Form);
}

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
