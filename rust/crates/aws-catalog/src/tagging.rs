//! Common catalog tagging after request validation and service preflight.
//! Authorization precedes disclosure of an absent or out-of-region target.
use crate::{
    Service,
    attach::{self, Attachment, Hook},
    dispatch::Fields,
    lookup::Lookup,
    members::{text, unsupported},
    project::Projection,
    raw::{Fault, Raw},
    references::{Error, Result},
    region,
    store::{self, Row, read, write},
    tags,
    value::Failure,
};
use serde_json::Value;
#[cfg(all(test, feature = "all-services"))]
mod tests;
mod visibility;

pub(crate) const COLLECTION_CHECKS: &[Attachment] = &[
    (
        "opensearchserverless.TagResource.check",
        Hook::Check(collection),
    ),
    (
        "opensearchserverless.UntagResource.check",
        Hook::Check(collection),
    ),
    (
        "opensearchserverless.ListTagsForResource.check",
        Hook::Check(collection),
    ),
];

fn collection(fields: &mut Fields) -> attach::Checked {
    if !attach::text(fields, "resourceArn").contains(":collection/") {
        return Err(attach::missing("Only collections can be tagged."));
    }
    Ok(())
}

// These resources have creation or document projection callbacks. Neither
// runs when reading or replacing the separate tags column. Require the exact
// operation and reject any other resource callback, including visibility.
pub(crate) fn stored_labels(service: &Service, name: &str, spec: &Value) -> bool {
    let def = service.definition();
    let model = def.model.as_str();
    let lookup = match model {
        "lexv2-models" => "resourceARN",
        "mwaa" => "ResourceArn",
        "entityresolution" | "opensearchserverless" => "resourceArn",
        _ => return false,
    };
    let kind = match name {
        "TagResource" => "tag",
        "UntagResource" => "untag",
        "ListTagsForResource" => "list-tags",
        _ => return false,
    };
    let checked = model == "opensearchserverless";
    if spec["Name"] != name
        || spec["Kind"] != kind
        || spec["Lookup"] != lookup
        || spec
            .as_object()
            .is_none_or(|m| m.len() != 3 + usize::from(checked))
        || (checked
            && (spec["Check"] != format!("{model}.{name}.check")
                || !matches!(service.attached(spec, "Check"), Some(Hook::Check(_)))))
    {
        return false;
    }
    !def.resources.is_empty()
        && def.resources.iter().all(|res| {
            let resource = text(res, "Kind");
            let callbacks: &[(&str, &str)] = match (model, resource) {
                ("lexv2-models", "bot" | "botLocale") | ("entityresolution", "schemaMapping") => {
                    &[]
                }
                ("lexv2-models", "botAlias") => &[("CheckCreate", "checkCreate")],
                ("mwaa", "environment") => &[("InitDocument", "initDocument")],
                ("entityresolution", "matchingWorkflow")
                | (
                    "opensearchserverless",
                    "collection" | "encryptionPolicy" | "networkPolicy" | "accessPolicy",
                ) => &[
                    ("CheckCreate", "checkCreate"),
                    ("ProjectResponse", "projectResponse"),
                ],
                _ => return false,
            };
            res.get("ParentService").is_none()
                && res.as_object().is_some_and(|m| {
                    m.iter().all(|(key, value)| {
                        !service.is_callback(value)
                            || callbacks.iter().any(|(field, site)| {
                                key == field
                                    && value == &format!("{model}.Resources.{resource}.{site}")
                            })
                    })
                })
        })
}

fn unavailable(q: &Lookup<'_, '_, '_, '_>) -> Error {
    Failure::from(Fault {
        kind: "unimplemented".into(),
        message: format!(
            "The simulator does not implement {} {}.",
            q.call.service.definition().title,
            q.call.name
        ),
    })
    .into()
}

fn arn(q: &Lookup<'_, '_, '_, '_>, res: &Value, id: &str) -> String {
    let row = Row {
        id: id.into(),
        name: id.into(),
        ..Row::default()
    };
    q.env.arn(text(res, "ARN"), &row, None, q.input)
}

/// Only a top-level resource with a matching generator prefix disambiguates
/// an ID. Leave unmatched text untouched for authorization and lookup.
pub fn identified_arn(q: &Lookup<'_, '_, '_, '_>, id: &str) -> String {
    for res in &q.call.service.definition().resources {
        if text(res, "Parent").is_empty()
            && let Some(prefix) = text(res, "ID").splitn(3, ':').nth(2)
            && id.starts_with(prefix)
        {
            return arn(q, res, id);
        }
    }
    id.into()
}

