//! Local fleet, stack, application and app block metadata checks.
use super::{Failure, Fault, Fields, Value};
use crate::raw::Raw;
use std::sync::LazyLock;

pub(crate) fn tag_spec(model: &str, spec: &Value) -> bool {
    model == "appstream"
        && spec["Name"] == "TagResource"
        && spec["Kind"] == "tag"
        && spec["Lookup"] == "ResourceArn"
        && spec["Check"] == "appstream.TagResource.check"
        && spec.as_object().is_some_and(|m| m.len() == 4)
}

fn clean(text: &str) -> bool {
    !text
        .chars()
        .any(|c| c.is_control() && !matches!(c, '\t' | '\r' | '\n'))
}

fn valid(value: &Raw) -> bool {
    match value {
        Raw::String(text) => clean(text),
        Raw::Array(items) => items.iter().all(valid),
        Raw::Object(fields) => valid_fields(fields),
        _ => true,
    }
}

fn valid_fields(fields: &Fields) -> bool {
    fields.iter().all(|(key, value)| clean(key) && valid(value))
}

pub(super) fn tags(fields: &Fields) -> Result<(), Failure> {
    let invalid = |message: &str| Failure {
        fields: Fields::new(),
        fault: Fault::invalid(message),
        code: Some("InvalidParameterCombinationException".into()),
    };
    if !valid_fields(fields) {
        return Err(invalid("Text members must not contain control characters."));
    }
    // Go's appStreamTags applies the character class after the first rune.
    static SUFFIX: LazyLock<regex::Regex> = LazyLock::new(|| {
        regex::Regex::new(r"\A[\p{L}\p{Z}\p{N}_.:/=+\-@]*\z").expect("AppStream tag suffix")
    });
    if let Some(Raw::Object(tags)) = fields.get("Tags") {
        for key in tags.keys() {
            let mut chars = key.chars();
            if key.starts_with("aws:") || chars.next().is_none() || !SUFFIX.is_match(chars.as_str())
            {
                return Err(invalid(
                    "Tag keys must not start with aws: and may contain only letters, numbers, spaces and _ . : / = + - @.",
                ));
            }
        }
    }
    Ok(())
}

pub(crate) const HOOKS: &[crate::attach::Attachment] = &[
    (
        "appstream.UpdateFleet.handle",
        crate::attach::Hook::Handle(update_fleet),
    ),
    (
        "appstream.DeleteStack.checkDelete",
        crate::attach::Hook::Stored(unassociated),
    ),
    (
        "appstream.DeleteFleet.checkDelete",
        crate::attach::Hook::Stored(unassociated),
    ),
    (
        "appstream.CreateApplication.check",
        crate::attach::Hook::Check(|fields| tags(fields)),
    ),
    (
        "appstream.CreateAppBlock.check",
        crate::attach::Hook::Check(block),
    ),
];

// Validate the metadata only. The catalog never reads the referenced objects.
fn block(fields: &mut Fields) -> crate::attach::Checked {
    tags(fields)?;
    if crate::attach::text(fields, "PackagingType") == "APPSTREAM2" {
        return Ok(());
    }
    if !fields.contains_key("SetupScriptDetails") {
        return Err(crate::attach::fault(
            "validation",
            "InvalidParameterCombinationException",
            "SetupScriptDetails must be provided for the CUSTOM packaging type.",
        ));
    }
    if fields.contains_key("PostSetupScriptDetails") {
        return Err(crate::attach::fault(
            "validation",
            "ValidationException",
            "PostSetupScriptDetails requires the APPSTREAM2 packaging type.",
        ));
    }
    Ok(())
}

// The association tables cascade on delete. Check them in the same write
// transaction as removal, before a cascade could silently detach anything.
fn unassociated(
    _: &mut crate::lookup::Lookup<'_, '_, '_, '_>,
    tx: &rusqlite::Transaction<'_>,
    row: &mut crate::store::Row,
) -> crate::references::Result<()> {
    let exists = |sql: &str| {
        tx.query_row(sql, [&row.arn], |r| r.get::<_, bool>(0))
            .map_err(crate::store::Error::from)
    };
    if exists("SELECT EXISTS(SELECT 1 FROM aws_appstream_fleet_stacks WHERE fleet=?1 OR stack=?1)")?
    {
        return Err(crate::attach::fault(
            "dependents",
            "ResourceInUseException",
            format!(
                "The {} {} is associated; disassociate the fleet and stack first.",
                row.kind, row.name
            ),
        )
        .into());
    }
    // Only empty stacks and stopped fleets are local metadata operations.
    if (row.kind == "stack"
        && exists("SELECT EXISTS(SELECT 1 FROM aws_appstream_user_stacks WHERE stack=?)")?)
        || (row.kind == "fleet" && !empty_fleet(&row.document))
    {
        return Err(Failure::from(Fault {
            kind: "unimplemented".into(),
            message: "Only unassigned stacks and empty stopped Elastic fleets can be removed."
                .into(),
        })
        .into());
    }
    Ok(())
}

fn empty_fleet(document: &Fields) -> bool {
    let Some(Raw::Object(capacity)) = document.get("ComputeCapacityStatus") else {
        return false;
    };
    crate::attach::text(document, "State") == "STOPPED"
        && crate::attach::text(document, "FleetType") == "ELASTIC"
        && ["Desired", "Running", "InUse", "Available"]
            .iter()
            .all(|key| matches!(capacity.get(*key), Some(Raw::Number(n)) if n == "0"))
}

// This native operation has no declarative Lookup or Fields. Limit changes
// to the two descriptive members and retain the rest of the stored document.
fn update_fleet(
    q: &mut crate::lookup::Lookup<'_, '_, '_, '_>,
    _: &crate::attach::Input,
    _: &mut crate::project::Projection<'_, '_>,
) -> crate::references::Result<Fields> {
    use crate::{attach, mutation, store};
    let unsupported = || {
        Failure::from(Fault {
            kind: "unimplemented".into(),
            message: "Unsupported fleet metadata update.".into(),
        })
    };
    if !(q.input.contains_key("Description") || q.input.contains_key("DisplayName"))
        || q.input
            .keys()
            .any(|k| !matches!(k.as_str(), "Name" | "DisplayName" | "Description"))
    {
        return Err(unsupported().into());
    }
    tags(q.input)?;
    let name = attach::text(q.input, "Name");
    let arn = attach::arn(q, "fleet", name)?;
    q.auth.authorize(&arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut row = match store::read::find_arn(&tx, "appstream", &arn) {
        Ok(row) => row,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(attach::missing(format!("The fleet {name} does not exist.")).into());
        }
        Err(err) => return Err(err.into()),
    };
    if row.region != q.call.region
        || row.kind != "fleet"
        || row.name != name
        || !empty_fleet(&row.document)
    {
        return Err(unsupported().into());
    }
    if !matches!(
        attach::text(&row.document, "Platform"),
        "WINDOWS_SERVER_2019" | "AMAZON_LINUX2"
    ) {
        return Err(attach::fault(
            "validation",
            "InvalidParameterCombinationException",
            "Elastic fleets need Platform WINDOWS_SERVER_2019 or AMAZON_LINUX2.",
        )
        .into());
    }
    for member in ["DisplayName", "Description"] {
        if let Some(value) = q.input.get(member) {
            row.document.insert(member.into(), value.clone());
        }
    }
    store::write::update_row(&tx, &row)?;
    let reply = attach::output(
        q,
        Fields::from([("Fleet".into(), Raw::Object(row.document))]),
    )?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}
