//! List, hand out and delete the images that arrived through the registry.
use super::store::{self, Found, Image};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Alone, Input, fault, plain, reply},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Fault,
    references::Result,
    store::{
        Row, fingerprint,
        page::{page_after, page_token},
    },
    value::Failure,
};
use tenka_sim_rules::aws::ecr as rules;

type Query<'a, 'b, 'c, 'd> = Lookup<'a, 'b, 'c, 'd>;

fn text<'a>(value: &'a Value, key: &str) -> &'a str {
    value[key].as_str().unwrap_or_default()
}

/// Authorize the action on the repository, whether or not it exists, and then
/// read it.
fn repository(q: &mut Query<'_, '_, '_, '_>, input: &Value) -> Result<Row> {
    let name = text(input, "repositoryName");
    let account = q.env.account;
    if let Some(id) = input["registryId"].as_str().filter(|id| *id != account) {
        let message = rules::unknown_repository(name, id);
        return Err(fault("notfound", "RepositoryNotFoundException", message).into());
    }
    let region = q.call.region.as_str();
    let known = store::known(q.db, region, name)?;
    let tags = known.map(|row| row.tags).unwrap_or_default();
    let action = format!("ecr:{}", q.call.name);
    let arn = rules::arn(region, account, name);
    q.auth.tagged(&action, &arn, &tags)?;
    store::repository(q.db, region, account, name)
}

/// The password of the registry. It stands for the session that asked, so what
/// it may do follows the role of that session.
pub(super) fn token(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.action("ecr:GetAuthorizationToken", "*")?;
    let input = plain(q.input)?;
    let account = q.env.account;
    let asked = match input["registryIds"].as_array() {
        Some(ids) if !ids.is_empty() => ids.clone(),
        _ => vec![json!(account)],
    };
    let mut data = Vec::new();
    for id in asked {
        if id != account {
            return Err(invalid(format!(
                "The simulator has only the registry of the account {account}."
            )));
        }
        let platform = q.rds.platform.unwrap_or(&Alone);
        let region = &q.call.region;
        let (password, expires) = platform.registry_password(q.call.request, region)?;
        data.push(json!({
            "authorizationToken": STANDARD.encode(format!("AWS:{password}")),
            "expiresAt": expires,
            "proxyEndpoint": format!("https://{account}.dkr.ecr.{region}.amazonaws.com"),
        }));
    }
    reply(q, &json!({"authorizationData": data}))
}

fn invalid(message: impl Into<String>) -> tenka_sim_aws_catalog::references::Error {
    Failure::from(Fault::invalid(message)).into()
}

/// Cut one page out of the items. The token names the last item before it.
fn page(
    q: &Query<'_, '_, '_, '_>,
    given: &Input,
    input: &Value,
    repository: &str,
    items: &[Value],
    key: &str,
) -> Result<Fields> {
    let print = fingerprint(given, &["nextToken", "maxResults"]).map_err(Failure::from)?;
    let scope = format!("{repository}{print}");
    let region = &q.call.region;
    let mut first = 0;
    if let Some(token) = input["nextToken"].as_str() {
        first = page_after(token, q.call.name, region, &scope)
            .and_then(|n| usize::try_from(n).ok())
            .filter(|n| *n <= items.len())
            .ok_or_else(|| {
                invalid("Invalid parameter at 'nextToken' failed to satisfy constraint: 'it must be the token of the same request'")
            })?;
    }
    let limit = input["maxResults"].as_u64().unwrap_or(100) as usize;
    let end = items.len().min(first + limit);
    let mut out = json!({key: items[first..end]});
    if end < items.len() {
        out["nextToken"] = page_token(q.call.name, region, &scope, end as i64).into();
    }
    reply(q, &out)
}

fn wanted(input: &Value, image: &Image) -> bool {
    let filter = &input["filter"];
    let (status, tags) = (text(filter, "imageStatus"), text(filter, "tagStatus"));
    rules::wanted(status, tags, !image.tags.is_empty())
}

/// An image once for each of its tags, or once without one.
fn names(digest: &str, tags: &[String]) -> Vec<Value> {
    if tags.is_empty() {
        return vec![json!({"imageDigest": digest})];
    }
    tags.iter()
        .map(|tag| json!({"imageDigest": digest, "imageTag": tag}))
        .collect()
}

pub(super) fn list(
    q: &mut Query<'_, '_, '_, '_>,
    given: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let repository = repository(q, &input)?;
    let ids = store::list(q.db, &repository.arn)?
        .iter()
        .filter(|image| wanted(&input, image))
        .flat_map(|image| names(&image.digest, &image.tags))
        .collect::<Vec<_>>();
    page(q, given, &input, &repository.arn, &ids, "imageIds")
}

/// The images that a request names, each once, in its order.
fn chosen(ids: &[Value], images: &[Image], name: &str, account: &str) -> Result<Vec<Image>> {
    let mut found: Vec<Image> = Vec::new();
    for id in ids {
        let (digest, tag) = (text(id, "imageDigest"), text(id, "imageTag"));
        let image = images
            .iter()
            .find(|i| {
                (!digest.is_empty() || !tag.is_empty())
                    && (digest.is_empty() || i.digest == digest)
                    && (tag.is_empty() || i.tags.iter().any(|t| t == tag))
            })
            .ok_or_else(|| {
                let message = format!(
                    "The image with imageId {{imageDigest:'{}', imageTag:'{}'}} does not exist within the repository with name '{name}' in the registry with id '{account}'",
                    rules::or_null(digest),
                    rules::or_null(tag),
                );
                fault("notfound", "ImageNotFoundException", message)
            })?;
        if !found.iter().any(|f| f.id == image.id) {
            found.push(image.clone());
        }
    }
    Ok(found)
}

