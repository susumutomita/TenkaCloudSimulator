//! Supplies what the AWS Emulator lacks for the resource types that the operator
//! assigned to Tenka. The emulator keeps ownership of the stack: order, rollback,
//! update and deletion.
mod catalog;
mod input;
mod layers;
mod policies;
mod render;
mod restore;

use crate::{
    Input, Reply,
    channel::Channel,
    clock::Ctx,
    emulator::Emulator,
    failure::Failure,
    form::Form,
    forward::{reuses_template, takes_template},
    gate::Gate,
    ports::{Builds, Functions, PublicLayers, Send, Stacks, Zones},
    provision::{self, METHOD_RESPONSES_TYPE, TABLE_INDEXES_TYPE},
    sign::{Signature, Signer},
    stacks::question,
    start::Start,
};
use anyhow::{Error, Result, anyhow, bail};
use input::StackInput;
use sha2::{Digest, Sha256};
use std::{
    collections::BTreeMap,
    path::PathBuf,
    sync::{Arc, Mutex},
};

/// CloudFormation's limit for a TemplateBody.
const INLINE: usize = 51200;
const METHOD: &str = "AWS::ApiGateway::Method";
const PROJECT: &str = "AWS::CodeBuild::Project";
const TABLE: &str = "AWS::DynamoDB::Table";
const WEB_ACL: &str = "AWS::WAFv2::WebACL";

/// Completes the change of a function whose code is a container image.
pub trait Code: Sync + std::marker::Send {
    fn changes(&self, request: &Input, service: &str) -> bool;
    fn change(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        body: &[u8],
        answer: Reply,
        send: Send<'_>,
    ) -> Result<Reply>;
}

/// What other parts give to the preparation. A start that does not need one leaves it
/// out.
#[derive(Clone, Default)]
pub struct Parts {
    pub functions: Option<Arc<dyn Functions>>,
    pub code: Option<Arc<dyn Code>>,
    pub layers: Option<Arc<dyn PublicLayers>>,
    pub builds: Option<Arc<dyn Builds>>,
    pub zones: Option<Arc<dyn Zones>>,
}

pub struct Preparation {
    types: Arc<[&'static str]>,
    emulator: Arc<Emulator>,
    channel: Arc<Channel>,
    parts: Parts,
    /// The zip files that the operator names, by the ARN of a layer version.
    archives: BTreeMap<String, PathBuf>,
    supplying: Gate,
    /// The ARNs of the copies of managed policies, by region and ARN.
    copies: Mutex<BTreeMap<String, String>>,
}

fn invalid(error: Error) -> Error {
    Failure::invalid(format!("{error:#}")).into()
}

/// The text of a failure in a template has all of its parts already.
fn told(error: provision::Error) -> Error {
    anyhow!("{error}")
}

fn untold(error: Error) -> provision::Error {
    provision::Error::Text(format!("{error:#}"))
}

impl Preparation {
    /// `archives` are the assignments of `--aws-lambda-layer`.
    pub fn open(
        start: &Start,
        channel: Arc<Channel>,
        parts: Parts,
        archives: &[String],
    ) -> Result<Arc<Self>> {
        Ok(Arc::new(Self {
            types: start.types.clone(),
            emulator: start.emulator.clone(),
            channel,
            parts,
            archives: layers::assigned(archives)?,
            supplying: Gate::default(),
            copies: Mutex::default(),
        }))
    }

    fn provisions(&self, kind: &str) -> bool {
        self.types.contains(&kind)
    }

    /// The functions, if this simulator runs those with a container image.
    fn images(&self) -> Option<&dyn Functions> {
        let functions = self.parts.functions.as_deref();
        functions.filter(|functions| functions.runs_images())
    }

