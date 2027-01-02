//! Low-latency IVS. Local policy and recording settings, tags and read-only
//! channel records. No channel provisioning, playback keys or media processing.
use super::*;
use crate::{
    raw::Raw,
    store::{page::Keys, read},
    value::project,
};

const MODEL: &str = "ivs";

fn failure(code: &str, kind: &str, message: impl Into<String>) -> Failure {
    Failure {
        fields: Fields::new(),
        code: Some(code.into()),
        fault: Fault {
            kind: kind.into(),
            message: message.into(),
        },
    }
}

fn invalid(message: &str) -> Failure {
    failure("ValidationException", "validation", message)
}

fn tags(input: &Fields) -> std::result::Result<(), Failure> {
    if let Some(Raw::Object(map)) = input.get("tags") {
        for (k, v) in map {
            if k.as_bytes()
                .get(..4)
                .is_some_and(|s| s.eq_ignore_ascii_case(b"aws:"))
            {
                return Err(invalid("Tag keys starting with aws: are reserved for AWS."));
            }
            let control = |b: u8| b < 32 || b == 127;
            if k.bytes().any(control) || matches!(v, Raw::String(s) if s.bytes().any(control)) {
                return Err(invalid("Tags must not contain control characters."));
            }
        }
    }
    Ok(())
}

fn recording(input: &Fields) -> std::result::Result<(), Failure> {
    tags(input)?;
    if !matches!(input.get("destinationConfiguration"), Some(Raw::Object(dest)) if dest.contains_key("s3"))
    {
        return Err(invalid("destinationConfiguration must name an S3 bucket."));
    }
    if let Some(Raw::Object(config)) = input.get("renditionConfiguration")
        && matches!(config.get("renditionSelection"), Some(Raw::String(v)) if v == "CUSTOM")
        && !matches!(config.get("renditions"), Some(Raw::Array(v)) if !v.is_empty())
    {
        return Err(invalid(
            "renditions must not be empty when renditionSelection is CUSTOM.",
        ));
    }
    Ok(())
}

pub(crate) fn tag_spec(model: &str, s: &Value) -> bool {
    model == MODEL
        && s["Name"] == "TagResource"
        && s["Kind"] == "tag"
        && s["Lookup"] == "resourceArn"
        && s["Check"] == "ivs.TagResource.check"
        && s.as_object().is_some_and(|v| v.len() == 4)
}

pub(super) fn validator(model: &str, s: &Value) -> Option<Validator> {
    if tag_spec(model, s) {
        return Some(tags);
    }
    if model != MODEL || s["Kind"] != "create" || s.as_object()?.len() != 4 {
        return None;
    }
    match (text(s, "Name"), text(s, "Resource"), text(s, "Check")) {
        (
            "CreatePlaybackRestrictionPolicy",
            "playbackRestrictionPolicy",
            "ivs.CreatePlaybackRestrictionPolicy.check",
        ) => Some(tags),
        (
            "CreateRecordingConfiguration",
            "recordingConfiguration",
            "ivs.CreateRecordingConfiguration.check",
        ) => Some(recording),
        _ => None,
    }
}

// The only callback on a playback key pair initializes it on import. Tags
// operate on existing rows by ARN and never initialize a key or expose it.
pub(super) fn tag_target(service: &Service, res: &Value) -> bool {
    service.definition().model == MODEL
        && res["Kind"] == "playbackKeyPair"
        && res["InitDocument"] == "ivs.Resources.playbackKeyPair.initDocument"
        && res.get("ParentService").is_none()
        && res.as_object().is_some_and(|m| {
            m.iter()
                .all(|(k, v)| k == "InitDocument" || !service.is_callback(v))
        })
}

pub(crate) fn dependency(model: &str, s: &Value) -> Option<&'static str> {
    if model != MODEL || s["Kind"] != "delete" || s["Lookup"] != "arn" || s.as_object()?.len() != 5
    {
        return None;
    }
    match (text(s, "Name"), text(s, "Resource"), text(s, "CheckInUse")) {
        (
            "DeletePlaybackRestrictionPolicy",
            "playbackRestrictionPolicy",
            "ivs.DeletePlaybackRestrictionPolicy.checkInUse",
        ) => Some("playbackRestrictionPolicyArn"),
        (
            "DeleteRecordingConfiguration",
            "recordingConfiguration",
            "ivs.DeleteRecordingConfiguration.checkInUse",
        ) => Some("recordingConfigurationArn"),
        _ => None,
    }
}

pub(crate) fn unused(db: &Connection, row: &Row, member: &str) -> Result<()> {
    let path = format!("$.{member}");
    let used: bool = db
        .query_row(
            "SELECT EXISTS(
                SELECT 1 FROM aws_catalog_resources
                WHERE service='ivs' AND region=?1 AND kind='channel'
                AND json_extract(document,?2)=?3
            )",
            [&row.region, &path, &row.arn],
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    if used {
        let message = format!(
            "A channel references this resource; set the channel's {member} to an empty string first."
        );
        return Err(failure("ConflictException", "conflict", message).into());
    }
    Ok(())
}

pub(super) fn channel_read(model: &str, name: &str, s: &Value) -> bool {
    model == MODEL
        && matches!(name, "GetChannel" | "BatchGetChannel" | "ListChannels")
        && s["Name"] == name
        && s["Kind"] == "native"
        && s["Handle"] == format!("ivs.{name}.handle")
        && s.as_object().is_some_and(|m| m.len() == 3)
}

