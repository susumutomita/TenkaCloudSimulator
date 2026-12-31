//! Local S3-backed viewer. Ingress supplies the authenticated selected identity
//! and Host clock. No origin network access or client-supplied clock.
use super::{ARN, Error, NS, distribution, identifier, rules};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_core::policy::{Decision, Identities};

const CSP: &str =
    "sandbox; default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";
const ROOT: &str = "/_simulator/cloudfront/distributions/";
const PATH_ERROR: &str =
    "Use a canonical local GET/HEAD object path without queries, range or conditional headers.";
struct Failure(u16, &'static str, &'static str);
const INTERNAL: Failure = Failure(
    500,
    "InternalError",
    "CloudFront state could not be accessed.",
);
impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
type Result<T> = std::result::Result<T, Failure>;
fn invalid(reason: &'static str) -> Failure {
    Failure(400, "InvalidArgument", reason)
}
fn denied(reason: &'static str) -> Failure {
    Failure(403, "AccessDenied", reason)
}

pub fn serve(
    db: &mut Connection,
    request: &Request<Vec<u8>>,
    selected: &str,
    now_ns: i64,
) -> Response<Vec<u8>> {
    match deliver(db, request, selected, now_ns) {
        Ok(response) => response,
        Err(Failure(status, code, message)) => {
            let xml = format!(
                "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<ErrorResponse xmlns=\"{NS}\"><Error><Code>{code}</Code><Message>{message}</Message></Error></ErrorResponse>"
            );
            Response::builder()
                .status(status)
                .header("content-type", "application/xml")
                .body(if request.method() == "HEAD" {
                    vec![]
                } else {
                    xml.into_bytes()
                })
                .expect("static CloudFront error headers")
        }
    }
}

