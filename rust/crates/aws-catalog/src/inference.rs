//! Text of the operator's local model in the middle of a request. A model
//! takes far longer than a service may hold the database. So the service asks
//! in one pass of the request, the host generates without the database, and
//! the service completes its answer in a second pass of the same request.
//! Nothing here is stored or logged, and no type shows its text by Debug.
use crate::{dispatch::Fields, lookup::Lookup};
use std::sync::{Arc, Mutex, PoisonError, atomic::AtomicBool};

/// One question without an earlier conversation.
pub struct Prompt {
    pub system: String,
    pub text: String,
    /// The most tokens that the answer may take.
    pub tokens: u32,
}

/// Text that the local model really generated.
pub struct Answer {
    pub text: String,
    /// Whether the model ended by itself and was not cut.
    pub complete: bool,
    /// The tokens of the prompt and the answer.
    pub tokens: u64,
}

/// Why there is no text. The reasons never quote a prompt or an answer.
#[derive(Debug)]
pub enum Failed {
    Busy(String),
    Other(String),
}

pub trait Model: Send + Sync {
    /// `gone` says that nobody waits for the answer any more.
    fn generate(&self, prompt: Prompt, gone: Option<&AtomicBool>) -> Result<Answer, Failed>;
}

#[derive(Default)]
enum State {
    #[default]
    Idle,
    Asked(Prompt, Fields),
    Answered(Result<Answer, Failed>, Fields),
}

/// The host gives each request a new turn. Without one, nothing generates.
#[derive(Clone, Default)]
pub struct Turn(Arc<Mutex<State>>);
impl Turn {
    fn take(&self) -> State {
        std::mem::take(&mut *self.0.lock().unwrap_or_else(PoisonError::into_inner))
    }
    fn put(&self, state: State) {
        *self.0.lock().unwrap_or_else(PoisonError::into_inner) = state;
    }

    /// Ask the model, and keep what the answer completes.
    pub fn ask(&self, prompt: Prompt, reply: Fields) {
        self.put(State::Asked(prompt, reply));
    }

    /// The answer of an earlier pass and what it completes.
    pub fn answer(&self) -> Option<(Result<Answer, Failed>, Fields)> {
        match self.take() {
            State::Answered(answer, reply) => Some((answer, reply)),
            _ => None,
        }
    }

    /// Whether the first pass asked. Without a question its reply is final.
    pub fn asked(&self) -> bool {
        let state = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        matches!(*state, State::Asked(..))
    }

    /// Generate what the first pass asked for. The caller holds no database.
    pub fn generate(&self, model: &dyn Model, gone: Option<&AtomicBool>) {
        if let State::Asked(prompt, reply) = self.take() {
            let answer = model.generate(prompt, gone);
            self.put(State::Answered(answer, reply));
        }
    }
}

/// The turn of this request, if the operator gave a model for this service.
pub fn turn<'a>(q: &Lookup<'a, '_, '_, '_>) -> Option<&'a Turn> {
    q.call.request.extensions().get()
}
