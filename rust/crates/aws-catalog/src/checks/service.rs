//! Checks run after modeled input decoding.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
};

pub(super) fn appflow_taggable(input: &Fields) -> Result<(), Fault> {
    if let Some(Raw::String(arn)) = input.get("resourceArn")
        && arn
            .splitn(6, ':')
            .nth(5)
            .is_some_and(|resource| resource.starts_with("connectorprofile/"))
    {
        return Err(Fault::invalid("A connector profile cannot be tagged."));
    }
    Ok(())
}

pub(super) fn allow_list(input: &Fields) -> Result<(), Fault> {
    if let Some(Raw::Object(criteria)) = input.get("criteria") {
        if criteria.contains_key("s3WordsList") {
            return Err(Fault::invalid(
                "Allow lists that read an Amazon S3 words list are not supported by the simulator; use regex criteria.",
            ));
        }
        if criteria.contains_key("regex") {
            return Ok(());
        }
    }
    Err(Fault::invalid("Allow list criteria need a regex."))
}

pub(super) fn findings_filter(input: &Fields) -> Result<(), Fault> {
    if let Some(Raw::String(name)) = input.get("name")
        && !(3..=64).contains(&name.chars().count())
    {
        return Err(Fault::invalid(
            "A findings filter name must contain 3-64 characters.",
        ));
    }
    if let Some(Raw::String(description)) = input.get("description")
        && description.chars().count() > 512
    {
        return Err(Fault::invalid(
            "A findings filter description can contain at most 512 characters.",
        ));
    }
    Ok(())
}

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
    fn macie_checks_regex_lists_and_counts_unicode_characters() {
        assert!(allow_list(&fields(r#"{"criteria":{"regex":"TEST"}}"#)).is_ok());
        assert!(allow_list(&fields(r#"{"criteria":{"s3WordsList":{},"regex":"TEST"}}"#)).is_err());
        assert!(allow_list(&fields(r#"{"criteria":{}}"#)).is_err());
        assert!(findings_filter(&fields(r#"{"name":"日本"}"#)).is_err());
        assert!(findings_filter(&fields(r#"{"name":"日本語"}"#)).is_ok());
        for (key, max) in [("name", 64), ("description", 512)] {
            let input = |n| Fields::from([(key.into(), Raw::String("字".repeat(n)))]);
            assert!(findings_filter(&input(max)).is_ok());
            assert!(findings_filter(&input(max + 1)).is_err());
        }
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
