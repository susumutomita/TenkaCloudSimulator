//! One operator-selected local backend behind bounded slots. Bedrock Runtime
//! and the Claude messages share the slots, the deadline and the shutdown.
//! Prompts and answers are neither stored nor logged.
use super::{Error, Operation, prepare};
use http::Response;
use serde_json::Value;
use std::{
    collections::BTreeMap,
    sync::atomic::{AtomicBool, AtomicU8, Ordering},
    time::Duration,
};
use tenka_sim_core::{Host, id};
use tenka_sim_rules::startup::Bedrock;

/// One text turn of a conversation. Turns alternate as their API requires.
pub struct Turn {
    pub assistant: bool,
    pub text: String,
}

/// A validated, text-only request without the name of the local model.
pub struct Prompt {
    pub system: String,
    pub turns: Vec<Turn>,
    pub max_tokens: u32,
    pub temperature: Option<f64>,
    pub top_p: Option<f64>,
    pub top_k: Option<u32>,
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Stop {
    End,
    Length,
}

/// Text that the backend generated, with the counts of its own tokenizer.
pub struct Text {
    pub text: String,
    pub stop: Stop,
    pub input_tokens: u64,
    pub output_tokens: u64,
}

/// When a generation has to end.
pub struct Limit<'a> {
    pub timeout: Duration,
    flags: [Option<&'a AtomicBool>; 2],
}

impl<'a> Limit<'a> {
    pub fn new(timeout: Duration, canceled: &'a AtomicBool) -> Self {
        Self {
            timeout,
            flags: [Some(canceled), None],
        }
    }

    pub fn canceled(&self) -> bool {
        self.flags
            .iter()
            .flatten()
            .any(|flag| flag.load(Ordering::Acquire))
    }
}

/// A backend obeys the limit, bounds what it reads and never selects another
/// engine. It reports an expired limit as Timeout and a canceled one as Canceled.
pub trait Backend: Send + Sync {
    fn name(&self) -> &'static str;
    fn generate(&self, model: &str, prompt: &Prompt, limit: &Limit<'_>) -> Result<Text, Error>;
}

pub struct Inference {
    backend: Box<dyn Backend>,
    models: BTreeMap<String, String>,
    claude: BTreeMap<String, String>,
    timeout: Duration,
    slots: u8,
    busy: AtomicU8,
    closed: AtomicBool,
}

struct Slot<'a>(&'a AtomicU8);
impl Drop for Slot<'_> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::AcqRel);
    }
}

fn mappings(entries: &[String]) -> BTreeMap<String, String> {
    entries
        .iter()
        .filter_map(|entry| entry.split_once('='))
        .map(|(id, local)| (id.to_owned(), local.to_owned()))
        .collect()
}

impl Inference {
    /// The backend that the operator selected. Startup stops when it is not
    /// available. Ollama is not contacted before the first generation.
    #[cfg(not(target_family = "wasm"))]
    pub fn start(config: &Bedrock<'_>, helper: Option<&std::path::Path>) -> Result<Self, String> {
        config.validate()?;
        #[cfg(not(unix))]
        let _ = helper;
        let backend: Box<dyn Backend> = match config.backend {
            Some("ollama") => Box::new(super::ollama::Ollama::new(config.url)?),
            #[cfg(unix)]
            Some("apple") => Box::new(
                super::apple::Apple::start(helper.unwrap_or(std::path::Path::new("")))
                    .map_err(|e| format!("--bedrock-runtime-backend apple: {}", e.message()))?,
            ),
            _ => return Err("Bedrock Runtime requires an explicitly selected backend".into()),
        };
        Self::with_backend(config, backend)
    }

    pub fn with_backend(config: &Bedrock<'_>, backend: Box<dyn Backend>) -> Result<Self, String> {
        config.validate()?;
        Ok(Self {
            backend,
            models: mappings(config.models),
            claude: mappings(config.claude),
            timeout: Duration::from_nanos(config.timeout_ns.unwrap_or(60_000_000_000) as u64),
            slots: config.concurrency.unwrap_or(2) as u8,
            busy: AtomicU8::new(0),
            closed: AtomicBool::new(false),
        })
    }

    pub fn model_ids(&self) -> Vec<&str> {
        self.models.keys().map(String::as_str).collect()
    }

    pub fn claude_model_ids(&self) -> Vec<&str> {
        self.claude.keys().map(String::as_str).collect()
    }

    /// The local model behind an ID of the API that the operation belongs to.
    pub(super) fn local(&self, claude: bool, id: &str) -> Option<&str> {
        let map = if claude { &self.claude } else { &self.models };
        map.get(id).map(String::as_str)
    }

    pub fn backend_name(&self) -> &'static str {
        self.backend.name()
    }

    pub fn timeout(&self) -> Duration {
        self.timeout
    }

    pub fn concurrency(&self) -> u8 {
        self.slots
    }

    /// Cancels every generation and refuses later ones before the backend.
    pub fn close(&self) {
        self.closed.store(true, Ordering::Release);
    }

    /// One generation by a local model. `gone` says that the caller left.
    /// A full set of slots refuses instead of queueing.
    pub fn generate(
        &self,
        model: &str,
        prompt: &Prompt,
        gone: Option<&AtomicBool>,
    ) -> Result<Text, Error> {
        let limit = Limit {
            timeout: self.timeout,
            flags: [Some(&self.closed), gone],
        };
        if limit.canceled() {
            return Err(Error::Canceled);
        }
        self.busy
            .try_update(Ordering::AcqRel, Ordering::Acquire, |n| {
                (n < self.slots).then_some(n + 1)
            })
            .map_err(|_| Error::SlotsBusy(self.slots))?;
        let _slot = Slot(&self.busy);
        let text = self.backend.generate(model, prompt, &limit);
        if limit.canceled() {
            return Err(Error::Canceled);
        }
        text
    }

    /// The reply to an admitted text operation. The caller has checked IAM or
    /// the workspace, and holds no database lock.
    pub fn answer(
        &self,
        host: &dyn Host,
        operation: Operation<'_>,
        body: &[u8],
        gone: Option<&AtomicBool>,
    ) -> Result<Response<Value>, Error> {
        let call = prepare(self, operation, body)?;
        let started = host.elapsed();
        let text = self.generate(&call.local, &call.prompt, gone)?;
        let latency = host.elapsed().saturating_sub(started).as_millis() as u64;
        let entropy = |_| Error::Configuration;
        let id = match operation {
            Operation::Claude(_) => {
                format!("msg_01{}", &id::random_text(host).map_err(entropy)?[..22])
            }
            _ => format!("msg_bdrk_{}", id::random_hex::<12>(host).map_err(entropy)?),
        };
        Ok(call.reply(text, &id, latency, self.backend_name()))
    }
}
