//! The Claude model IDs that the operator mapped to local models. Every entry
//! says that Claude does not answer.
use super::*;
use request::Query;
use workspaces::Page;

/// The most tokens that a local model may generate for one message.
const OUTPUT_TOKENS: u32 = 8192;

#[derive(Serialize)]
pub(super) struct Model {
    r#type: &'static str,
    id: String,
    display_name: String,
    /// The epoch, which the API uses for an unknown date.
    created_at: &'static str,
    lifecycle: &'static str,
    max_tokens: u32,
    max_input_tokens: Option<u32>,
    capabilities: Option<()>,
    line: Option<String>,
    deprecated_at: Option<String>,
    retires_at: Option<String>,
}

/// The local backend and the sorted Claude model IDs that it answers.
pub(super) struct Mapped<'a> {
    pub(super) backend: &'a str,
    pub(super) ids: Vec<&'a str>,
}

impl Mapped<'_> {
    fn model(&self, id: &str) -> Model {
        Model {
            r#type: "model",
            id: id.to_owned(),
            display_name: format!(
                "{id} (simulator: a local {} model answers, not Claude)",
                self.backend
            ),
            created_at: "1970-01-01T00:00:00Z",
            lifecycle: "active",
            max_tokens: OUTPUT_TOKENS,
            max_input_tokens: None,
            capabilities: None,
            line: None,
            deprecated_at: None,
            retires_at: None,
        }
    }

    pub(super) fn get(&self, id: &str) -> Result<Model> {
        if !self.ids.contains(&id) {
            return Err(missing(format!(
                "The operator has not mapped the model {} to a local model.",
                request::quote(id.as_bytes())
            )));
        }
        Ok(self.model(id))
    }

    pub(super) fn list(&self, query: &Query, limit: usize) -> Result<Page<Model>> {
        let mut states = query.all("lifecycle[]").peekable();
        let listed = states.peek().is_none() || states.any(|state| state == "active");
        let all: Vec<(&str, bool)> = self.ids.iter().map(|id| (*id, listed)).collect();
        let (after, before) = (query.get("after_id"), query.get("before_id"));
        let (ids, more) = workspaces::window(&all, after, before, limit)?;
        let data = ids.iter().map(|id| self.model(id)).collect();
        Ok(Page::new(&ids, more, data))
    }
}

pub(super) fn lifecycle(query: &Query) -> Result<()> {
    let known = |state: &str| matches!(state, "active" | "deprecated" | "retired");
    if !query.all("lifecycle[]").all(known) {
        return Err(invalid(
            "lifecycle[] must be active, deprecated or retired.",
        ));
    }
    Ok(())
}
