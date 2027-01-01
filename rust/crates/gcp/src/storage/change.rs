//! objects.patch, objects.copy and objects.rewrite.
use super::{
    objects::{DEFAULT_TYPE, Metadata, Object, Wanted, Wish, check_metadata, content_type},
    *,
};
use serde_json::Map;

/// The members of an object that Google sets: its reference does not mark them
/// as writable. A client that sends back an object that it has read sends them
/// too, and they change nothing. kmsKeyName is not among them, because Google
/// refuses it.
const OUTPUT_ONLY: &[&str] = &[
    "bucket",
    "componentCount",
    "customerEncryption",
    "etag",
    "generation",
    "hardDeleteTime",
    "id",
    "kind",
    "mediaLink",
    "metageneration",
    "owner",
    "restoreToken",
    "retentionExpirationTime",
    "selfLink",
    "size",
    "softDeleteTime",
    "timeCreated",
    "timeDeleted",
    "timeFinalized",
    "timeStorageClassUpdated",
    "updated",
];

/// Writable members that the simulator does not support. Null says that they
/// have no value, which is so. google-cloud-storage takes them from the headers
/// of a download and sends them in a rewrite, so that there cacheControl can also
/// be the Cache-Control of the simulator itself.
const fn unset(cache_control: Option<&'static str>) -> [(&'static str, Option<&'static str>); 10] {
    [
        ("acl", None),
        ("cacheControl", cache_control),
        ("contentDisposition", None),
        ("contentEncoding", None),
        ("contentLanguage", None),
        ("contexts", None),
        ("customTime", None),
        ("eventBasedHold", None),
        ("retention", None),
        ("temporaryHold", None),
    ]
}

/// A JSON merge patch: null removes a value.
fn merge(object: &mut Object, patch: &Map<String, Value>) -> Result {
    for (name, now) in [
        ("name", object.name.as_str()),
        ("storageClass", "STANDARD"),
        ("crc32c", &object.crc32c),
        ("md5Hash", &object.md5),
    ] {
        if patch.get(name).is_some_and(|sent| sent != now) {
            return Err(invalid(format!(
                "The simulator does not support a change of the field \"{name}\"."
            ))
            .into());
        }
    }
    match patch.get("contentType") {
        None => {}
        Some(Value::Null) => object.content_type = DEFAULT_TYPE.into(),
        Some(Value::String(value)) => {
            content_type(value)?;
            object.content_type.clone_from(value);
        }
        Some(_) => return Err(invalid("contentType must be a string or null.").into()),
    }
    match patch.get("metadata") {
        None => {}
        Some(Value::Null) => object.metadata = Metadata::new(),
        Some(Value::Object(entries)) if entries.values().all(|v| v.is_null() || v.is_string()) => {
            for (key, value) in entries {
                match value.as_str() {
                    Some(value) => object.metadata.insert(key.clone(), value.into()),
                    None => object.metadata.remove(key),
                };
            }
        }
        Some(_) => {
            return Err(invalid("metadata must be null or an object of strings and nulls.").into());
        }
    }
    check_metadata(&object.metadata)
}

pub fn patch(call: &Call, request: &Input, wanted: &Wanted) -> Result<Value> {
    let data = body(request, DOCUMENT)?;
    let patch = if data.is_empty() {
        // A client without changes sends no body.
        Map::new()
    } else {
        strict::read(
            data,
            &strict::Rules {
                members: &[
                    "contentType",
                    "metadata",
                    "name",
                    "storageClass",
                    "crc32c",
                    "md5Hash",
                ],
                nulls: 2,
                ignored: OUTPUT_ONLY,
                unset: &unset(None),
            },
        )?
    };
    let mut object = call.object("storage.objects.update", wanted)?;
    let before = object.size()?;
    merge(&mut object, &patch)?;
    call.reserve(object.size()? - before)?;
    call.update(&mut object)?;
    Ok(object.document())
}

/// Copy and rewrite differ in the response only: an object here is always small
/// enough for one call.
pub fn copy(
    call: &Call,
    request: &Input,
    query: &Query,
    source: (&str, &str),
    target: (&str, &str),
    rewrite: bool,
) -> Result<Reply> {
    if request.method() != "POST" {
        return Err(wrong_method("Copy and rewrite require POST.").into());
    }
    query.allow(&[
        "sourceGeneration",
        "ifGenerationMatch",
        "ifMetagenerationMatch",
        "ifSourceGenerationMatch",
        "ifSourceMetagenerationMatch",
    ])?;
    let bucket = decoded(target.0)
        .filter(|name| bucket_name(name))
        .ok_or_else(|| invalid("Invalid bucket name."))?;
    // The path names the copy, not the body.
    let name = object_segment(target.1)?;
    let condition = query.condition("")?;
    let wanted = Wanted {
        bucket: source.0,
        name: source.1,
        condition: query.condition("Source")?,
        generation: query.generation("sourceGeneration", 1)?,
    };
    let data = body(request, DOCUMENT)?;
    let mut wish = Wish::default();
    if !data.is_empty() {
        wish = strict::typed(strict::read(
            data,
            &strict::Rules {
                members: Wish::MEMBERS,
                nulls: 1,
                ignored: OUTPUT_ONLY,
                unset: &unset(Some("no-store")),
            },
        )?)?;
    }
    // Without a type or metadata of its own the copy keeps those of the source.
    let keep = wish.content_type.is_empty() && wish.metadata.is_none();
    // A client that has read the live object sends the checksums of what the copy
    // replaces.
    let wish = Wish {
        name,
        crc32c: String::new(),
        md5: String::new(),
        ..wish
    }
    .checked()?;
    // A denial of one bucket comes before the absence of the other.
    let found = call.bucket("storage.objects.get", wanted.bucket);
    call.permit("storage.objects.create")?;
    found?;
    call.bucket("storage.objects.create", &bucket)?;
    let original = call.object("storage.objects.get", &wanted)?;
    let mut object = Object::new(&bucket, wish, original.data)?;
    if keep {
        object.content_type = original.content_type;
        object.metadata = original.metadata;
    }
    let object = call.store(object, condition)?;
    let document = object.document();
    if !rewrite {
        return query.reply(document);
    }
    let size = object.data.len().to_string();
    query.reply(json!({
        "kind": "storage#rewriteResponse", "totalBytesRewritten": size, "objectSize": size,
        "done": true, "resource": document
    }))
}
