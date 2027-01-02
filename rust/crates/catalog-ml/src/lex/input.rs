//! Keep the DRAFT vocabulary limited to plain, inert definitions.
use super::*;
use tenka_sim_aws_catalog::attach::Checked;

fn only(path: &str, v: &Value, allowed: &[&str]) -> Checked {
    if let Some(key) = v
        .as_object()
        .and_then(|m| m.keys().find(|k| !allowed.contains(&k.as_str())))
    {
        return Err(invalid(format!(
            "{path}.{key} is not supported by the simulator."
        )));
    }
    Ok(())
}
fn clean(path: &str, s: &str) -> Checked {
    if s.chars().any(char::is_control) {
        return Err(invalid(format!(
            "{path} must not contain control characters."
        )));
    }
    Ok(())
}
fn message(path: &str, v: &Value) -> Checked {
    let [group] = list(&v["messageGroups"]) else {
        return Err(invalid(format!(
            "{path} must hold exactly one message group: the simulator does not choose among several."
        )));
    };
    if !list(&group["variations"]).is_empty() {
        return Err(invalid(format!(
            "{path}: message variations are not supported by the simulator."
        )));
    }
    let message = &group["message"];
    if only(path, message, &["plainTextMessage"]).is_err() {
        return Err(invalid(format!(
            "{path}: only plainTextMessage messages are supported by the simulator."
        )));
    }
    let s = text(&message["plainTextMessage"]["value"]);
    if s.is_empty() {
        return Err(invalid(format!("{path} needs a plainTextMessage.")));
    }
    clean(path, s)
}
fn sample(s: &str) -> Checked {
    if s.trim().is_empty() || s.chars().count() > 500 {
        return Err(invalid("A sample utterance holds 1 to 500 characters."));
    }
    clean("sampleUtterances", s)?;
    let unbalanced = || invalid(format!("Sample utterance {s:?} has unbalanced braces."));
    let mut rest = s;
    while let Some((before, after)) = rest.split_once('{') {
        let (name, tail) = after.split_once('}').ok_or_else(unbalanced)?;
        if before.contains('}') || name.contains('{') {
            return Err(unbalanced());
        }
        let mut count = 0;
        let mut separator = true;
        for c in name.chars() {
            if c.is_ascii_alphanumeric() {
                count += 1;
                separator = false;
            } else if matches!(c, '_' | '-') && !separator {
                separator = true;
            } else {
                count = 101;
                break;
            }
        }
        if !(1..=100).contains(&count) {
            return Err(invalid(format!(
                "Sample utterance {s:?} names an invalid slot {{{name}}}."
            )));
        }
        rest = tail;
    }
    if rest.contains('}') {
        return Err(unbalanced());
    }
    Ok(())
}
fn intent(d: &Value) -> Checked {
    for key in [
        "parentIntentSignature",
        "intentConfirmationSetting",
        "kendraConfiguration",
        "initialResponseSetting",
        "qnAIntentConfiguration",
        "qInConnectIntentConfiguration",
    ] {
        if d.get(key).is_some() {
            return Err(invalid(format!(
                "{key} is not supported by the simulator: it needs a confirmation, context, search or generative engine the simulator does not have."
            )));
        }
    }
    for key in ["inputContexts", "outputContexts"] {
        if !list(&d[key]).is_empty() {
            return Err(invalid(format!(
                "{key} is not supported by the simulator: contexts are not tracked."
            )));
        }
    }
    for key in ["dialogCodeHook", "fulfillmentCodeHook"] {
        if d[key]["enabled"] == true {
            return Err(invalid(format!(
                "{key}.enabled must be false: the simulator invokes no Lambda function."
            )));
        }
        only(key, &d[key], &["enabled"])?;
    }
    let closing = &d["intentClosingSetting"];
    only(
        "intentClosingSetting",
        closing,
        &["closingResponse", "active"],
    )?;
    if let Some(response) = closing.get("closingResponse") {
        let path = "intentClosingSetting.closingResponse";
        only(path, response, &["messageGroups", "allowInterrupt"])?;
        message(path, response)?;
    }
    clean("intentDisplayName", text(&d["intentDisplayName"]))?;
    let samples = list(&d["sampleUtterances"]);
    if samples.len() > 1500 {
        return Err(quota("An intent holds at most 1500 sample utterances."));
    }
    for v in samples {
        sample(text(&v["utterance"]))?;
    }
    Ok(())
}
fn slot_type(d: &Value) -> Checked {
    let values = list(&d["slotTypeValues"]);
    if values.is_empty() {
        return Err(invalid(
            "A custom slot type needs slotTypeValues: the simulator resolves slot values only from them.",
        ));
    }
    for entry in values {
        for v in std::iter::once(&entry["sampleValue"]).chain(list(&entry["synonyms"])) {
            let s = text(&v["value"]);
            if s.trim().is_empty() || s.chars().count() > 500 {
                return Err(invalid("A slot type value holds 1 to 500 characters."));
            }
            clean("slotTypeValues", s)?;
        }
    }
    let setting = &d["valueSelectionSetting"];
    only("valueSelectionSetting", setting, &["resolutionStrategy"])?;
    if setting["resolutionStrategy"] == "Concatenation" {
        return Err(invalid(
            "valueSelectionSetting.resolutionStrategy Concatenation is not supported by the simulator.",
        ));
    }
    Ok(())
}
fn slot(d: &Value) -> Checked {
    if d["multipleValuesSetting"]["allowMultipleValues"] == true {
        return Err(invalid(
            "multipleValuesSetting.allowMultipleValues is not supported by the simulator.",
        ));
    }
    let ty = text(&d["slotTypeId"]);
    if ty.is_empty() {
        return Err(invalid(
            "slotTypeId is required: the simulator resolves values only through a slot type.",
        ));
    }
    if ty.starts_with("AMAZON.") && ty != "AMAZON.Number" {
        return Err(invalid(format!(
            "Built-in slot type {ty} is not supported by the simulator; use AMAZON.Number or a custom slot type."
        )));
    }
    let setting = &d["valueElicitationSetting"];
    only(
        "valueElicitationSetting",
        setting,
        &["slotConstraint", "promptSpecification"],
    )?;
    if let Some(prompt) = setting.get("promptSpecification") {
        let path = "valueElicitationSetting.promptSpecification";
        only(
            path,
            prompt,
            &[
                "messageGroups",
                "maxRetries",
                "allowInterrupt",
                "messageSelectionStrategy",
            ],
        )?;
        message(path, prompt)?;
    } else if setting["slotConstraint"] == "Required" {
        return Err(invalid(
            "A required slot needs valueElicitationSetting.promptSpecification.",
        ));
    }
    Ok(())
}
pub(super) fn check(fields: &mut Fields) -> Checked {
    let d = attach::plain(fields).map_err(attach::refusal)?;
    for key in [
        "obfuscationSetting",
        "subSlotSetting",
        "parentSlotTypeSignature",
        "externalSourceSetting",
        "compositeSlotTypeSetting",
    ] {
        if d.get(key).is_some() {
            return Err(invalid(format!("{key} is not supported by the simulator.")));
        }
    }
    clean("description", text(&d["description"]))?;
    if d.get("slotTypeName").is_some() {
        slot_type(&d)
    } else if d.get("slotName").is_some() {
        slot(&d)
    } else {
        intent(&d)
    }
}
