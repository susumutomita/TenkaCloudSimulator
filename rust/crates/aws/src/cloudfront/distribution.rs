//! Local S3 distribution lifecycle. The caller supplies fresh values from Host
//! after authentication. No origin URL is resolved or contacted.
use super::{
    ARN, Connection, Error, NS, OptionalExtension, Result, Transaction, content, distribution,
    document, escaped, evict, field, http_api, identifier, params, rules,
};
use http::{Request, Response};
use roxmltree::Node;
use serde::{Deserialize, Serialize};
use tenka_sim_core::policy::{Decision, Identities};

const ROOT: &str = "/2020-05-31/distribution";
const BAD: Error = Error::InvalidArgument;
const INTERNAL: Error = Error::Internal;

pub struct Fresh {
    pub id: String,
    pub revision: String,
    pub modified: String,
}

// Field order and spelling are part of Go's persisted JSON format.
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Record {
    id: String,
    #[serde(rename = "ARN")]
    arn: String,
    status: String,
    last_modified_time: String,
    in_progress_invalidation_batches: i64,
    domain_name: String,
    distribution_config: Config,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Config {
    caller_reference: String,
    origins: Origins,
    default_cache_behavior: Behavior,
    comment: String,
    enabled: bool,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Origins {
    quantity: i64,
    items: [Origin; 1],
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Origin {
    id: String,
    domain_name: String,
    s3_origin_config: S3,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct S3 {
    origin_access_identity: String,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Behavior {
    target_origin_id: String,
    viewer_protocol_policy: String,
    allowed_methods: Methods,
    forwarded_values: Forwarded,
    #[serde(rename = "MinTTL")]
    min: i64,
    #[serde(rename = "DefaultTTL")]
    default: i64,
    #[serde(rename = "MaxTTL")]
    max: i64,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Methods {
    quantity: i64,
    items: [String; 2],
    cached_methods: Option<Box<Methods>>,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Forwarded {
    query_string: bool,
    cookies: Cookies,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Cookies {
    forward: String,
}

fn children(node: Node<'_, '_>, names: &[&str]) -> Result<()> {
    if node.children().filter(Node::is_element).count() != names.len()
        || (!names.is_empty()
            && node
                .children()
                .any(|n| n.is_text() && !n.text().unwrap_or_default().trim().is_empty()))
    {
        return Err(BAD);
    }
    for name in names {
        field(node, name)?;
    }
    Ok(())
}
fn branch<'a>(node: Node<'a, 'a>, name: &str, names: &[&str]) -> Result<Node<'a, 'a>> {
    let n = field(node, name)?;
    children(n, names)?;
    Ok(n)
}
fn text(node: Node<'_, '_>, name: &str) -> Result<String> {
    Ok(content(branch(node, name, &[])?))
}
fn number(node: Node<'_, '_>, name: &str) -> Result<i64> {
    text(node, name)?.trim().parse().map_err(|_| BAD)
}
fn boolean(node: Node<'_, '_>, name: &str) -> Result<bool> {
    match text(node, name)?.trim() {
        "1" | "t" | "T" | "true" | "TRUE" | "True" => Ok(true),
        "0" | "f" | "F" | "false" | "FALSE" | "False" => Ok(false),
        _ => Err(BAD),
    }
}
fn methods(node: Node<'_, '_>, cached: bool) -> Result<Methods> {
    if cached {
        children(node, &["Quantity", "Items"])?;
    } else {
        children(node, &["Quantity", "Items", "CachedMethods"])?;
    }
    let items = field(node, "Items")?;
    let mut values = items.children().filter(Node::is_element);
    let a = values.next().ok_or(BAD)?;
    let b = values.next().ok_or(BAD)?;
    children(items, &["Method", "Method"])?;
    if a.tag_name().name() != "Method" || b.tag_name().name() != "Method" {
        return Err(BAD);
    }
    children(a, &[])?;
    children(b, &[])?;
    let items = [content(a), content(b)];
    if number(node, "Quantity")? != 2 || !rules::local_methods(&items[0], &items[1]) {
        return Err(BAD);
    }
    Ok(Methods {
        quantity: 2,
        items,
        cached_methods: if cached {
            None
        } else {
            Some(Box::new(methods(field(node, "CachedMethods")?, true)?))
        },
    })
}
fn parse(data: &[u8]) -> Result<Config> {
    let doc =
        roxmltree::Document::parse(std::str::from_utf8(data).map_err(|_| BAD)?).map_err(|_| BAD)?;
    let root = doc.root_element();
    if root.tag_name().name() != "DistributionConfig" {
        return Err(BAD);
    }
    for n in doc.descendants() {
        if n.is_pi() {
            return Err(BAD);
        }
        if n.is_element()
            && (n.attributes().len() != 0
                || n.namespaces()
                    .any(|ns| ns.name().is_some() || ns.uri() != NS)
                || n.tag_name().namespace().is_some_and(|ns| ns != NS)
                || (n != root
                    && doc.input_text()[n.range()]
                        .split_once('>')
                        .ok_or(BAD)?
                        .0
                        .contains("xmlns")))
        {
            return Err(BAD);
        }
    }
    children(
        root,
        &[
            "CallerReference",
            "Origins",
            "DefaultCacheBehavior",
            "Comment",
            "Enabled",
        ],
    )?;
    let caller_reference = text(root, "CallerReference")?;
    let comment = text(root, "Comment")?;
    let origins = branch(root, "Origins", &["Quantity", "Items"])?;
    let items = branch(origins, "Items", &["Origin"])?;
    let origin = branch(items, "Origin", &["Id", "DomainName", "S3OriginConfig"])?;
    let s3 = branch(origin, "S3OriginConfig", &["OriginAccessIdentity"])?;
    let id = text(origin, "Id")?;
    let domain_name = text(origin, "DomainName")?;
    let behavior = branch(
        root,
        "DefaultCacheBehavior",
        &[
            "TargetOriginId",
            "ViewerProtocolPolicy",
            "AllowedMethods",
            "ForwardedValues",
            "MinTTL",
            "DefaultTTL",
            "MaxTTL",
        ],
    )?;
    let forwarded = branch(behavior, "ForwardedValues", &["QueryString", "Cookies"])?;
    let cookies = branch(forwarded, "Cookies", &["Forward"])?;
    let min = number(behavior, "MinTTL")?;
    let default = number(behavior, "DefaultTTL")?;
    let max = number(behavior, "MaxTTL")?;
    if !rules::valid_labels(&caller_reference, &comment, &id)
        || number(origins, "Quantity")? != 1
        || !text(s3, "OriginAccessIdentity")?.is_empty()
        || rules::origin_bucket(&domain_name).is_none()
        || text(behavior, "TargetOriginId")? != id
        || text(behavior, "ViewerProtocolPolicy")? != "allow-all"
        || boolean(forwarded, "QueryString")?
        || text(cookies, "Forward")? != "none"
        || !rules::valid_ttls(min, default, max)
    {
        return Err(BAD);
    }
    Ok(Config {
        caller_reference,
        comment,
        enabled: boolean(root, "Enabled")?,
        origins: Origins {
            quantity: 1,
            items: [Origin {
                id: id.clone(),
                domain_name,
                s3_origin_config: S3 {
                    origin_access_identity: String::new(),
                },
            }],
        },
        default_cache_behavior: Behavior {
            target_origin_id: id,
            viewer_protocol_policy: "allow-all".into(),
            allowed_methods: methods(field(behavior, "AllowedMethods")?, false)?,
            forwarded_values: Forwarded {
                query_string: false,
                cookies: Cookies {
                    forward: "none".into(),
                },
            },
            min,
            default,
            max,
        },
    })
}

impl Methods {
    fn xml(&self) -> String {
        let cached = self
            .cached_methods
            .as_ref()
            .map(|m| format!("<CachedMethods>{}</CachedMethods>", m.xml()))
            .unwrap_or_default();
        format!(
            "<Quantity>{}</Quantity><Items><Method>{}</Method><Method>{}</Method></Items>{cached}",
            self.quantity,
            escaped(&self.items[0]),
            escaped(&self.items[1])
        )
    }
}
impl Config {
    fn behavior(&self) -> String {
        let o = &self.origins.items[0];
        let b = &self.default_cache_behavior;
        format!(
            concat!(
                "<Origins><Quantity>{}</Quantity><Items><Origin><Id>{}</Id><DomainName>{}</DomainName>",
                "<S3OriginConfig><OriginAccessIdentity>{}</OriginAccessIdentity></S3OriginConfig></Origin></Items></Origins>",
                "<DefaultCacheBehavior><TargetOriginId>{}</TargetOriginId><ViewerProtocolPolicy>{}</ViewerProtocolPolicy>",
                "<AllowedMethods>{}</AllowedMethods><ForwardedValues><QueryString>{}</QueryString><Cookies><Forward>{}</Forward></Cookies></ForwardedValues>",
                "<MinTTL>{}</MinTTL><DefaultTTL>{}</DefaultTTL><MaxTTL>{}</MaxTTL></DefaultCacheBehavior>"
            ),
            self.origins.quantity,
            escaped(&o.id),
            escaped(&o.domain_name),
            escaped(&o.s3_origin_config.origin_access_identity),
            escaped(&b.target_origin_id),
            escaped(&b.viewer_protocol_policy),
            b.allowed_methods.xml(),
            b.forwarded_values.query_string,
            escaped(&b.forwarded_values.cookies.forward),
            b.min,
            b.default,
            b.max
        )
    }
    fn xml(&self) -> String {
        format!(
            "<DistributionConfig xmlns=\"{NS}\"><CallerReference>{}</CallerReference>{}<Comment>{}</Comment><Enabled>{}</Enabled></DistributionConfig>",
            escaped(&self.caller_reference),
            self.behavior(),
            escaped(&self.comment),
            self.enabled
        )
    }
}
impl Record {
    fn identity(&self) -> String {
        format!(
            "<Id>{}</Id><ARN>{}</ARN><Status>{}</Status><LastModifiedTime>{}</LastModifiedTime>",
            escaped(&self.id),
            escaped(&self.arn),
            escaped(&self.status),
            escaped(&self.last_modified_time)
        )
    }
    fn xml(&self) -> String {
        format!(
            "<Distribution xmlns=\"{NS}\">{}<InProgressInvalidationBatches>{}</InProgressInvalidationBatches><DomainName>{}</DomainName>{}</Distribution>",
            self.identity(),
            self.in_progress_invalidation_batches,
            escaped(&self.domain_name),
            self.distribution_config.xml()
        )
    }
    fn summary(&self) -> String {
        let c = &self.distribution_config;
        format!(
            concat!(
                "<DistributionSummary>{}<DomainName>{}</DomainName><Aliases><Quantity>0</Quantity></Aliases>{}",
                "<CacheBehaviors><Quantity>0</Quantity></CacheBehaviors><CustomErrorResponses><Quantity>0</Quantity></CustomErrorResponses>",
                "<Comment>{}</Comment><PriceClass>PriceClass_All</PriceClass><Enabled>{}</Enabled>",
                "<ViewerCertificate><CloudFrontDefaultCertificate>true</CloudFrontDefaultCertificate></ViewerCertificate>",
                "<Restrictions><GeoRestriction><RestrictionType>none</RestrictionType><Quantity>0</Quantity></GeoRestriction></Restrictions>",
                "<WebACLId></WebACLId><HttpVersion>http1.1</HttpVersion><IsIPV6Enabled>false</IsIPV6Enabled><Staging>false</Staging></DistributionSummary>"
            ),
            self.identity(),
            escaped(&self.domain_name),
            c.behavior(),
            escaped(&c.comment),
            c.enabled
        )
    }
}
fn read(tx: &Transaction<'_>, id: &str) -> Result<(Record, String)> {
    let row = distribution(tx, id, &format!("{ARN}{id}"))?;
    Ok((
        serde_json::from_str(&row.document).map_err(|_| INTERNAL)?,
        row.revision,
    ))
}
fn check_revision(current: &str, expected: &str) -> Result<()> {
    if expected.is_empty() {
        return Err(Error::Distribution(
            400,
            "InvalidIfMatchVersion",
            "Supply the current distribution ETag.",
        ));
    }
    if current != expected {
        return Err(Error::Distribution(
            412,
            "PreconditionFailed",
            "The distribution ETag has changed.",
        ));
    }
    Ok(())
}
fn write(tx: &Transaction<'_>, sql: &str, args: impl rusqlite::Params, one: bool) -> Result<()> {
    let before = tx.total_changes();
    let count = tx.execute(sql, args)?;
    if (one && count != 1) || tx.total_changes() - before != count as u64 {
        return Err(INTERNAL);
    }
    Ok(())
}
fn save(
    tx: &Transaction<'_>,
    id: &str,
    expected: &str,
    c: Config,
    fresh: impl FnOnce() -> Result<Fresh>,
) -> Result<(Record, String)> {
    let previous = if id.is_empty() {
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_cloudfront_distributions",
            [],
            |r| r.get(0),
        )?;
        if count >= 100 {
            return Err(Error::Distribution(
                400,
                "TooManyDistributions",
                "The local distribution limit is 100.",
            ));
        }
        if tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_cloudfront_distributions WHERE caller=?)",
            [&c.caller_reference],
            |r| r.get::<_, bool>(0),
        )? {
            return Err(Error::Distribution(
                409,
                "DistributionAlreadyExists",
                "The caller reference already identifies a distribution.",
            ));
        }
        None
    } else {
        let (old, revision) = read(tx, id)?;
        check_revision(&revision, expected)?;
        if old.distribution_config.caller_reference != c.caller_reference {
            return Err(BAD);
        }
        Some(old)
    };
    let bucket = rules::origin_bucket(&c.origins.items[0].domain_name)
        .ok_or(BAD)?
        .to_owned();
    let (created, region): (String, String) = tx
        .query_row(
            "SELECT created,region FROM buckets WHERE name=?",
            [&bucket],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )
        .optional()?
        .ok_or(Error::Distribution(
            404,
            "NoSuchOrigin",
            "The local origin bucket does not exist.",
        ))?;
    let Fresh {
        id: new_id,
        revision,
        modified,
    } = fresh()?;
    if modified.is_empty()
        || revision == expected && !id.is_empty()
        || revision.is_empty()
        || http::HeaderValue::from_str(&revision).is_err()
    {
        return Err(INTERNAL);
    }
    let value = if let Some(old) = previous {
        Record {
            last_modified_time: modified,
            distribution_config: c,
            ..old
        }
    } else {
        if !identifier(&new_id, 'D') {
            return Err(INTERNAL);
        }
        Record {
            arn: format!("{ARN}{new_id}"),
            domain_name: format!("{new_id}.cloudfront.invalid"),
            id: new_id,
            status: "Deployed".into(),
            last_modified_time: modified,
            in_progress_invalidation_batches: 0,
            distribution_config: c,
        }
    };
    let data = document(&value)?;
    if id.is_empty() {
        write(
            tx,
            "INSERT INTO aws_cloudfront_distributions(id,caller,revision,bucket,bucket_created,bucket_region,document) VALUES(?,?,?,?,?,?,?)",
            params![
                value.id,
                value.distribution_config.caller_reference,
                revision,
                bucket,
                created,
                region,
                data
            ],
            true,
        )?;
    } else {
        evict(tx, id, "/*")?;
        write(
            tx,
            "UPDATE aws_cloudfront_distributions SET revision=?,bucket=?,bucket_created=?,bucket_region=?,document=? WHERE id=? AND revision=?",
            params![revision, bucket, created, region, data, id, expected],
            true,
        )?;
    }
    let check = distribution(tx, &value.id, &value.arn)?;
    if check.revision != revision
        || check.bucket != bucket
        || check.created != created
        || check.region != region
        || check.document != data
    {
        return Err(INTERNAL);
    }
    Ok((value, revision))
}
fn delete(tx: &Transaction<'_>, id: &str, expected: &str) -> Result<()> {
    let (old, revision) = read(tx, id)?;
    check_revision(&revision, expected)?;
    if old.distribution_config.enabled {
        return Err(Error::Distribution(
            409,
            "DistributionNotDisabled",
            "Disable the distribution before deletion.",
        ));
    }
    evict(tx, id, "/*")?;
    write(
        tx,
        "DELETE FROM aws_cloudfront_invalidations WHERE distribution=?",
        [id],
        false,
    )?;
    write(
        tx,
        "DELETE FROM aws_cloudfront_distributions WHERE id=? AND revision=?",
        [id, expected],
        true,
    )?;
    if tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_cloudfront_distributions WHERE id=?1 UNION ALL SELECT 1 FROM aws_cloudfront_invalidations WHERE distribution=?1)",[id],|r|r.get::<_,bool>(0))?{return Err(INTERNAL);}
    Ok(())
}

fn list(tx: &Transaction<'_>, query: &str) -> Result<String> {
    let mut marker = None;
    let mut limit = None;
    if query.contains(';') {
        return Err(BAD);
    }
    for (key, value) in form_urlencoded::parse(query.as_bytes()) {
        match key.as_ref() {
            "Marker" if marker.is_none() => marker = Some(value.into_owned()),
            "MaxItems" if limit.is_none() => limit = Some(value.parse::<usize>().map_err(|_| BAD)?),
            _ => return Err(BAD),
        }
    }
    let marker = marker.unwrap_or_default();
    let limit = limit.unwrap_or(25);
    if (!marker.is_empty() && !identifier(&marker, 'D')) || !(1..=50).contains(&limit) {
        return Err(BAD);
    }
    let mut query =
        tx.prepare("SELECT id FROM aws_cloudfront_distributions WHERE id>? ORDER BY id LIMIT ?")?;
    let mut ids = query
        .query_map(params![marker, limit as i64 + 1], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let truncated = ids.len() > limit;
    ids.truncate(limit);
    let next = if truncated {
        format!("<NextMarker>{}</NextMarker>", escaped(&ids[limit - 1]))
    } else {
        String::new()
    };
    let mut items = String::new();
    for id in &ids {
        items.push_str(&read(tx, id)?.0.summary());
    }
    Ok(format!(
        "<DistributionList xmlns=\"{NS}\"><Marker>{marker}</Marker>{next}<MaxItems>{limit}</MaxItems><IsTruncated>{truncated}</IsTruncated><Quantity>{}</Quantity><Items>{items}</Items></DistributionList>",
        ids.len()
    ))
}

/// The gateway authenticates and selects the principal. Generate a new
/// revision and UTC timestamp on each write, and a D-prefixed ID on create.
pub fn serve(
    db: &mut Connection,
    request: &Request<Vec<u8>>,
    selected: &str,
    fresh: impl FnOnce() -> Result<Fresh>,
) -> Response<Vec<u8>> {
    let mut builder = Response::builder();
    let mut invalid = "Unsupported CloudFront distribution route, method or parameters.";
    let result = (|| {
        if selected.is_empty() {
            return Err(Error::AccessDenied);
        }
        let policy = Identities::snapshot_in(db, selected).map_err(|_| INTERNAL)?;
        let uri = request.uri();
        if request.headers().contains_key("x-amz-target") || uri.query() == Some("") {
            return Err(BAD);
        }
        let suffix = uri.path().strip_prefix(ROOT).ok_or(BAD)?;
        let (id, config) = if suffix.is_empty() {
            ("", false)
        } else {
            let path = suffix.strip_prefix('/').ok_or(BAD)?;
            let id = path.strip_suffix("/config").unwrap_or(path);
            if !identifier(id, 'D') {
                return Err(BAD);
            }
            (id, id != path)
        };
        let action = match (request.method().as_str(), id.is_empty(), config) {
            ("POST", true, false) => "CreateDistribution",
            ("GET", true, false) => "ListDistributions",
            ("GET", false, false) => "GetDistribution",
            ("GET", false, true) => "GetDistributionConfig",
            ("PUT", false, true) => "UpdateDistribution",
            ("DELETE", false, false) => "DeleteDistribution",
            _ => return Err(BAD),
        };
        if action != "ListDistributions" && uri.query().is_some() {
            return Err(BAD);
        }
        let arn = if id.is_empty() {
            "*".into()
        } else {
            format!("{ARN}{id}")
        };
        let decision = policy.decision(&format!("cloudfront:{action}"), &arn);
        builder.headers_mut().ok_or(INTERNAL)?.insert(
            "x-simulator-iam-decision",
            http::HeaderValue::from_static(decision.as_str()),
        );
        if decision != Decision::Allowed {
            return Err(Error::AccessDenied);
        }
        if request.body().len() > 32768 {
            invalid = "The request exceeds 32 KiB or is unreadable.";
            return Err(BAD);
        }
        let input = if matches!(action, "CreateDistribution" | "UpdateDistribution") {
            invalid = "Invalid distribution values.";
            Some(parse(request.body())?)
        } else {
            if !request.body().is_empty() {
                invalid = "This operation does not accept a body.";
                return Err(BAD);
            }
            None
        };
        let expected = request
            .headers()
            .get("if-match")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default();
        let tx = db.transaction()?;
        let mut status = 200;
        let mut headers = http::HeaderMap::new();
        let xml = match action {
            "CreateDistribution" | "UpdateDistribution" => {
                let (v, revision) = save(&tx, id, expected, input.ok_or(INTERNAL)?, fresh)?;
                headers.insert("etag", revision.parse().map_err(|_| INTERNAL)?);
                if id.is_empty() {
                    status = 201;
                    headers.insert(
                        "location",
                        format!("{ROOT}/{}", v.id).parse().map_err(|_| INTERNAL)?,
                    );
                }
                v.xml()
            }
            "GetDistribution" | "GetDistributionConfig" => {
                let (v, revision) = read(&tx, id)?;
                headers.insert("etag", revision.parse().map_err(|_| INTERNAL)?);
                if config {
                    v.distribution_config.xml()
                } else {
                    v.xml()
                }
            }
            "DeleteDistribution" => {
                delete(&tx, id, expected)?;
                status = 204;
                String::new()
            }
            "ListDistributions" => {
                invalid = "Invalid list query.";
                list(&tx, uri.query().unwrap_or_default())?
            }
            _ => return Err(BAD),
        };
        tx.commit()?;
        builder.headers_mut().ok_or(INTERNAL)?.extend(headers);
        Ok((status, xml))
    })();
    let (status, xml) = result.unwrap_or_else(|e| http_api::fault(e, invalid));
    let body = if status == 204 {
        Vec::new()
    } else {
        builder = builder.header("content-type", "application/xml");
        format!("{}{xml}", http_api::DECL).into_bytes()
    };
    builder
        .status(status)
        .body(body)
        .expect("validated CloudFront response")
}
