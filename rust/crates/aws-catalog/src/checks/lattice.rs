//! Local VPC Lattice service network metadata. No association or traffic hooks.
use super::{Failure, Fault, Fields};
use crate::raw::Raw;
use regex::Regex;
use std::sync::LazyLock;

fn invalid(message: impl Into<String>) -> Failure {
    Failure {
        fault: Fault::invalid(message),
        code: Some("ValidationException".into()),
        fields: Fields::new(),
    }
}

pub(super) fn service_network(input: &Fields) -> Result<(), Failure> {
    // latticeNameRule has no reserved identifier prefix for service networks.
    static NAME: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"\A[a-z0-9]+(?:-[a-z0-9]+)*\z").unwrap());
    if !matches!(input.get("name"), Some(Raw::String(name)) if NAME.is_match(name)) {
        return Err(invalid(
            "The name must use a-z, 0-9 and hyphens, must not start or end with a hyphen or hold two hyphens in a row, and must not start with the identifier prefix of its resource type.",
        ));
    }
    validate_text(input)
}

pub(crate) fn validate_text(input: &Fields) -> Result<(), Failure> {
    for key in ["clientToken", "customDomainName"] {
        if matches!(input.get(key), Some(Raw::String(s)) if s.chars().any(char::is_control)) {
            return Err(invalid(format!(
                "{key} must not contain control characters."
            )));
        }
    }
    if let Some(Raw::Object(tags)) = input.get("tags") {
        static TAG: LazyLock<Regex> =
            LazyLock::new(|| Regex::new(r"\A[\p{L}\p{Nd}\p{Z}_.:/=+@-]*\z").unwrap());
        for (key, value) in tags {
            if key.starts_with("aws:")
                || !TAG.is_match(key)
                || !matches!(value, Raw::String(s) if TAG.is_match(s))
            {
                return Err(invalid(
                    "Tag keys and values use Unicode letters, digits, white space and _ . : / = + - @, and a key must not begin with aws:.",
                ));
            }
        }
    }
    Ok(())
}

#[cfg(all(test, any(feature = "service-vpc-lattice", feature = "all-services")))]
#[test]
fn service_network_metadata_only() {
    let service = crate::load("vpc-lattice").unwrap();
    for name in [
        "CreateServiceNetwork",
        "GetServiceNetwork",
        "ListServiceNetworks",
    ] {
        assert!(super::supported(&service, name), "{name}");
    }
    assert!(!super::supported(&service, "CreateService"));
    assert!(!super::supported(&service, "DeleteServiceNetwork"));
    let fields = crate::raw::json_object(
        r#"{"name":"sn-demo-1","tags":{"部署":"開発 1","team":"ops@example.test"}}"#.as_bytes(),
    )
    .unwrap();
    let crate::Route::Declared { spec, .. } = service.route("CreateServiceNetwork") else {
        panic!()
    };
    super::validator(&service, spec).unwrap()(&fields).unwrap();
}

// Match latticeFault: the tagged ARN supplies the type, including the
// nested type for a four-part path such as service/<id>/listener/<id>.
pub(super) fn missing_tag_details(arn: &str, account: &str, error: &mut Failure) {
    let resource = arn
        .split_once(&format!(":{account}:"))
        .map_or("", |(_, path)| path);
    let parts: Vec<_> = resource.splitn(5, '/').collect();
    let kind = match parts.as_slice() {
        [_, _, child, _] => *child,
        _ => parts[0],
    };
    error
        .fields
        .insert("resourceId".into(), Raw::String(arn.into()));
    error
        .fields
        .insert("resourceType".into(), Raw::String(kind.into()));
}

// Creation has no stored row yet. Go reports the submitted name on these faults.
pub(super) fn create_details(input: &Fields, error: &mut Failure) {
    if error.fields.is_empty()
        && matches!(error.fault.kind.as_str(), "conflict" | "limit")
        && let Some(Raw::String(name)) = input.get("name")
    {
        error
            .fields
            .insert("resourceId".into(), Raw::String(name.clone()));
        error
            .fields
            .insert("resourceType".into(), Raw::String("servicenetwork".into()));
    }
}

#[test]
fn create_conflict_and_limit_identify_the_requested_network() {
    let input = crate::raw::json_object(br#"{"name":"local-one"}"#).unwrap();
    for kind in ["conflict", "limit"] {
        let mut error: Failure = Fault {
            kind: kind.into(),
            message: String::new(),
        }
        .into();
        create_details(&input, &mut error);
        assert!(matches!(error.fields.get("resourceId"), Some(Raw::String(v)) if v=="local-one"));
        assert!(
            matches!(error.fields.get("resourceType"), Some(Raw::String(v)) if v=="servicenetwork")
        );
    }
}
