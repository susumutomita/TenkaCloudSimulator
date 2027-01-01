//! Checks run after modeled input decoding.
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
