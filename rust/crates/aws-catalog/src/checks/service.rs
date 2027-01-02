//! Checks run after modeled input decoding.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
};

pub(super) fn datazone_project(input: &mut Fields) -> Result<(), Fault> {
    for field in [
        "domainUnitId",
        "projectProfileId",
        "projectProfileVersion",
        "glossaryTerms",
        "resourceTags",
        "userParameters",
        "environmentDeploymentDetails",
    ] {
        if input.contains_key(field) {
            return Err(Fault::invalid(format!(
                "{field} is not supported by the simulator."
            )));
        }
    }
    Ok(())
}

pub(super) fn image_inventory(input: &mut Fields) -> Result<(), Fault> {
    if matches!(input.get("owner"),Some(Raw::String(owner)) if owner!="Self") {
        return Err(Fault::invalid(
            "Only owner Self is supported: the simulator has no Amazon, shared, third-party or Marketplace resources.",
        ));
    }
    if input.contains_key("filters") {
        return Err(Fault::invalid(
            "filters is not supported by the simulator: list filters are not implemented",
        ));
    }
    Ok(())
}

pub(crate) fn location_pricing(input: &mut Fields) -> Result<(), Fault> {
    if let Some(Raw::Object(config)) = input.get_mut("DataSourceConfiguration")
        && matches!(config.get("IntendedUse"), None | Some(Raw::Null))
    {
        config.insert("IntendedUse".into(), Raw::String("SingleUse".into()));
    }
    if input.contains_key("PricingPlan")
        && crate::attach::text(input, "PricingPlan") != "RequestBasedUsage"
    {
        return Err(Fault::invalid(
            "PricingPlan is no longer used; the only allowed value is RequestBasedUsage.",
        ));
    }
    Ok(())
}

pub(super) fn location_provider(input: &mut Fields) -> Result<(), Fault> {
    location_pricing(input)?;
    match crate::attach::text(input, "DataSource") {
        "Esri" | "Grab" | "Here" => Ok(()),
        _ => Err(Fault::invalid("DataSource must be Esri, Grab or Here.")),
    }
}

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

pub(super) fn comprehend_tags(input: &mut Fields) -> Result<(), Fault> {
    tag_prefix(
        input,
        "Tag keys must not start with aws:, which is reserved.",
    )
}

pub(super) fn wireless_tags(input: &mut Fields) -> Result<(), Fault> {
    tag_prefix(
        input,
        "Tag keys must not start with the reserved prefix aws:.",
    )
}

fn tag_prefix(input: &Fields, message: &'static str) -> Result<(), Fault> {
    if let Some(Raw::Array(tags)) = input.get("Tags") {
        for tag in tags {
            if let Raw::Object(pair) = tag
                && crate::attach::text(pair, "Key")
                    .get(..4)
                    .is_some_and(|p| p.eq_ignore_ascii_case("aws:"))
            {
                return Err(Fault::invalid(message));
            }
        }
    }
    Ok(())
}

pub(super) fn space_arn(input: &mut Fields) -> Result<(), Fault> {
    static ARN: std::sync::LazyLock<regex::Regex> = std::sync::LazyLock::new(|| {
        regex::Regex::new(r"\Aarn:[a-z-]+:repostspace:[a-z0-9-]*:[0-9]{12}:space/[^/]+\z").unwrap()
    });
    if !ARN.is_match(crate::attach::text(input, "resourceArn")) {
        return Err(Fault::invalid("Only the ARN of a space can be tagged."));
    }
    Ok(())
}

pub(super) fn collection_arn(input: &mut Fields) -> Result<(), Fault> {
    if crate::attach::text(input, "ResourceArn").contains("/face/") {
        return Err(Fault::invalid("A face cannot be tagged."));
    }
    Ok(())
}

pub(super) fn workspace_no_tags(input: &mut Fields) -> Result<(), Fault> {
    if matches!(input.get("Tags"), Some(Raw::Array(tags)) if !tags.is_empty()) {
        return Err(Fault::invalid(
            "The simulator does not implement the WorkSpaces tag APIs, so tags cannot be stored.",
        ));
    }
    input.remove("Tags");
    Ok(())
}