struct Object {
    data: Vec<u8>,
    content_type: String,
    etag: String,
}
fn object(row: &rusqlite::Row<'_>) -> rusqlite::Result<Object> {
    Ok(Object {
        data: row.get(0)?,
        content_type: row.get(1)?,
        etag: row.get(2)?,
    })
}
fn deliver(
    db: &mut Connection,
    req: &Request<Vec<u8>>,
    selected: &str,
    now_ns: i64,
) -> Result<Response<Vec<u8>>> {
    let (id, key) = req
        .uri()
        .path()
        .strip_prefix(ROOT)
        .and_then(|p| p.split_once("/objects/"))
        .ok_or_else(|| invalid(PATH_ERROR))?;
    if !identifier(id, 'D')
        || !rules::viewer_key(key)
        || req.uri().query().is_some()
        || !matches!(req.method().as_str(), "GET" | "HEAD")
    {
        return Err(invalid(PATH_ERROR));
    }
    if [
        "range",
        "if-none-match",
        "if-modified-since",
        "if-match",
        "if-unmodified-since",
        "if-range",
    ]
    .iter()
    .any(|h| req.headers().contains_key(*h))
    {
        return Err(invalid(
            "Range and conditional object requests are unsupported.",
        ));
    }
    if !req.body().is_empty()
        || req
            .headers()
            .get("content-length")
            .is_some_and(|n| n != "0")
    {
        return Err(invalid("Object reads do not accept a body."));
    }
    let tx = db.transaction()?;
    let policy = Identities::snapshot_in(&tx, selected).map_err(|_| INTERNAL)?;
    let arn = format!("{ARN}{id}");
    if selected.is_empty()
        || policy.decision("cloudfront:GetDistribution", &arn) != Decision::Allowed
    {
        return Err(denied("The caller cannot access this distribution."));
    }
    let dist = distribution(&tx, id, &arn).map_err(|e| match e {
        Error::NoSuchDistribution => Failure(
            404,
            "NoSuchDistribution",
            "The distribution does not exist.",
        ),
        _ => INTERNAL,
    })?;
    if policy.decision(
        "s3:GetObject",
        &format!("arn:aws:s3:::{}/{key}", dist.bucket),
    ) != Decision::Allowed
    {
        return Err(denied("The caller cannot access this origin object."));
    }
    if !dist.config["Enabled"].as_bool().ok_or(INTERNAL)? {
        return Err(denied("The distribution is disabled."));
    }
    let ttl = dist.config["DefaultCacheBehavior"]["DefaultTTL"]
        .as_i64()
        .filter(|t| (0..=86400).contains(t))
        .ok_or(INTERNAL)?;
    let fingerprint: Option<(String, String)> = tx
        .query_row(
            "SELECT created,region FROM buckets WHERE name=?",
            [&dist.bucket],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?;
    let origin = fingerprint.ok_or(Failure(
        404,
        "NoSuchOrigin",
        "The local origin bucket does not exist.",
    ))?;
    if origin != (dist.created, dist.region) {
        return Err(Failure(
            404,
            "NoSuchOrigin",
            "The local origin lifetime fingerprint has changed; explicitly update the distribution.",
        ));
    }
    let now = now_ns as f64 / 1e9;
    let cache_key = [id, dist.revision.as_str(), selected, key];
    let cached = tx
        .query_row(
            "SELECT data,content_type,etag,inserted,expires FROM aws_cloudfront_cache
         WHERE distribution=? AND revision=? AND principal=? AND object_key=?",
            cache_key,
            |r| Ok((object(r)?, rules::age(now, r.get(3)?, r.get(4)?))),
        )
        .optional()?;
    let (value, age, status) = match cached {
        Some((value, Some(age))) => (value, age, "Hit"),
        _ => (load(&tx, cache_key, &dist.bucket, ttl, now)?, 0, "Miss"),
    };
    let response = Response::builder()
        .header("cache-control", "no-store")
        .header("content-disposition", "attachment")
        .header("content-security-policy", CSP)
        .header("x-content-type-options", "nosniff")
        .header("content-type", value.content_type)
        .header("etag", value.etag)
        .header("content-length", value.data.len())
        .header("age", age.to_string())
        .header(
            "x-cache",
            format!("{status} from local CloudFront simulator"),
        )
        .body(if req.method() == "GET" {
            value.data
        } else {
            vec![]
        })
        .map_err(|_| INTERNAL)?;
    tx.commit()?;
    Ok(response)
}

fn load(
    tx: &Transaction<'_>,
    [id, revision, principal, key]: [&str; 4],
    bucket: &str,
    ttl: i64,
    now: f64,
) -> Result<Object> {
    let before = tx.total_changes();
    let removed = tx.execute(
        "DELETE FROM aws_cloudfront_cache WHERE expires<=?1 OR inserted>?1",
        [now],
    )?;
    let remains: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cloudfront_cache WHERE expires<=?1 OR inserted>?1)",
        [now],
        |r| r.get(0),
    )?;
    if remains || tx.total_changes() - before != removed as u64 {
        return Err(INTERNAL);
    }
    let value = tx
        .query_row(
            "SELECT data,content_type,etag FROM objects WHERE bucket=? AND key=?",
            [bucket, key],
            object,
        )
        .optional()?
        .ok_or(Failure(
            404,
            "NoSuchKey",
            "The local origin object does not exist.",
        ))?;
    if value.data.len() > 1 << 20 {
        return Err(Failure(
            502,
            "ResponseLimitExceeded",
            "The local distribution supports objects up to one MiB.",
        ));
    }
    if ttl > 0 {
        let (count, bytes) = tx.query_row(
            "SELECT count(*),COALESCE(sum(length(data)),0) FROM aws_cloudfront_cache",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if !rules::fits(count, bytes, value.data.len()) {
            return Err(Failure(
                503,
                "CapacityExceeded",
                "The local cache capacity is exhausted.",
            ));
        }
        let before = tx.total_changes();
        let values = params![
            id,
            revision,
            principal,
            key,
            now + ttl as f64,
            now,
            value.content_type,
            value.etag,
            value.data
        ];
        let inserted = tx.execute(
            "INSERT INTO aws_cloudfront_cache VALUES(?,?,?,?,?,?,?,?,?)",
            values,
        )?;
        let saved: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_cloudfront_cache
             WHERE distribution=? AND revision=? AND principal=? AND object_key=?
             AND expires=? AND inserted=? AND content_type=? AND etag=? AND data=?)",
            values,
            |r| r.get(0),
        )?;
        if !saved || inserted != 1 || tx.total_changes() - before != 1 {
            return Err(INTERNAL);
        }
    }
    Ok(value)
}
