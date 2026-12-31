//! CloudFront invalidation storage. Trusted ingress supplies the policy
//! snapshot and fresh identity/UTC time from Host, never from the XML.
use roxmltree::Node;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::collections::BTreeSet;
const NS: &str = "http://cloudfront.amazonaws.com/doc/2020-05-31/";
const ARN: &str = "arn:aws:cloudfront::000000000000:distribution/";
#[derive(Debug, PartialEq)]
pub enum Error {
    InvalidArgument,
    AccessDenied,
    NoSuchDistribution,
    NoSuchInvalidation,
    InvalidationBatchAlreadyExists,
    TooManyInvalidationsInProgress,
    Distribution(u16, &'static str, &'static str),
    Internal,
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
type Result<T> = std::result::Result<T, Error>;
#[derive(Debug, Deserialize, Serialize)]
#[serde(rename_all = "PascalCase")]
struct Paths {
    quantity: usize,
    items: Vec<String>,
}
#[derive(Debug, Deserialize, Serialize)]
#[serde(rename_all = "PascalCase")]
struct Batch {
    paths: Paths,
    caller_reference: String,
}
#[derive(Debug, Deserialize, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Invalidation {
    pub id: String,
    status: String,
    create_time: String,
    invalidation_batch: Batch,
}

fn identifier(value: &str, prefix: char) -> bool {
    value.strip_prefix(prefix).is_some_and(|s| {
        s.len() == 24
            && s.bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    })
}
fn valid_path(path: &str) -> bool {
    if path == "/*" {
        return true;
    }
    let Some(key) = path.strip_prefix('/') else {
        return false;
    };
    rules::viewer_key(key)
}
fn field<'a>(node: Node<'a, '_>, name: &str) -> Result<Node<'a, 'a>> {
    node.children()
        .find(|n| n.tag_name().name() == name)
        .ok_or(Error::InvalidArgument)
}
fn content(node: Node<'_, '_>) -> String {
    node.children()
        .filter(Node::is_text)
        .filter_map(|n| n.text())
        .collect()
}
fn parse(data: &[u8]) -> Result<Batch> {
    let bad = || Error::InvalidArgument;
    let doc = roxmltree::Document::parse(std::str::from_utf8(data).map_err(|_| bad())?)
        .map_err(|_| bad())?;
    let root = doc.root_element();
    if root.tag_name().name() != "InvalidationBatch" {
        return Err(bad());
    }
    for node in doc.descendants() {
        if node.is_pi() {
            return Err(bad());
        }
        if !node.is_element() {
            continue;
        }
        // roxmltree exposes xmlns declarations separately from attributes.
        let source = &doc.input_text()[node.range()];
        let opening = source.split_once('>').ok_or_else(bad)?.0;
        if (node != root && opening.contains("xmlns"))
            || node
                .namespaces()
                .any(|ns| ns.name().is_some() || ns.uri() != NS)
            || node.attributes().len() != 0
            || node.tag_name().namespace().is_some_and(|uri| uri != NS)
        {
            return Err(bad());
        }
        let children: Vec<_> = node
            .children()
            .filter(Node::is_element)
            .map(|n| n.tag_name().name())
            .collect();
        let ok = match node.tag_name().name() {
            "InvalidationBatch" => {
                children.len() == 2
                    && children.contains(&"Paths")
                    && children.contains(&"CallerReference")
            }
            "Paths" => {
                children.len() == 2 && children.contains(&"Items") && children.contains(&"Quantity")
            }
            "Items" => (1..=100).contains(&children.len()) && children.iter().all(|x| *x == "Path"),
            "Path" | "Quantity" | "CallerReference" => children.is_empty(),
            _ => false,
        };
        if !ok
            || (!children.is_empty()
                && node
                    .children()
                    .any(|n| n.is_text() && !n.text().unwrap_or_default().trim().is_empty()))
        {
            return Err(bad());
        }
    }
    let caller_reference = content(field(root, "CallerReference")?);
    let paths = field(root, "Paths")?;
    let quantity = content(field(paths, "Quantity")?)
        .trim()
        .parse::<usize>()
        .map_err(|_| bad())?;
    let items: Vec<_> = field(paths, "Items")?
        .children()
        .filter(Node::is_element)
        .map(content)
        .collect();
    let mut seen = BTreeSet::new();
    if !(1..=128).contains(&caller_reference.len())
        || caller_reference.trim() != caller_reference
        || items.len() != quantity
        || items.iter().any(|p| !valid_path(p) || !seen.insert(p))
    {
        return Err(bad());
    }
    Ok(Batch {
        paths: Paths { quantity, items },
        caller_reference,
    })
}
struct Distribution {
    bucket: String,
    created: String,
    region: String,
    revision: String,
    config: serde_json::Value,
    document: String,
}

