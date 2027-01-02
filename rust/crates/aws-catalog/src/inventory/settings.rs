//! Local settings only. Leave purchase, contact, connection, and delivery workflows unavailable.
use super::*;
use attach::{Checked, fault, generic};

pub(crate) const BUNDLES: &[Attachment] = &[
    (
        "appfabric.CreateAppBundle.check",
        Hook::Check(|fields| {
            if fields.contains_key("customerManagedKeyIdentifier") {
                return Err(fault(
                    "unimplemented",
                    "",
                    "Only locally managed bundles are supported.",
                ));
            }
            Ok(())
        }),
    ),
    // The ordinary delete transaction rejects bundles with dependent rows.
    ("appfabric.DeleteAppBundle", Hook::Handle(generic)),
];

pub(crate) const HEALTH: &[Attachment] = &[
    ("connecthealth.ListDomains", Hook::Handle(generic)),
    ("connecthealth.GetDomain", Hook::Handle(generic)),
    ("connecthealth.TagResource", Hook::Handle(domain_tags)),
    ("connecthealth.UntagResource", Hook::Handle(domain_tags)),
    (
        "connecthealth.ListTagsForResource",
        Hook::Handle(domain_tags),
    ),
    // The generated subscription declarations retain AuthorizeChain and AuthorizeParent.
    ("connecthealth.CreateSubscription", Hook::Handle(generic)),
    ("connecthealth.GetSubscription", Hook::Handle(generic)),
    ("connecthealth.ListSubscriptions", Hook::Handle(generic)),
    ("connecthealth.ActivateSubscription", Hook::Handle(generic)),
    (
        "connecthealth.DeactivateSubscription",
        Hook::Handle(generic),
    ),
    (
        "connecthealth.ActivateSubscription.record",
        Hook::Stored(subscription),
    ),
    (
        "connecthealth.DeactivateSubscription.record",
        Hook::Stored(subscription),
    ),
];

fn domain_tags(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    if text(q.input, "resourceArn")
        .split_once(":domain/")
        .is_some_and(|(_, below)| below.contains('/'))
    {
        return Err(Failure::from(crate::raw::Fault::invalid(
            "resourceArn: only a domain has tags.",
        ))
        .into());
    }
    generic(q, input, out)
}

fn subscription(
    q: &mut Lookup,
    _tx: &rusqlite::Transaction<'_>,
    row: &mut store::Row,
) -> Result<()> {
    let (status, field) = match q.call.name {
        "ActivateSubscription" => ("ACTIVE", "activatedAt"),
        "DeactivateSubscription" => ("INACTIVE", "deactivatedAt"),
        _ => return Err(attach::internal().into()),
    };
    if text(&row.document, "status") != status {
        let now = q
            .env
            .generated(&json!("$now"), row, None)
            .map_err(|_| attach::internal())?
            .ok_or_else(attach::internal)?;
        row.document
            .insert("status".into(), Raw::String(status.into()));
        row.document.insert(field.into(), now.clone());
        row.document.insert("lastUpdatedAt".into(), now);
    }
    Ok(())
}

fn station_tags(q: &mut Lookup, input: &Input, out: &mut Projection) -> Result<Fields> {
    let arn = text(q.input, "resourceArn");
    let Some((_, resource)) = arn
        .split_once(":config/tracking/")
        .or_else(|| arn.split_once(":mission-profile/"))
    else {
        return Err(fault(
            "unimplemented",
            "",
            "Only local tracking preferences and mission profiles support tags.",
        )
        .into());
    };
    if resource.is_empty() || resource.contains('/') {
        return Err(fault(
            "unimplemented",
            "",
            "Unsupported Ground Station tag target.",
        )
        .into());
    }
    generic(q, input, out)
}

pub(crate) const STATION: &[Attachment] = &[
    ("groundstation.TagResource", Hook::Handle(station_tags)),
    ("groundstation.UntagResource", Hook::Handle(station_tags)),
    (
        "groundstation.ListTagsForResource",
        Hook::Handle(station_tags),
    ),
    ("groundstation.CreateConfig.check", Hook::Check(config)),
    ("groundstation.UpdateConfig.check", Hook::Check(config)),
    (
        "groundstation.UpdateConfig.merged",
        Hook::Merged(|doc, input| {
            if text(doc, "configType") != text(input, "configType") {
                return Err(invalid_type());
            }
            Ok(())
        }),
    ),
    (
        "groundstation.CreateMissionProfile.check",
        Hook::Check(profile),
    ),
    (
        "groundstation.UpdateMissionProfile.check",
        Hook::Check(profile),
    ),
];

fn invalid_type() -> Failure {
    fault(
        "validation",
        "InvalidParameterException",
        "The config type must match the configuration data.",
    )
}

fn config(fields: &mut Fields) -> Checked {
    let Some(Raw::Object(data)) = fields.get("configData") else {
        return Err(invalid_type());
    };
    if data.len() != 1 {
        return Err(invalid_type());
    }
    if !data.contains_key("trackingConfig") {
        return Err(fault(
            "unimplemented",
            "",
            "Only the local tracking preference is supported.",
        ));
    }
    if fields.contains_key("configType") && text(fields, "configType") != "tracking" {
        return Err(invalid_type());
    }
    fields.insert("configType".into(), Raw::String("tracking".into()));
    Ok(())
}

fn profile(fields: &mut Fields) -> Checked {
    if fields.contains_key("streamsKmsKey") || fields.contains_key("streamsKmsRole") {
        return Err(fault(
            "unimplemented",
            "",
            "Only local mission metadata is supported.",
        ));
    }
    // The transaction checks the merged references against local stored rows.
    if let Some(Raw::String(arn)) = fields.get("trackingConfigArn")
        && !arn
            .split_once(":config/")
            .is_some_and(|(_, path)| path.starts_with("tracking/"))
    {
        return Err(fault(
            "validation",
            "InvalidParameterException",
            "trackingConfigArn must name a tracking config.",
        ));
    }
    Ok(())
}

// Check both new and retained edges before the ordinary reference lookup by ARN.
pub(crate) fn local_profile(row: &store::Row, account: &str) -> Checked {
    let prefix = format!(
        "arn:aws:groundstation:{}:{account}:config/tracking/",
        row.region
    );
    let doc = &row.document;
    if doc.contains_key("streamsKmsKey")
        || doc.contains_key("streamsKmsRole")
        || !text(doc, "trackingConfigArn").starts_with(&prefix)
        || crate::references::ref_values(doc, "dataflowEdges[][]")
            .iter()
            .any(|arn| !arn.starts_with(&prefix))
    {
        return Err(fault(
            "unimplemented",
            "",
            "Only local tracking preferences in this Region can be referenced.",
        ));
    }
    Ok(())
}
