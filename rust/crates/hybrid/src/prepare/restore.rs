//! Shows an owner the template that they wrote, and refuses an update that would undo
//! what Tenka did for it.
use super::{Preparation, input::updates_stack, invalid, told};
use crate::{
    clock::Ctx, emulator::Emulator, failure::xml_text, form::Form, provision, sign::Signer,
    stacks::question,
};
use anyhow::{Result, ensure};
use http::Method;
use std::ops::Range;

/// The template in an answer to GetTemplate, if there is one, and where its text is.
fn template_body(answer: &[u8]) -> Option<(String, Range<usize>)> {
    const OPEN: &str = "<TemplateBody>";
    const END: &str = "</TemplateBody>";
    let text = std::str::from_utf8(answer).ok()?;
    let (start, stop) = (text.find(OPEN)?, text.rfind(END)?);
    let element = text.get(start..stop + END.len())?;
    let document = roxmltree::Document::parse(element).ok()?;
    let parts = document.root_element().children();
    let body = parts.filter_map(|part| part.text()).collect();
    Some((body, start + OPEN.len()..stop))
}

/// The answer to a GetTemplate question. The stage Processed shows what the stack
/// really has, so its text stays, with the resources of Tenka. The stage Original, and a
/// question without a stage, get the caller's own text if the operator's key sealed the
/// prepared one. A transform changes the prepared text, so its seal fits only the one of
/// the original stage. Without a stage, the caller asks for that one, too.
pub fn restore(
    emulator: &Emulator,
    ctx: &Ctx,
    region: &str,
    asked: &Form,
    answer: &[u8],
) -> Result<Vec<u8>> {
    let Some((text, place)) =
        template_body(answer).filter(|_| asked.get("TemplateStage") != "Processed")
    else {
        return Ok(answer.into());
    };
    let mut source = provision::original(text.as_bytes(), emulator.secret());
    if source.is_none() && !asked.has("TemplateStage") && provision::prepared(text.as_bytes()) {
        // The caller may read this template: AWS has one permission for both stages. A
        // condition in it can be one that the emulator does not evaluate.
        let mut asked = asked.clone();
        asked.set("TemplateStage", "Original");
        let (original, status) = emulator.rest(
            ctx,
            region,
            "cloudformation",
            Method::POST,
            "/",
            Form::default(),
            Some(asked.encode().into_bytes()),
        )?;
        ensure!(
            status == 200,
            "cannot read the original template: HTTP {status}"
        );
        source = template_body(&original)
            .and_then(|(text, _)| provision::original(text.as_bytes(), emulator.secret()));
    }
    let Some(source) = source else {
        return Ok(answer.into());
    };
    let source = xml_text(&String::from_utf8_lossy(&source));
    Ok([
        &answer[..place.start],
        source.as_bytes(),
        &answer[place.end..],
    ]
    .concat())
}

impl Preparation {
    /// The template of a request that Tenka leaves as it is. An earlier policy can have
    /// prepared the template for this stack. A change set is read again when somebody
    /// executes it.
    pub(super) fn guarded(
        &self,
        ctx: &Ctx,
        caller: &Signer,
        region: &str,
        form: &Form,
    ) -> Result<Vec<u8>> {
        let guarded = self.guard_update(ctx, caller, region, form);
        if let Some(template) = guarded.map_err(invalid)? {
            return Ok(template);
        }
        if !matches!(form.get("Action"), "CreateStack" | "UpdateStack") {
            return Ok(Vec::new());
        }
        let (template, _) = self.emulator.named_template(ctx, caller, region, form)?;
        Ok(template)
    }

    /// Refuses an update that would undo what Tenka did for a stack. It returns the
    /// template of the request if it had to read it.
    fn guard_update(
        &self,
        ctx: &Ctx,
        caller: &Signer,
        region: &str,
        form: &Form,
    ) -> Result<Option<Vec<u8>>> {
        if !updates_stack(form) || !form.has("TemplateBody") && !form.has("TemplateURL") {
            return Ok(None);
        }
        let question = question("GetTemplate", form.get("StackName"));
        let present = self.emulator.present_template(ctx, region, &question)?;
        let managed = |present: &Vec<u8>| {
            provision::parse(present, region).is_ok_and(|template| template.managed())
        };
        let Some(present) = present.filter(managed) else {
            return Ok(None);
        };
        let (source, _) = self.emulator.named_template(ctx, caller, region, form)?;
        provision::parse(&source, region)
            .and_then(|mut template| template.succeed(&present, &[]))
            .map_err(told)?;
        Ok(Some(source))
    }
}

#[test]
fn only_the_text_of_the_template_changes_its_place() {
    let answer = "<R><TemplateBody>{&quot;a&quot;: &lt;1&gt;}</TemplateBody><X/></R>".as_bytes();
    let (text, place) = template_body(answer).unwrap();
    assert_eq!(text, r#"{"a": <1>}"#);
    assert_eq!(&answer[place.end..], b"</TemplateBody><X/></R>");
    assert_eq!(place.start, 17);
    for none in [
        "<R/>",
        "</TemplateBody><TemplateBody>",
        "<TemplateBody><a></TemplateBody>",
    ] {
        assert!(template_body(none.as_bytes()).is_none(), "{none}");
    }
}
