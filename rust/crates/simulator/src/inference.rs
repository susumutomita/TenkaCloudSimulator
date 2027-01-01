//! The local models that the operator mapped, for a service with an API of its
//! own. Bedrock Runtime uses the same backend, slots and deadline.
use std::sync::{Arc, atomic::AtomicBool};
use tenka_sim_aws::bedrock_runtime::{self as runtime, Error, Inference, Kind};
use tenka_sim_aws_catalog::inference::{Answer, Failed, Model, Prompt};
use tenka_sim_catalog_business::CHAT_MODEL;

struct Chat(Arc<Inference>);
impl Model for Chat {
    fn generate(&self, prompt: Prompt, gone: Option<&AtomicBool>) -> Result<Answer, Failed> {
        let prompt = runtime::Prompt {
            system: prompt.system,
            turns: vec![runtime::Turn {
                assistant: false,
                text: prompt.text,
            }],
            max_tokens: prompt.tokens,
            temperature: None,
            top_p: None,
            top_k: None,
        };
        self.0
            .local(false, CHAT_MODEL)
            .ok_or(Error::Disabled)
            .and_then(|model| self.0.generate(model, &prompt, gone))
            .map(|text| Answer {
                complete: text.stop == runtime::Stop::End,
                tokens: text.input_tokens.saturating_add(text.output_tokens),
                text: text.text,
            })
            .map_err(|error| match error {
                Error::Busy | Error::SlotsBusy(_) | Error::Apple(Kind::Busy, _) => {
                    Failed::Busy(error.reason())
                }
                _ => Failed::Other(error.reason()),
            })
    }
}

/// The model that answers for Amazon Q Business, if the operator mapped one.
pub(crate) fn chat(inference: Option<&Arc<Inference>>) -> Option<Arc<dyn Model>> {
    let inference = inference.filter(|inference| inference.local(false, CHAT_MODEL).is_some())?;
    Some(Arc::new(Chat(inference.clone())))
}
