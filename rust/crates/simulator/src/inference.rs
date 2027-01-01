//! The local model that the operator chose, for the services that use one.
//! Prompts and answers pass through and are neither stored nor logged.
use std::sync::Arc;
pub use tenka_sim_aws::bedrock_runtime::{Error, Reason};
use tenka_sim_aws::bedrock_runtime::{answer, question};
use tenka_sim_aws_catalog::inference::{Answer, Failed, Model, Prompt};
use tenka_sim_catalog_business::CHAT_MODEL;

/// What the backend returned for a question.
pub struct Reply {
    pub status: u16,
    pub media: String,
    pub body: Vec<u8>,
}

/// The connection to the backend. It owns the address, the deadline and the
/// number of simultaneous generations, so no request can choose them.
pub trait Backend: Send + Sync {
    /// Send a body to the chat path. `stopped` tells when nobody waits for
    /// the answer any more.
    fn chat(&self, body: &[u8], stopped: &dyn Fn() -> bool) -> Result<Reply, Error>;
}

struct Mapped {
    backend: Arc<dyn Backend>,
    model: String,
}
impl Model for Mapped {
    fn generate(&self, prompt: &Prompt, stopped: &dyn Fn() -> bool) -> Result<Answer, Failed> {
        question(&self.model, &prompt.system, &prompt.text, prompt.tokens)
            .and_then(|body| self.backend.chat(&body, stopped))
            .and_then(|reply| answer(reply.status, &reply.media, &reply.body))
            .map(|answer| Answer {
                text: answer.text,
                complete: answer.complete,
                tokens: answer.input.saturating_add(answer.output),
            })
            .map_err(|error| match error {
                Error::Busy | Error::SlotsBusy(_) => Failed::Busy(error.reason()),
                _ => Failed::Other(error.reason()),
            })
    }
}

/// Whether a service here uses the local model of this mapping.
pub fn serves(mapping: &str) -> bool {
    mapping
        .split_once('=')
        .is_some_and(|(name, _)| name == CHAT_MODEL)
}

/// The model that answers for Amazon Q Business, from the mappings of the
/// operator, `MODEL_ID=LOCAL_MODEL`.
pub(crate) fn chat(
    backend: Option<Arc<dyn Backend>>,
    mappings: &[String],
) -> Option<Arc<dyn Model>> {
    let (_, model) = mappings
        .iter()
        .filter_map(|entry| entry.split_once('='))
        .find(|(name, _)| *name == CHAT_MODEL)?;
    Some(Arc::new(Mapped {
        backend: backend?,
        model: model.into(),
    }))
}