fn distribution(tx: &Transaction<'_>, id: &str, arn: &str) -> Result<Distribution> {
    let (caller, revision, document, bucket, created, region) = tx
        .query_row(
            "SELECT caller,revision,document,bucket,bucket_created,bucket_region
             FROM aws_cloudfront_distributions WHERE id=?",
            [id],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get(3)?,
                    r.get(4)?,
                    r.get(5)?,
                ))
            },
        )
        .optional()?
        .ok_or(Error::NoSuchDistribution)?;
    let value: serde_json::Value = serde_json::from_str(&document).map_err(|_| Error::Internal)?;
    if revision.is_empty()
        || value["Id"] != id
        || value["ARN"] != arn
        || value["DistributionConfig"]["CallerReference"] != caller
    {
        return Err(Error::Internal);
    }
    Ok(Distribution {
        bucket,
        created,
        region,
        revision,
        document,
        config: value["DistributionConfig"].clone(),
    })
}
fn evict(tx: &Transaction<'_>, id: &str, path: &str) -> Result<()> {
    let key = (path != "/*").then_some(&path[1..]);
    let before = tx.total_changes();
    let count = tx.execute(
        "DELETE FROM aws_cloudfront_cache WHERE distribution=?1 AND (?2 IS NULL OR object_key=?2)",
        params![id, key],
    )?;
    let remains:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_cloudfront_cache WHERE distribution=?1 AND (?2 IS NULL OR object_key=?2))",params![id,key],|r|r.get(0))?;
    if remains || tx.total_changes() - before != count as u64 {
        return Err(Error::Internal);
    }
    Ok(())
}
fn document(value: &impl Serialize) -> Result<String> {
    Ok(serde_json::to_string(value)
        .map_err(|_| Error::Internal)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}
fn create(
    tx: &Transaction<'_>,
    id: &str,
    batch: Batch,
    fresh: impl FnOnce() -> Result<(String, String)>,
) -> Result<Invalidation> {
    let old: Option<String> = tx
        .query_row(
            "SELECT document FROM aws_cloudfront_invalidations WHERE distribution=? AND caller=?",
            params![id, batch.caller_reference],
            |r| r.get(0),
        )
        .optional()?;
    if let Some(doc) = old {
        let result: Invalidation = serde_json::from_str(&doc).map_err(|_| Error::Internal)?;
        if !identifier(&result.id, 'I')
            || result.invalidation_batch.caller_reference != batch.caller_reference
        {
            return Err(Error::Internal);
        }
        if result.invalidation_batch.paths.items != batch.paths.items {
            return Err(Error::InvalidationBatchAlreadyExists);
        }
        return Ok(result);
    }
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_cloudfront_invalidations WHERE distribution=?",
        [id],
        |r| r.get(0),
    )?;
    if count >= 1000 {
        return Err(Error::TooManyInvalidationsInProgress);
    }
    for path in &batch.paths.items {
        evict(tx, id, path)?
    }
    let (key, create_time) = fresh()?;
    if !identifier(&key, 'I') || create_time.is_empty() {
        return Err(Error::Internal);
    }
    let result = Invalidation {
        id: key,
        status: "Completed".into(),
        create_time,
        invalidation_batch: batch,
    };
    let doc = document(&result)?;
    let before = tx.total_changes();
    if tx.execute(
        "INSERT INTO aws_cloudfront_invalidations VALUES(?,?,?,?)",
        params![
            id,
            result.id,
            result.invalidation_batch.caller_reference,
            doc
        ],
    )? != 1
        || tx.total_changes() - before != 1
    {
        return Err(Error::Internal);
    }
    let stored: String = tx.query_row(
        "SELECT document FROM aws_cloudfront_invalidations WHERE distribution=? AND id=?",
        params![id, result.id],
        |r| r.get(0),
    )?;
    if stored != doc {
        return Err(Error::Internal);
    }
    Ok(result)
}
pub fn run(
    db: &mut Connection,
    id: &str,
    get: Option<&str>,
    body: &[u8],
    allowed: impl FnOnce(&str, &str) -> bool,
    fresh: impl FnOnce() -> Result<(String, String)>,
) -> Result<Invalidation> {
    if !identifier(id, 'D') || get.is_some_and(|key| !identifier(key, 'I')) {
        return Err(Error::InvalidArgument);
    }
    let arn = format!("{ARN}{id}");
    if !allowed(
        if get.is_some() {
            "cloudfront:GetInvalidation"
        } else {
            "cloudfront:CreateInvalidation"
        },
        &arn,
    ) {
        return Err(Error::AccessDenied);
    }
    if body.len() > 32768 || (get.is_some() && !body.is_empty()) {
        return Err(Error::InvalidArgument);
    }
    let batch = if get.is_none() {
        Some(parse(body)?)
    } else {
        None
    };
    let tx = db.transaction()?;
    distribution(&tx, id, &arn)?;
    let response = if let Some(batch) = batch {
        create(&tx, id, batch, fresh)?
    } else {
        let doc: String = tx
            .query_row(
                "SELECT document FROM aws_cloudfront_invalidations WHERE distribution=? AND id=?",
                params![id, get],
                |r| r.get(0),
            )
            .optional()?
            .ok_or(Error::NoSuchInvalidation)?;
        let result: Invalidation = serde_json::from_str(&doc).map_err(|_| Error::Internal)?;
        if Some(result.id.as_str()) != get {
            return Err(Error::Internal);
        }
        result
    };
    tx.commit()?;
    Ok(response)
}