pub fn tagged(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Row> {
    let call = q.call;
    let spec = call.service.definition();
    let raw = match q.input.get(text(call.spec, "Lookup")) {
        Some(Raw::String(s)) => s.as_str(),
        _ => "",
    };
    let target = if spec.model == "ds" && call.spec["Lookup"] == "ResourceId" {
        attach::arn(q, "directory", raw)?
    } else if call.spec["By"] == "id" {
        identified_arn(q, raw)
    } else {
        raw.to_owned()
    };
    if spec.model == "pcs" {
        return Err(unavailable(q));
    }
    if spec.model == "sesv2"
        && let Some(res) = spec
            .resources
            .iter()
            .find(|r| r["Kind"] == "domainIdentity")
        && let Some(domain) = target.strip_prefix(&arn(q, res, ""))
        && visibility::ses_domain(domain)
    {
        q.auth.authorize(&target)?;
        return Err(Failure::from(Fault::invalid(
            "Local SES domain identities do not support tags.",
        ))
        .into());
    }
    let missing = || {
        Failure::from(Fault {
            kind: "notfound".into(),
            message: format!("The resource {target} does not exist."),
        })
    };
    let row = match read::find_arn(q.db, &spec.model, &target) {
        Ok(row) => row,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            q.auth.authorize(&target)?;
            return Err(missing().into());
        }
        Err(e) => return Err(e.into()),
    };
    q.auth.authorize(&row.arn)?;
    if row.region != region::scope(call.service, &row.kind, &call.region) {
        return Err(missing().into());
    }
    if spec.model == "connect" {
        if !matches!(row.kind.as_str(), "hoursOfOperation" | "queue") {
            return Err(unavailable(q));
        }
        let instance = attach::arn(q, "instance", &row.parent)?;
        let parent = match read::find_arn(q.db, "connect", &instance) {
            Ok(parent) => parent,
            Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                return Err(missing().into());
            }
            Err(err) => return Err(err.into()),
        };
        let resource = attach::resource(q, &row.kind)?;
        if parent.kind != "instance"
            || parent.region != row.region
            || parent.id != row.parent
            || row.arn
                != q.env
                    .arn(text(resource, "ARN"), &row, Some(&parent), q.input)
        {
            return Err(missing().into());
        }
    }
    if row.service == "ecs" && !visibility::ecs(&row, q.env.now) {
        return Err(missing().into());
    }
    if matches!(
        (row.service.as_str(), row.kind.as_str()),
        ("fis", "experiment") | ("backup", "recoveryPoint")
    ) || spec
        .resources
        .iter()
        .any(|res| res["Kind"] == row.kind && call.service.is_callback(&res["Gone"]))
    {
        return Err(unavailable(q));
    }
    if let Some(res) = spec.resources.iter().find(|res| res["Kind"] == row.kind)
        && let Some(crate::attach::Hook::Gone(gone)) = call.service.attached(res, "Gone")
        && gone(q, &row)?
    {
        return Err(missing().into());
    }
    Ok(row)
}

fn apply(q: &Lookup<'_, '_, '_, '_>, row: &mut Row, add: bool) -> Result<()> {
    let call = q.call;
    let model = call.service.model();
    let input = model
        .operations
        .get(call.name)
        .and_then(|op| op.input.as_ref())
        .and_then(|s| model.shapes.get(s));
    for (key, value) in q.input {
        if call.spec["Lookup"] == key.as_str() {
            continue;
        }
        let bad = || Failure::from(unsupported(call.spec, key));
        let member = input.and_then(|s| s.members.get(key)).ok_or_else(bad)?;
        if add && tags::is_tag_shape(model, &member.shape) {
            row.tags
                .extend(tags::tags_from(model, &member.shape, value));
        } else if !add
            && let Some(shape) = model.shapes.get(&member.shape)
            && shape.kind == "list"
            && shape
                .member
                .as_ref()
                .and_then(|m| model.shapes.get(&m.shape))
                .is_some_and(|s| s.kind == "string")
            && let Raw::Array(keys) = value
        {
            for item in keys {
                let Raw::String(name) = item else {
                    return Err(bad().into());
                };
                row.tags.remove(name);
            }
        } else {
            return Err(bad().into());
        }
    }
    tags::check_limit(call.service, &row.tags).map_err(Failure::from)?;
    Ok(())
}