// Match Go's ParseIP/ParseCIDR followed by To4, including IPv4-mapped IPv6.
// This validates the stored text only.
fn ipv4_rule(value: &str) -> bool {
    let (address, prefix) = value
        .split_once('/')
        .map_or((value, None), |(ip, bits)| (ip, Some(bits)));
    let max = match address.parse::<std::net::IpAddr>() {
        Ok(std::net::IpAddr::V4(_)) => 32,
        Ok(std::net::IpAddr::V6(ip)) if ip.to_ipv4_mapped().is_some() => 128,
        _ => return false,
    };
    prefix.is_none_or(|s| {
        s.bytes().all(|b| b.is_ascii_digit()) && s.parse::<u8>().is_ok_and(|bits| bits <= max)
    })
}

pub(super) fn workspace_rules(input: &mut Fields) -> Result<(), Fault> {
    workspace_no_tags(input)?;
    if let Some(Raw::Array(rules)) = input.get("UserRules") {
        for rule in rules {
            if !matches!(rule, Raw::Object(fields) if ipv4_rule(crate::attach::text(fields, "ipRule")))
            {
                return Err(Fault::invalid(
                    "Each IP rule must be an IPv4 address or CIDR range.",
                ));
            }
        }
    }
    Ok(())
}

// These four requests carry only scalar values, tag keys, or the tag map.
pub(super) fn thin_client_metadata(input: &mut Fields) -> Result<(), Fault> {
    fn clean(value: &Raw, at: &str) -> Result<(), Fault> {
        let invalid = || Fault::invalid(format!("{at} must not contain the character U+0000."));
        match value {
            Raw::String(text) if text.contains('\0') => return Err(invalid()),
            Raw::Array(values) => {
                for item in values {
                    clean(item, at)?;
                }
            }
            Raw::Object(fields) => {
                for (key, item) in fields {
                    if key.contains('\0') {
                        return Err(invalid());
                    }
                    clean(item, &format!("{at}.{key}"))?;
                }
            }
            _ => {}
        }
        Ok(())
    }
    for (key, value) in input.iter() {
        clean(value, key)?;
    }
    if let Some(Raw::Object(tags)) = input.get("tags")
        && tags.keys().any(|key| key.starts_with("aws:"))
    {
        return Err(Fault::invalid(
            "Tag keys that begin with aws: are reserved for AWS use.",
        ));
    }
    Ok(())
}

pub(super) fn trail_create(input: &mut Fields) -> crate::attach::Checked {
    let valid = matches!(input.get("Name"), Some(Raw::String(name))
        if (3..=128).contains(&name.len())
        && name.split(['.', '_', '-']).all(|part| !part.is_empty() && part.bytes().all(|b| b.is_ascii_alphanumeric()))
        && name.parse::<std::net::Ipv4Addr>().is_err());
    if !valid {
        return Err(crate::attach::refuse(
            "InvalidTrailNameException",
            "Trail names have 3-128 ASCII letters, digits, periods, underscores or dashes, start and end with a letter or digit, have no adjacent symbols and are not IP addresses.",
        ));
    }
    no_organization_trail(input)
}

pub(super) fn no_organization_trail(input: &mut Fields) -> crate::attach::Checked {
    if matches!(input.get("IsOrganizationTrail"), Some(Raw::Bool(true))) {
        return Err(crate::attach::refuse(
            "OrganizationsNotInUseException",
            "The simulator account is not a member of an organization, so organization trails are not available.",
        ));
    }
    Ok(())
}

pub(super) fn kinesis_capacity(input: &Fields) -> Result<(), Fault> {
    let on_demand = matches!(input.get("StreamModeDetails"), Some(Raw::Object(details))
        if matches!(details.get("StreamMode"), Some(Raw::String(mode)) if mode == "ON_DEMAND"));
    match (on_demand, input.contains_key("ShardCount")) {
        (true, true) => Err(Fault::invalid(
            "ShardCount is not accepted for an ON_DEMAND stream.",
        )),
        (false, false) => Err(Fault::invalid(
            "Specify ShardCount for a provisioned stream or StreamModeDetails ON_DEMAND.",
        )),
        _ => Ok(()),
    }
}

pub(super) fn kinesis_stream(input: &mut Fields) -> Result<(), Fault> {
    if let Some(Raw::String(arn)) = input.get("StreamARN") {
        if let Some(Raw::String(name)) = input.get("StreamName")
            && !arn.ends_with(&format!(":stream/{name}"))
        {
            return Err(Fault::invalid(
                "StreamName and StreamARN must identify the same stream.",
            ));
        }
        let arn = arn.clone();
        input.remove("StreamARN");
        input.insert("StreamName".into(), Raw::String(arn));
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