fn escaped(text: &str) -> String {
    text.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&#34;")
        .replace('\'', "&#39;")
        .replace('\r', "&#xD;")
        .replace('\n', "&#xA;")
        .replace('\t', "&#x9;")
}

impl Invalidation {
    pub fn xml(&self) -> String {
        let batch = &self.invalidation_batch;
        let paths = batch
            .paths
            .items
            .iter()
            .map(|p| format!("<Path>{}</Path>", escaped(p)))
            .collect::<String>();
        format!(
            concat!(
                "<Invalidation xmlns=\"{}\"><Id>{}</Id><Status>{}</Status><CreateTime>{}</CreateTime>",
                "<InvalidationBatch xmlns=\"{}\"><Paths><Quantity>{}</Quantity><Items>{}</Items></Paths>",
                "<CallerReference>{}</CallerReference></InvalidationBatch></Invalidation>"
            ),
            NS,
            escaped(&self.id),
            escaped(&self.status),
            escaped(&self.create_time),
            NS,
            batch.paths.quantity,
            paths,
            escaped(&batch.caller_reference)
        )
    }
}

#[path = "cloudfront_invalidation/http_api.rs"]
pub mod http_api;

#[path = "../../rules/src/cloudfront.rs"]
mod rules;
#[path = "cloudfront_invalidation/viewer.rs"]
pub mod viewer;

#[path = "cloudfront_invalidation/distribution.rs"]
pub mod distributions;
