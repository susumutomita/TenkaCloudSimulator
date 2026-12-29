//! Checks run after modeled input decoding. UpdateChannel checks the merged
//! resource so a retained input type participates in the same validation.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
};

pub(super) fn chime_no_tags(input: &Fields) -> Result<(), Fault> {
    if input.contains_key("Tags") {
        return Err(Fault::invalid(
            "Tags are not supported here: the shared Amazon Chime SDK tag operations are served by the voice model only.",
        ));
    }
    Ok(())
}

pub(super) fn app_mesh_virtual_service(input: &Fields) -> Result<(), Fault> {
    if let Some(Raw::Object(spec)) = input.get("spec")
        && !matches!(spec.get("provider"), None | Some(Raw::Null))
    {
        return Err(Fault::invalid(
            "The simulator does not support virtual service providers; create the virtual service without spec.provider.",
        ));
    }
    Ok(())
}

pub(super) fn emr_serverless_image_scope(input: &Fields) -> Result<(), Fault> {
    if input.contains_key("imageConfiguration")
        && let Some(Raw::Object(workers)) = input.get("workerTypeSpecifications")
        && workers.values().any(
            |worker| matches!(worker, Raw::Object(spec) if spec.contains_key("imageConfiguration")),
        )
    {
        return Err(Fault::invalid(
            "Specify imageConfiguration for all workers or per worker type, not both in the same request.",
        ));
    }
    Ok(())
}

pub(super) fn media_package_v2_channel(input: &Fields) -> Result<(), Fault> {
    if matches!(input.get("InputType"), Some(Raw::String(kind)) if kind == "CMAF") {
        return Ok(());
    }
    for (name, flag) in [
        ("InputSwitchConfiguration", "MQCSInputSwitching"),
        ("OutputHeaderConfiguration", "PublishMQCS"),
    ] {
        if let Some(Raw::Object(config)) = input.get(name)
            && config.get(flag) == Some(&Raw::Bool(true))
        {
            return Err(Fault::invalid(
                "MQCSInputSwitching and PublishMQCS are valid only when InputType is CMAF.",
            ));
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
    fn chime_rejects_even_empty_tags_by_presence() {
        chime_no_tags(&fields(r#"{"Name":"a"}"#)).unwrap();
        for input in [r#"{"Tags":[]}"#, r#"{"Tags":null}"#] {
            let err = chime_no_tags(&fields(input)).unwrap_err();
            assert_eq!(err.kind, "validation");
            assert_eq!(
                err.message,
                "Tags are not supported here: the shared Amazon Chime SDK tag operations are served by the voice model only."
            );
        }
    }

    #[test]
    fn app_mesh_provider_is_optional_but_not_implemented() {
        for input in ["{}", r#"{"spec":{}}"#, r#"{"spec":{"provider":null}}"#] {
            app_mesh_virtual_service(&fields(input)).unwrap();
        }
        for input in [
            r#"{"spec":{"provider":{}}}"#,
            r#"{"spec":{"provider":{"virtualNode":{"virtualNodeName":"web"}}}}"#,
        ] {
            let err = app_mesh_virtual_service(&fields(input)).unwrap_err();
            assert_eq!(err.kind, "validation");
            assert_eq!(
                err.message,
                "The simulator does not support virtual service providers; create the virtual service without spec.provider."
            );
        }
    }

    #[test]
    fn emr_rejects_overlapping_scopes_in_one_request_only() {
        for input in [
            r#"{"imageConfiguration":{},"workerTypeSpecifications":{"Driver":{}}}"#,
            r#"{"workerTypeSpecifications":{"Driver":{"imageConfiguration":{}},"Executor":{"imageConfiguration":{}}}}"#,
        ] {
            emr_serverless_image_scope(&fields(input)).unwrap();
        }
        let err=emr_serverless_image_scope(&fields(
            r#"{"imageConfiguration":{},"workerTypeSpecifications":{"Driver":{},"Executor":{"imageConfiguration":{}}}}"#,
        )).unwrap_err();
        assert_eq!(err.kind, "validation");
        assert_eq!(
            err.message,
            "Specify imageConfiguration for all workers or per worker type, not both in the same request."
        );
    }

    #[test]
    fn channel_requires_cmaf_only_for_enabled_switching_or_publishing() {
        for input in [
            "{}",
            r#"{"InputSwitchConfiguration":{"MQCSInputSwitching":false}}"#,
            r#"{"InputType":"HLS","OutputHeaderConfiguration":{"PublishMQCS":false}}"#,
            r#"{"InputType":"CMAF","InputSwitchConfiguration":{"MQCSInputSwitching":true},"OutputHeaderConfiguration":{"PublishMQCS":true}}"#,
        ] {
            media_package_v2_channel(&fields(input)).unwrap();
        }
        for input in [
            r#"{"InputType":"HLS","InputSwitchConfiguration":{"MQCSInputSwitching":true}}"#,
            r#"{"OutputHeaderConfiguration":{"PublishMQCS":true}}"#,
        ] {
            let err = media_package_v2_channel(&fields(input)).unwrap_err();
            assert_eq!(err.kind, "validation");
            assert_eq!(
                err.message,
                "MQCSInputSwitching and PublishMQCS are valid only when InputType is CMAF."
            );
        }
    }

    #[cfg(feature = "all-services")]
    #[test]
    fn validation_faults_select_the_declared_exception() {
        for (model, op, expected) in [
            (
                "chime-sdk-media-pipelines",
                "CreateMediaInsightsPipelineConfiguration",
                "BadRequestException",
            ),
            ("appmesh", "CreateVirtualService", "BadRequestException"),
            ("appmesh", "UpdateVirtualService", "BadRequestException"),
            ("emr-serverless", "CreateApplication", "ValidationException"),
            ("emr-serverless", "UpdateApplication", "ValidationException"),
            ("mediapackagev2", "CreateChannel", "ValidationException"),
            ("mediapackagev2", "UpdateChannel", "ValidationException"),
        ] {
            let service = crate::load(model).unwrap();
            let (code, status, _) =
                crate::failure::mapped(&service, op, &Fault::invalid("test"), None);
            assert_eq!(code, expected, "{model} {op}");
            assert_eq!(status, 400, "{model} {op}");
        }
    }
}
