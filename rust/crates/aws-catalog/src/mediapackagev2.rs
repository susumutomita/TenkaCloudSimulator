//! MediaPackage v2 checks the create input and the complete channel after an update.
use crate::{
    Service,
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use serde_json::Value;

pub(crate) fn handles(service: &Service, operation: &str, spec: &Value) -> bool {
    if service.definition().model != "mediapackagev2" || spec["Resource"] != "channel" {
        return false;
    }
    let (field, callback) = match operation {
        "CreateChannel" if spec["Kind"] == "create" => {
            ("Check", "mediapackagev2.CreateChannel.check")
        }
        "UpdateChannel" if spec["Kind"] == "update" => {
            ("Merged", "mediapackagev2.UpdateChannel.merged")
        }
        _ => return false,
    };
    spec[field] == callback
        && spec.as_object().is_some_and(|fields| {
            fields
                .iter()
                .all(|(key, v)| key == field || !service.is_callback(v))
        })
}

pub(crate) fn validate(channel: &Fields) -> Result<(), Failure> {
    if matches!(channel.get("InputType"), Some(Raw::String(kind)) if kind == "CMAF") {
        return Ok(());
    }
    for (name, flag) in [
        ("InputSwitchConfiguration", "MQCSInputSwitching"),
        ("OutputHeaderConfiguration", "PublishMQCS"),
    ] {
        if let Some(Raw::Object(config)) = channel.get(name)
            && config.get(flag) == Some(&Raw::Bool(true))
        {
            return Err(Fault::invalid(
                "MQCSInputSwitching and PublishMQCS are valid only when InputType is CMAF.",
            )
            .into());
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn fields(json: &str) -> Fields {
        crate::raw::json_object(json.as_bytes()).unwrap()
    }

    #[test]
    fn channel_requires_cmaf_only_for_enabled_switching_or_publishing() {
        for input in [
            "{}",
            r#"{"InputSwitchConfiguration":{"MQCSInputSwitching":false}}"#,
            r#"{"InputType":"HLS","OutputHeaderConfiguration":{"PublishMQCS":false}}"#,
            r#"{"InputType":"CMAF","InputSwitchConfiguration":{"MQCSInputSwitching":true},"OutputHeaderConfiguration":{"PublishMQCS":true}}"#,
        ] {
            validate(&fields(input)).unwrap();
        }
        for input in [
            r#"{"InputType":"HLS","InputSwitchConfiguration":{"MQCSInputSwitching":true}}"#,
            r#"{"OutputHeaderConfiguration":{"PublishMQCS":true}}"#,
        ] {
            let err = validate(&fields(input)).unwrap_err();
            assert_eq!(err.fault.kind, "validation");
            assert_eq!(
                err.fault.message,
                "MQCSInputSwitching and PublishMQCS are valid only when InputType is CMAF."
            );
        }
    }
}