    /// The content to send for the request in `form`, and the template that it brings.
    /// The content is the caller's own unless a template needs something the emulator
    /// cannot supply.
    fn completed(
        &self,
        ctx: &Ctx,
        caller: &Signer,
        region: &str,
        form: &mut Form,
        mut body: Vec<u8>,
    ) -> Result<(Vec<u8>, Vec<u8>)> {
        if !takes_template(form) {
            return Ok((body, Vec::new()));
        }
        let stack = form.get("StackName").to_owned();
        let inline = form.get("TemplateURL").is_empty();
        let (mut source, object) = self.emulator.named_template(ctx, caller, region, form)?;
        if let Some(zones) = &self.parts.zones {
            body = zones.parameters(ctx, form, body).map_err(invalid)?;
        }
        let (input, reused) = (StackInput::of(form), reuses_template(form));
        let mut present = Vec::new();
        if reused && input.update && !input.given.is_empty() {
            let previous = self.previous(ctx, region, &stack).map_err(invalid)?;
            (source, present) = previous.unwrap_or_default();
        }
        if source.is_empty() || !reused && inline && source.len() > INLINE {
            // UsePreviousTemplate, or a template that the emulator refuses.
            return Ok((body, Vec::new()));
        }
        let rendered = self
            .render(ctx, region, &stack, &source, &input)
            .map_err(invalid)?;
        let rendered = match rendered {
            None if !reused => return Ok((body, source)),
            rendered => rendered.unwrap_or(source),
        };
        if reused && rendered == present {
            // The parameters change nothing that Tenka prepared.
            return Ok((body, Vec::new()));
        }
        form.remove("UsePreviousTemplate");
        match object {
            None => {
                if rendered.len() > INLINE {
                    bail!(Failure::invalid(
                        "The prepared template exceeds 51200 bytes. Pass the template with TemplateURL."
                    ));
                }
                form.set("TemplateBody", String::from_utf8_lossy(&rendered));
            }
            Some(mut object) => {
                let digest = Sha256::digest(&rendered);
                let digest: String = digest[..6].iter().map(|b| format!("{b:02x}")).collect();
                object.key.push_str(&format!(".tenka-{digest}.json"));
                object.version.clear();
                self.emulator
                    .write_object(ctx, region, &object, rendered.clone())?;
                form.set("TemplateURL", object.url());
            }
        }
        Ok((form.encode().into_bytes(), rendered))
    }

    /// The caller's template and the stack's current one, when parameters can affect the
    /// preparation, even before the first response helper.
    fn previous(&self, ctx: &Ctx, region: &str, stack: &str) -> Result<Option<(Vec<u8>, Vec<u8>)>> {
        let (images, projects, tables) = (
            self.images().is_some(),
            self.provisions(PROJECT),
            self.provisions(TABLE),
        );
        let responses = self.provisions(METHOD_RESPONSES_TYPE) && !self.provisions(METHOD);
        if !images && !projects && !tables && !responses {
            return Ok(None);
        }
        let mut question = question("GetTemplate", stack);
        question.set("TemplateStage", "Original"); // A transform would break the seal.
        let present = self.emulator.present_template(ctx, region, &question)?;
        let present = present.unwrap_or_default();
        let Ok(template) = provision::parse(&present, region) else {
            return Ok(None);
        };
        let source = provision::original(&present, self.emulator.secret());
        // A stage can select a different deployment even after the last method was
        // removed. Its helper still needs the caller's original expression.
        if responses && (template.has(METHOD) || template.has(METHOD_RESPONSES_TYPE)) {
            if let Some(source) = source {
                return Ok(Some((source, present)));
            }
            if provision::prepared(&present) || template.has(METHOD_RESPONSES_TYPE) {
                bail!(
                    "tenka cannot read the original template for API method responses. Send the template again instead of UsePreviousTemplate"
                );
            }
            return Ok(Some((present.clone(), present)));
        }
        if !(images && template.has_stand_ins() || tables && template.has(TABLE_INDEXES_TYPE)) {
            let source = source.filter(|source| {
                projects
                    && template.has(PROJECT)
                    && provision::parse(source, region)
                        .is_ok_and(|original| original.untyped_projects(&self.types))
            });
            return Ok(source.map(|source| (source, present)));
        }
        match source {
            Some(source) => Ok(Some((source, present))),
            None => bail!(
                "the parameters can change a function with a container image or the indexes of a table, and tenka cannot read the original template of the stack. Send the template again instead of UsePreviousTemplate"
            ),
        }
    }
}

impl Stacks for Preparation {
    /// Without a type for Tenka, it adds nothing to a template. It then refuses an
    /// update that would undo what Tenka did for the stack under an earlier policy.
    fn prepare(
        &self,
        ctx: &Ctx,
        caller: &Signer,
        region: &str,
        form: &mut Form,
        body: Vec<u8>,
    ) -> Result<Vec<u8>> {
        let (body, template) = if self.types.is_empty() {
            let template = self.guarded(ctx, caller, region, form)?;
            (body, template)
        } else {
            self.completed(ctx, caller, region, form, body)?
        };
        self.channel
            .expect(ctx, region, form, &template)
            .map_err(invalid)?;
        Ok(body)
    }

    fn restore(&self, ctx: &Ctx, region: &str, question: &Form, answer: &[u8]) -> Result<Vec<u8>> {
        restore::restore(&self.emulator, ctx, region, question, answer)
    }

    fn changes_code(&self, request: &Input, service: &str) -> bool {
        let code = self.parts.code.as_deref();
        code.is_some_and(|code| code.changes(request, service))
    }

    fn change_code(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        body: &[u8],
        answer: Reply,
        send: Send<'_>,
    ) -> Result<Reply> {
        match self.parts.code.as_deref() {
            Some(code) if code.changes(request, &signature.service) => {
                code.change(ctx, request, signature, body, answer, send)
            }
            _ => Ok(answer),
        }
    }
}
