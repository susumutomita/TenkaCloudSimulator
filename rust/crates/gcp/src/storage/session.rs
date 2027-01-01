//! Resumable uploads. A session keeps the received part of an object until the
//! client has sent all of it. The part is no object: nothing lists or reads it.
//! After the last part the session keeps the answer, so that a client that lost
//! it can ask again.
use super::{
    objects::{Metadata, Object, Wish, check_metadata, matches, mismatch},
    *,
};
use rusqlite::OptionalExtension;
use serde::{Deserialize, Serialize};

/// What the request that began a session said of the object, as it is stored.
#[derive(Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Begun {
    input: Wish,
    #[serde(rename = "Match")]
    expected: Expected,
    /// -1 when the client did not say it.
    total: i64,
}

#[derive(Default, Serialize, Deserialize)]
struct Expected {
    #[serde(skip_serializing_if = "Option::is_none")]
    generation: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    metageneration: Option<i64>,
}

impl Call<'_> {
    /// The time in seconds up to which sessions have expired.
    pub fn oldest_upload(&self) -> i64 {
        self.host.unix_millis().div_euclid(1000) - UPLOAD_SECONDS
    }
}

/// Saves a session and answers with the URL that takes the content.
pub fn begin(
    call: &Call,
    request: &Input,
    query: &Query,
    bucket: &str,
    condition: Condition,
) -> Result<Reply> {
    let data = body(request, DOCUMENT)?;
    let mut wish = if data.is_empty() {
        Wish::default()
    } else {
        Wish::read(data)?
    };
    if query.has("name") {
        wish.name = query.get("name").into();
    }
    if wish.content_type.is_empty() {
        wish.content_type = header(request, "x-upload-content-type").into_owned();
    }
    let wish = wish.checked()?;
    let size = header(request, "x-upload-content-length");
    let mut total = -1;
    if !size.is_empty() {
        total = size.parse().ok().filter(|n: &i64| *n >= 0).ok_or_else(|| {
            invalid("X-Upload-Content-Length must be the size of the content in bytes.")
        })?;
        if total > OBJECT_BYTES as i64 {
            return Err(too_large().into());
        }
    }
    call.bucket("storage.objects.create", bucket)?;
    condition.check(call.load(bucket, &wish.name)?.map(|o| o.version))?;
    call.tx.execute(
        "DELETE FROM gcp_storage_uploads WHERE environment=? AND created<=?",
        params![ENV, call.oldest_upload()],
    )?;
    // Finished sessions make room for new ones, the oldest first.
    call.tx.execute(
        "DELETE FROM gcp_storage_uploads WHERE environment=?1 AND id IN (
             SELECT id FROM gcp_storage_uploads WHERE environment=?1 AND result<>''
             ORDER BY created,id LIMIT max(0,
                 (SELECT count(*) FROM gcp_storage_uploads WHERE environment=?1)-?2))",
        params![ENV, UPLOADS - 1],
    )?;
    let open: i64 = call.tx.query_row(
        "SELECT count(*) FROM gcp_storage_uploads WHERE environment=?",
        [ENV],
        |r| r.get(0),
    )?;
    if open >= UPLOADS {
        return Err(Refusal {
            message: format!(
                "At most {UPLOADS} resumable uploads can be open. Finish or cancel one."
            )
            .into(),
            ..quota()
        }
        .into());
    }
    let id = tenka_sim_core::id::random_text(call.host)?;
    let begun = Begun {
        input: wish,
        expected: Expected {
            generation: condition.generation,
            metageneration: condition.metageneration,
        },
        total,
    };
    one(call.tx.execute(
        "INSERT INTO gcp_storage_uploads(environment,id,bucket,subject,request,data,result,created)
         VALUES(?,?,?,?,?,X'','',?)",
        params![
            ENV,
            id,
            bucket,
            call.actor,
            rest::go_json(&begun)?,
            call.host.unix_millis().div_euclid(1000)
        ],
    ))?;
    let mut link = BTreeMap::from([("uploadType", "resumable"), ("upload_id", id.as_str())]);
    for name in ["alt", "fields", "prettyPrint", "projection"] {
        if query.has(name) {
            link.insert(name, query.get(name));
        }
    }
    // The accepted connection says the scheme, never a forwarded header.
    let location = format!(
        "{}://{}/_simulator/providers/gcp/upload/storage/v1/b/{bucket}/o?{}",
        tenka_sim_wire::scheme(request),
        header(request, "host"),
        form_urlencoded::Serializer::new(String::new())
            .extend_pairs(link)
            .finish()
            .replace('*', "%2A")
    );
    Ok(Response::builder()
        .header("location", location)
        .header("x-guploader-uploadid", id)
        .header("content-length", 0)
        .body(vec![])?)
}

/// A request on the URL of a session.
struct Sent<'a> {
    data: &'a [u8],
    part: Part,
    crc32c: String,
    md5: String,
    /// Only the last request can carry it.
    metadata: Metadata,
}

