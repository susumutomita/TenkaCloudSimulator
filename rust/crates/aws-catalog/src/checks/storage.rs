//! Local tape pool retention and EFS identifier preferences.
use super::{Check, Fault};
use crate::raw::Raw;

pub(super) const POOL: Check = Check {
    sites: &["storagegateway.CreateTapePool.check"],
    code: Some("InvalidGatewayRequestException"),
    run: |fields| {
        let locked = matches!(fields.get("RetentionLockType"), Some(Raw::String(kind)) if matches!(kind.as_str(), "COMPLIANCE" | "GOVERNANCE"));
        let positive = matches!(fields.get("RetentionLockTimeInDays"), Some(Raw::Number(days)) if days.parse::<i64>().is_ok_and(|n| n > 0));
        if locked != positive {
            return Err(Fault::invalid(
                "RetentionLockTimeInDays must be positive with, and only with, a COMPLIANCE or GOVERNANCE retention lock.",
            ));
        }
        Ok(())
    },
};

pub(super) const PREFERENCES: Check = Check {
    sites: &["efs.PutAccountPreferences.check"],
    code: Some("BadRequest"),
    run: |fields| {
        if !matches!(fields.get("ResourceIdType"), Some(Raw::String(kind)) if kind == "LONG_ID") {
            return Err(Fault::invalid(
                "Only LONG_ID is supported: the simulator always issues long identifiers.",
            ));
        }
        Ok(())
    },
};

fn invalid_tags(message: impl Into<String>) -> crate::value::Failure {
    let mut failure = crate::attach::fault("validation", "InvalidGatewayRequestException", message);
    failure.fields.insert(
        "error".into(),
        Raw::Object(super::Fields::from([(
            "errorCode".into(),
            Raw::String("InvalidParameters".into()),
        )])),
    );
    failure
}

fn control(value: &Raw) -> bool {
    match value {
        Raw::String(s) => s.chars().any(char::is_control),
        Raw::Array(items) => items.iter().any(control),
        Raw::Object(fields) => fields.values().any(control),
        _ => false,
    }
}

pub(crate) fn add_tags(input: &mut super::Fields) -> crate::attach::Checked {
    if input.values().any(control) {
        return Err(invalid_tags("Control characters are not accepted."));
    }
    let Some(Raw::Array(tags)) = input.get("Tags") else {
        return Err(invalid_tags("Tags are required."));
    };
    if tags.len() > crate::store::write::MAX_TAGS_PER_RESOURCE {
        return Err(invalid_tags("At most 50 tags can be assigned."));
    }
    let mut seen = std::collections::BTreeSet::new();
    for tag in tags {
        let Raw::Object(item) = tag else {
            return Err(invalid_tags("A tag must be an object."));
        };
        let key = crate::attach::text(item, "Key");
        if key
            .as_bytes()
            .get(..4)
            .is_some_and(|p| p.eq_ignore_ascii_case(b"aws:"))
        {
            return Err(invalid_tags("Tag keys can't start with aws:."));
        }
        if !seen.insert(key) {
            return Err(invalid_tags(format!("Tag key {key} is repeated.")));
        }
    }
    Ok(())
}