pub fn run(q: &mut Lookup<'_, '_, '_, '_>, projection: &mut Projection<'_, '_>) -> Result<Fields> {
    let call = q.call;
    if !call.spec["Handle"].is_null() && call.service.attached(call.spec, "Handle").is_none() {
        return Err(unavailable(q));
    }
    let model = &call.service.definition().model;
    if !call.spec["Check"].is_null()
        && !crate::table::schemas::handles(call.service, call.spec)
        && call.service.attached(call.spec, "Check").is_none()
        && !crate::table::appstream::tag_spec(model, call.spec)
        && !crate::table::ivs::tag_spec(model, call.spec)
        && !crate::mediapackage_vod::tag_check(model, call.spec)
        && !(model == "deadline" && crate::deadline::check(call.spec).is_some())
        && !crate::frauddetector::tag_spec(model, call.spec)
    {
        if model == "kafka" {
            let validate = crate::table::msk::validator(call.spec).ok_or_else(|| unavailable(q))?;
            validate(q.input)?;
        } else if call.name == "TagResource"
            && crate::table::ivschat::handles(call.service, call.name, call.spec)
        {
            crate::table::ivschat::validate(q.input)?;
        } else if call.name == "TagResource"
            && crate::ivs_realtime::handles(call.service, call.name, call.spec)
        {
            crate::ivs_realtime::tags(q.input).map_err(Failure::from)?;
        } else if model == "events" {
            let validate =
                crate::table::events::validator(call.spec).ok_or_else(|| unavailable(q))?;
            validate(q.input)?;
        } else {
            return Err(unavailable(q));
        }
    }
    checked(q, projection)
}

/// Only the table dispatcher may enter with an already validated Check. An
/// attached function of the operation enters for the declared part of it.
pub(crate) fn checked(
    q: &mut Lookup<'_, '_, '_, '_>,
    projection: &mut Projection<'_, '_>,
) -> Result<Fields> {
    if !q.call.spec["Handle"].is_null() && q.call.service.attached(q.call.spec, "Handle").is_none()
    {
        return Err(unavailable(q));
    }
    let add = match text(q.call.spec, "Kind") {
        "tag" => true,
        "untag" => false,
        "list-tags" => return Ok(projection.list_tags(&tagged(q)?, q.input)?),
        _ => return Err(unavailable(q)),
    };
    let mut row = tagged(q)?;
    if row.service == "forecast" && !matches!(row.kind.as_str(), "dataset" | "datasetGroup") {
        return Err(unavailable(q));
    }
    apply(q, &mut row, add)?;
    // These services require stateful ownership or commit checks.
    if matches!(row.service.as_str(), "billingconductor" | "guardduty")
        || (row.service == "rds" && row.kind == "dbInstance" && crate::rds::owns_private(q, &row))
    {
        return Err(unavailable(q));
    }
    save_tags(q, &row)
}

// ACM and PCA accept key/value pairs rather than a list of keys. An
// omitted value matches any value, while an explicit empty value must match.
pub(crate) fn remove_certificate_tags(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &attach::Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let mut row = tagged(q)?;
    let Some(Raw::Array(tags)) = q.input.get("Tags") else {
        return Err(unavailable(q));
    };
    let count = row.tags.len();
    for item in tags {
        let Raw::Object(tag) = item else {
            return Err(unavailable(q));
        };
        let Some(Raw::String(key)) = tag.get("Key") else {
            return Err(unavailable(q));
        };
        if let Some(Raw::String(value)) = tag.get("Value")
            && row.tags.get(key) != Some(value)
        {
            continue;
        }
        row.tags.remove(key);
    }
    if count == row.tags.len() {
        return Ok(Fields::new());
    }
    save_tags(q, &row)
}

fn save_tags(q: &Lookup<'_, '_, '_, '_>, row: &Row) -> Result<Fields> {
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    match write::update_row(&tx, row) {
        Ok(()) => crate::mutation::commit(q.call.request, tx)?,
        Err(store::Error::Stale) => {
            let mut failure = Failure::from(Fault {
                kind: "conflict".into(),
                message: "The resource changed concurrently; read it again before retrying.".into(),
            });
            if matches!(row.service.as_str(), "appsync" | "appstream") {
                failure.code = Some("ConcurrentModificationException".into());
            }
            return Err(failure.into());
        }
        Err(e) => return Err(e.into()),
    }
    Ok(Fields::new())
}