fn sent(request: &Input) -> Result<Sent<'_>> {
    let data = body(request, OBJECT_BYTES)?;
    let (mut crc32c, mut md5) = (String::new(), String::new());
    for sum in headers(request, "x-goog-hash")
        .unwrap_or_default()
        .split(',')
    {
        match sum.trim().split_once('=').unwrap_or((sum.trim(), "")) {
            ("", _) => {}
            ("crc32c", sum) => crc32c = sum.into(),
            ("md5", sum) => md5 = sum.into(),
            _ => {
                return Err(invalid("X-Goog-Hash must hold crc32c or md5 checksums.").into());
            }
        }
    }
    Ok(Sent {
        data,
        part: Part::parse(&header(request, "content-range"), data.len())?,
        crc32c,
        md5,
        metadata: metadata_headers(request),
    })
}

/// Takes a part of the content, answers how much was received or cancels the
/// upload.
pub fn serve(call: &Call, request: &Input, query: &Query, bucket: &str) -> Result<Reply> {
    let cancel = match request.method().as_str() {
        "PUT" | "POST" => false,
        "DELETE" => true,
        _ => return Err(wrong_method("A resumable upload supports PUT and DELETE.").into()),
    };
    query.allow(&["uploadType", "upload_id"])?;
    if query.get("uploadType") != "resumable" {
        return Err(invalid("upload_id belongs to uploadType=resumable.").into());
    }
    let sent = if cancel { None } else { Some(sent(request)?) };
    let id = query.get("upload_id");
    // The session of another identity or bucket and an expired one read as not
    // found.
    let found = call
        .tx
        .query_row(
            "SELECT request,data,result FROM gcp_storage_uploads
             WHERE environment=? AND id=? AND bucket=? AND subject=? AND created>?",
            params![ENV, id, bucket, call.actor, call.oldest_upload()],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, Vec<u8>>(1)?,
                    r.get::<_, String>(2)?,
                ))
            },
        )
        .optional()?;
    call.bucket("storage.objects.create", bucket)?;
    let (begun, data, result) = found.ok_or_else(|| {
        missing("The resumable upload was not found. It may be cancelled or older than a week. Begin a new one.")
    })?;
    let Some(sent) = sent else {
        if !result.is_empty() {
            return Err(invalid("The upload is complete. Delete the object instead.").into());
        }
        one(call.tx.execute(
            "DELETE FROM gcp_storage_uploads WHERE environment=? AND id=?",
            [ENV, id],
        ))?;
        return empty(499, 0);
    };
    if !result.is_empty() {
        let saved: Value = serde_json::from_str(&result)?;
        if sent
            .metadata
            .iter()
            .any(|(key, value)| saved["metadata"][key] != *value)
        {
            return Err(invalid(
                "The upload is complete. Patch the object to change its metadata.",
            )
            .into());
        }
        return query.reply(saved);
    }
    receive(
        call,
        query,
        bucket,
        id,
        (serde_json::from_str(&begun)?, data),
        sent,
    )
}

fn receive(
    call: &Call,
    query: &Query,
    bucket: &str,
    id: &str,
    (begun, mut data): (Begun, Vec<u8>),
    sent: Sent,
) -> Result<Reply> {
    let step = sent.part.step(
        data.len(),
        u64::try_from(begun.total).ok(),
        !sent.metadata.is_empty(),
    )?;
    // The bytes received before are kept as they are.
    let more = &sent.data[step.skip..];
    data.extend_from_slice(more);
    if !step.last {
        if !more.is_empty() {
            call.reserve(more.len() as i64)?;
            one(call.tx.execute(
                "UPDATE gcp_storage_uploads SET data=? WHERE environment=? AND id=?",
                params![data, ENV, id],
            ))?;
        }
        return empty(308, data.len());
    }
    // The headers of the last request add to the metadata of the first one.
    let mut wish = begun.input;
    let metadata = wish.metadata.get_or_insert_default();
    metadata.extend(sent.metadata);
    check_metadata(metadata)?;
    let object = Object::new(bucket, wish, data)?;
    if !matches(&sent.crc32c, &object.crc32c) || !matches(&sent.md5, &object.md5) {
        return Err(mismatch());
    }
    // The received bytes move to the object.
    one(call.tx.execute(
        "UPDATE gcp_storage_uploads SET data=X'' WHERE environment=? AND id=?",
        [ENV, id],
    ))?;
    let expected = Condition {
        generation: begun.expected.generation,
        metageneration: begun.expected.metageneration,
    };
    let document = call.store(object, expected)?.document();
    one(call.tx.execute(
        "UPDATE gcp_storage_uploads SET result=? WHERE environment=? AND id=?",
        params![rest::go_json(&document)?, ENV, id],
    ))?;
    query.reply(document)
}

fn empty(code: u16, received: usize) -> Result<Reply> {
    let mut reply = Response::builder().status(code).header("content-length", 0);
    if received > 0 {
        reply = reply.header("range", format!("bytes=0-{}", received - 1));
    }
    Ok(reply.body(vec![])?)
}
