//! Uploads of a whole object in one request.
use super::{
    multipart::{Next, Part, Parts},
    objects::{Object, Wish},
    *,
};

/// Requests on /upload/storage/v1/b/BUCKET/o.
pub fn serve(call: &Call, request: &Input, query: &Query, bucket: &str) -> Result<Reply> {
    if query.has("upload_id") {
        return session::serve(call, request, query, bucket);
    }
    if request.method() != "POST" {
        return Err(wrong_method(
            "Uploads require POST. PUT and DELETE need the upload_id of a resumable upload.",
        )
        .into());
    }
    query.allow(&[
        "uploadType",
        "name",
        "ifGenerationMatch",
        "ifMetagenerationMatch",
    ])?;
    let condition = query.condition("")?;
    let (wish, data) = match query.get("uploadType") {
        "resumable" => return session::begin(call, request, query, bucket, condition),
        "media" => {
            let wish = Wish {
                name: query.get("name").into(),
                content_type: header(request, "content-type").into_owned(),
                ..Wish::default()
            };
            (wish, body(request, OBJECT_BYTES)?)
        }
        "multipart" => parts(request, query)?,
        _ => {
            return Err(invalid("uploadType must be media, multipart or resumable.").into());
        }
    };
    let object = Object::new(bucket, wish.checked()?, data.to_vec())?;
    call.bucket("storage.objects.create", bucket)?;
    query.reply(call.store(object, condition)?.document())
}

/// The metadata in the first part and the content in the second.
fn parts<'a>(request: &'a Input, query: &Query) -> Result<(Wish, &'a [u8])> {
    let kind = tenka_sim_wire::local::content_type(&header(request, "content-type"));
    let boundary = kind
        .filter(|(kind, _)| kind == "multipart/related")
        .and_then(|(_, mut parameters)| parameters.remove("boundary"))
        .filter(|boundary| !boundary.is_empty())
        .ok_or_else(|| invalid("Use bounded multipart/related metadata and media parts."))?;
    let envelope = body(request, OBJECT_BYTES + DOCUMENT)?;
    let mut parts = Parts::new(envelope, &boundary);
    let first = part(parts.next(), "Missing metadata part.")?;
    if tenka_sim_wire::local::content_type(first.header("content-type"))
        .is_none_or(|(kind, _)| kind != "application/json")
    {
        return Err(invalid("First multipart part must be JSON metadata.").into());
    }
    let mut wish = Wish::read(content(&first, DOCUMENT)?)?;
    let second = part(parts.next(), "Missing media part.")?;
    if wish.content_type.is_empty() {
        wish.content_type = second.header("content-type").into();
    }
    let data = content(&second, OBJECT_BYTES)?;
    if !matches!(parts.next(), Next::End) {
        return Err(invalid("Expected exactly two multipart parts.").into());
    }
    // "Overrides the object metadata's name value, if any."
    if query.has("name") {
        wish.name = query.get("name").into();
    }
    Ok((wish, data))
}

fn part<'a>(next: Next<'a>, missing: &'static str) -> Result<Part<'a>> {
    let Next::Part(part) = next else {
        return Err(invalid(missing).into());
    };
    if !matches!(part.header("content-transfer-encoding"), "" | "binary") {
        return Err(invalid("Multipart transfer encodings are unsupported.").into());
    }
    Ok(part)
}

fn content<'a>(part: &Part<'a>, most: usize) -> Result<&'a [u8]> {
    if part.data.len() > most {
        return Err(too_large().into());
    }
    if !part.complete {
        return Err(invalid("Request body could not be read.").into());
    }
    Ok(part.data)
}