fn channel(q: &Lookup<'_, '_, '_, '_>, arn: &str) -> Result<Option<Row>> {
    match read::find_arn(q.db, MODEL, arn) {
        Ok(r) => Ok((r.kind == "channel" && r.region == q.call.region).then_some(r)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(err) => Err(err.into()),
    }
}

fn view(row: &Row) -> Raw {
    let mut doc = row.document.clone();
    doc.insert("arn".into(), Raw::String(row.arn.clone()));
    doc.insert(
        "tags".into(),
        Raw::Object(
            row.tags
                .iter()
                .map(|(k, v)| (k.clone(), Raw::String(v.clone())))
                .collect(),
        ),
    );
    Raw::Object(doc)
}

fn batch(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let Some(Raw::Array(items)) = q.input.get("arns") else {
        return Err(invalid("Missing channel ARNs.").into());
    };
    let mut seen = BTreeSet::new();
    let mut arns = Vec::new();
    for item in items {
        let Raw::String(arn) = item else {
            return Err(invalid("Invalid channel ARN.").into());
        };
        if seen.insert(arn) {
            q.auth.authorize(arn)?;
            arns.push(arn);
        }
    }
    let mut channels = Vec::new();
    let mut errors = Vec::new();
    for arn in arns {
        if let Some(row) = channel(q, arn)? {
            channels.push(view(&row))
        } else {
            errors.push(Raw::Object(Fields::from([
                ("arn".into(), Raw::String(arn.clone())),
                (
                    "code".into(),
                    Raw::String("ResourceNotFoundException".into()),
                ),
                (
                    "message".into(),
                    Raw::String("Request references a resource which does not exist.".into()),
                ),
            ])))
        }
    }
    Ok(Fields::from([
        ("channels".into(), Raw::Array(channels)),
        ("errors".into(), Raw::Array(errors)),
    ]))
}

fn channels(q: &mut Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    let filters = [
        ("filterByName", "name"),
        (
            "filterByRecordingConfigurationArn",
            "recordingConfigurationArn",
        ),
        (
            "filterByPlaybackRestrictionPolicyArn",
            "playbackRestrictionPolicyArn",
        ),
    ];
    let mut selected = filters
        .iter()
        .filter_map(|(key, field)| q.input.get(*key).map(|v| (*field, v)));
    let filter = selected.next();
    if selected.next().is_some() {
        return Err(failure(
            "ConflictException",
            "conflict",
            "Filters are mutually exclusive and cannot be used together.",
        )
        .into());
    }
    let call = q.call;
    let model = call.service.model();
    let op = &model.operations[call.name];
    let keys = Keys::bind(model, op);
    let limit = keys.limit(model, op, input, 100).map_err(Failure::from)?;
    q.auth.authorize("*")?;
    let rows = read::list(q.db, MODEL, &call.region, "channel", "")?;
    let matches = rows
        .iter()
        .filter(|r| filter.is_none_or(|(k, v)| r.document.get(k) == Some(v)))
        .collect();
    let page = keys
        .select(call.name, &call.region, input, matches, limit, false)
        .map_err(|_| invalid("The nextToken is not valid for this request."))?;
    let mut out = Fields::from([(
        "channels".into(),
        Raw::Array(page.rows.into_iter().map(view).collect()),
    )]);
    if !page.next.is_empty() {
        out.insert(keys.output_token, Raw::String(page.next));
    }
    Ok(out)
}

pub(super) fn run(q: &mut Lookup<'_, '_, '_, '_>, input: &Input) -> Result<Fields> {
    let call = q.call;
    let out = match call.name {
        "GetChannel" => {
            let Some(Raw::String(arn)) = q.input.get("arn") else {
                return Err(invalid("Missing channel ARN.").into());
            };
            q.auth.authorize(arn)?;
            let row = channel(q, arn)?.ok_or_else(|| {
                failure(
                    "ResourceNotFoundException",
                    "notfound",
                    format!("Request references a resource which does not exist: {arn}"),
                )
            })?;
            Fields::from([("channel".into(), view(&row))])
        }
        "BatchGetChannel" => batch(q)?,
        "ListChannels" => channels(q, input)?,
        _ => return Err(store::Error::Invalid("unknown channel read").into()),
    };
    let model = call.service.model();
    let shape = model.operations[call.name]
        .output
        .as_deref()
        .ok_or(store::Error::Invalid("channel output"))?;
    match project(model, shape, &Raw::Object(out), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(store::Error::Invalid("channel projection").into()),
    }
}

#[cfg(all(test, any(feature = "all-services", feature = "service-ivs")))]
#[test]
fn only_configuration_tags_and_channel_reads() {
    let service = crate::load(MODEL).unwrap();
    assert_eq!(
        crate::describe::advertised(&service).0,
        [
            "CreatePlaybackRestrictionPolicy",
            "GetPlaybackRestrictionPolicy",
            "ListPlaybackRestrictionPolicies",
            "UpdatePlaybackRestrictionPolicy",
            "DeletePlaybackRestrictionPolicy",
            "CreateRecordingConfiguration",
            "GetRecordingConfiguration",
            "ListRecordingConfigurations",
            "DeleteRecordingConfiguration",
            "TagResource",
            "UntagResource",
            "ListTagsForResource",
            "GetChannel",
            "BatchGetChannel",
            "ListChannels"
        ]
    );
}