pub(super) fn describe(
    q: &mut Query<'_, '_, '_, '_>,
    given: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let ids = input["imageIds"].as_array();
    if ids.is_some() && (!input["maxResults"].is_null() || !input["nextToken"].is_null()) {
        return Err(invalid(
            "maxResults and nextToken cannot be used with imageIds.",
        ));
    }
    let repository = repository(q, &input)?;
    let (arn, name, account) = (&repository.arn, &repository.name, q.env.account);
    let mut images = store::list(q.db, arn)?;
    if let Some(ids) = ids {
        images = chosen(ids, &images, name, account)?;
    }
    let sizes = store::sizes(q.db, arn)?;
    images.retain(|image| wanted(&input, image));
    let details = images
        .iter()
        .map(|image| {
            let mut detail = json!({
                "registryId": account,
                "repositoryName": name,
                "imageDigest": image.digest,
                "imageSizeInBytes": sizes.get(&image.digest).copied().unwrap_or_default(),
                "imagePushedAt": image.pushed as f64 / 1000.0,
                "imageManifestMediaType": image.media,
            });
            if !image.artifact.is_empty() {
                detail["artifactMediaType"] = json!(image.artifact);
            }
            if !image.tags.is_empty() {
                detail["imageTags"] = json!(image.tags);
            }
            detail
        })
        .collect::<Vec<_>>();
    if ids.is_some() {
        return reply(q, &json!({"imageDetails": details}));
    }
    page(q, given, &input, arn, &details, "imageDetails")
}

fn failed(id: &Value, code: &str, reason: impl Into<String>) -> Value {
    json!({"imageId": id, "failureCode": code, "failureReason": reason.into()})
}

/// The image of one entry of a batch, or its failure.
fn resolve(
    db: &rusqlite::Connection,
    repository: &str,
    id: &Value,
) -> Result<std::result::Result<(Image, Vec<u8>), Value>> {
    let (digest, tag) = (text(id, "imageDigest"), text(id, "imageTag"));
    if let Some((code, reason)) = rules::unnamed(digest, tag) {
        return Ok(Err(failed(id, code, reason)));
    }
    Ok(match store::find(db, repository, digest, tag)? {
        Found::Image(image, manifest) => Ok((image, manifest)),
        Found::Missing => Err(failed(id, "ImageNotFound", "Requested image not found")),
        Found::Mismatch => Err(failed(
            id,
            "ImageTagDoesNotMatchDigest",
            "Requested image tag does not match digest",
        )),
    })
}

pub(super) fn get(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let repository = repository(q, &input)?;
    let accepted = input["acceptedMediaTypes"].as_array();
    let (mut images, mut failures) = (Vec::new(), Vec::new());
    for id in input["imageIds"].as_array().into_iter().flatten() {
        let (image, manifest) = match resolve(q.db, &repository.arn, id)? {
            Ok(found) => found,
            Err(failure) => {
                failures.push(failure);
                continue;
            }
        };
        if accepted.is_some_and(|types| !types.is_empty() && !types.contains(&json!(image.media))) {
            failures.push(failed(id, "ImageNotFound", format!(
                "The image has the media type {}, which acceptedMediaTypes does not name. The simulator does not convert manifests.",
                image.media
            )));
            continue;
        }
        let mut full = json!({"imageDigest": image.digest});
        if let Some(tag) = id["imageTag"].as_str().filter(|tag| !tag.is_empty()) {
            full["imageTag"] = json!(tag);
        }
        images.push(json!({
            "registryId": q.env.account,
            "repositoryName": repository.name,
            "imageId": full,
            "imageManifest": String::from_utf8_lossy(&manifest),
            "imageManifestMediaType": image.media,
        }));
    }
    reply(q, &json!({"images": images, "failures": failures}))
}

pub(super) fn delete(
    q: &mut Query<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let repository = repository(q, &input)?;
    let arn = &repository.arn;
    let (mut deleted, mut failures) = (Vec::new(), Vec::new());
    let tx = mutation::begin(q.call.request, q.db)?;
    for id in input["imageIds"].as_array().into_iter().flatten() {
        let image = match resolve(&tx, arn, id)? {
            Ok((image, _)) => image,
            Err(failure) => {
                failures.push(failure);
                continue;
            }
        };
        let tags = store::tags_of(&tx, arn, &image.digest)?;
        // A tag alone removes that tag, and the image with its last one.
        if text(id, "imageDigest").is_empty() && tags.len() > 1 {
            let tag = text(id, "imageTag");
            tx.execute(
                "DELETE FROM aws_ecr_tags WHERE repository=? AND tag=?",
                [arn, tag],
            )
            .map_err(tenka_sim_aws_catalog::store::Error::from)?;
            deleted.push(json!({"imageDigest": image.digest, "imageTag": tag}));
            continue;
        }
        if let Some(parent) = store::parent(&tx, arn, &image.digest)? {
            failures.push(failed(
                id,
                "ImageReferencedByManifestList",
                format!("Requested image referenced by manifest list: [{parent}]"),
            ));
            continue;
        }
        store::delete(&tx, arn, image.id)?;
        deleted.append(&mut names(&image.digest, &tags));
    }
    mutation::commit(q.call.request, tx)?;
    reply(q, &json!({"imageIds": deleted, "failures": failures}))
}
