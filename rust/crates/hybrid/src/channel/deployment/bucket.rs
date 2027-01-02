//! What a deployment asks Amazon S3.
use super::Deployment;
use crate::{
    clock::Ctx,
    emulator::{Call, read},
    failure::unanswered,
    form::Form,
    forward::objects::{BODY, in_parts},
    provision::{
        deployment::{BucketDeployment, Object},
        new_fault,
    },
    stacks::{at, text_at, xml},
};
use anyhow::{Result, bail};
use http::{HeaderMap, Method};
use roxmltree::Node;
use std::collections::BTreeSet;

/// Begins the tag of a place. The whole tag has the prefix after a colon if there is
/// one, and another colon with an ID.
const OWNED: &str = "aws-cdk:cr-owned";
/// The bytes of object names kept in memory.
const MAX_LISTING: usize = 64 << 20;
const BUCKET: &str = "DestinationBucketName";

/// The namespace of an element says nothing here, but its name does.
fn root_named<'a, 'd>(root: Node<'a, 'd>, name: &str) -> Option<Node<'a, 'd>> {
    (root.tag_name().name() == name).then_some(root)
}

struct Page {
    objects: Vec<Object>,
    truncated: bool,
    next: String,
}

fn page(data: &[u8]) -> Option<Page> {
    let read = |root: Node<'_, '_>| {
        let root = root_named(root, "ListBucketResult")?;
        let truncated = match text_at(root, "IsTruncated").trim() {
            "" | "false" | "0" | "f" | "F" | "FALSE" | "False" => false,
            "true" | "1" | "t" | "T" | "TRUE" | "True" => true,
            _ => return None,
        };
        let object = |node| Object {
            key: text_at(node, "Key"),
            size: text_at(node, "Size"),
            last_modified: text_at(node, "LastModified"),
        };
        Some(Page {
            objects: at(root, "Contents").into_iter().map(object).collect(),
            truncated,
            next: text_at(root, "NextContinuationToken"),
        })
    };
    xml(data, read).ok().flatten()
}

/// The names of the tags, if the answer has a whole set of them.
fn tags(data: &[u8]) -> Option<Vec<String>> {
    let read = |root: Node<'_, '_>| {
        let root = root_named(root, "Tagging")?;
        at(root, "TagSet").first()?;
        let tags = at(root, "TagSet>Tag").into_iter();
        let names: Vec<_> = tags.map(|tag| text_at(tag, "Key")).collect();
        (!names.iter().any(String::is_empty)).then_some(names)
    };
    xml(data, read).ok().flatten()
}

/// Whether a tag says that another deployment uses `old`, a folder of it or a folder
/// around it.
fn owns(tag: &str, old: &BucketDeployment) -> bool {
    let Some(rest) = tag.strip_prefix(OWNED) else {
        return false;
    };
    // The function takes any tag that begins like this for one of the place.
    let mine = match old.destination_bucket_key_prefix.as_str() {
        "" => OWNED.to_owned(),
        prefix => format!("{OWNED}:{prefix}"),
    };
    let prefix = rest.rsplit_once(':').map_or("", |(prefix, _)| prefix);
    let prefix = prefix.strip_prefix(':').unwrap_or(prefix);
    let place = BucketDeployment {
        destination_bucket_key_prefix: prefix.strip_suffix('/').unwrap_or(prefix).into(),
        ..BucketDeployment::default()
    };
    tag.starts_with(&mine) || old.prefix().starts_with(&place.prefix())
}

impl Deployment<'_> {
    fn object<'c>(&'c self, method: Method, path: &'c str) -> Call<'c> {
        Call::new(self.region, "s3", method, path)
    }

    /// The headers, the content and the status of an answer. Without a usable answer,
    /// the status is 0.
    pub fn s3(
        &self,
        ctx: &Ctx,
        method: Method,
        bucket: &str,
        key: &str,
        headers: HeaderMap,
        body: Vec<u8>,
    ) -> (HeaderMap, Vec<u8>, u16) {
        let path = format!("/{bucket}/{key}");
        let mut call = self.object(method, &path).body(body);
        call.headers = headers;
        let reply = self
            .emulator
            .call_as(ctx, self.emulator.operator(), call)
            .ok();
        let headers = reply.as_ref().map(|reply| reply.headers().clone());
        let answer = reply.and_then(|reply| read(Ok(reply)).ok());
        let (data, status) = answer.unwrap_or_default();
        (headers.unwrap_or_default(), data, status)
    }

    /// Stores an object, in parts if the emulator takes no request of its size. The
    /// result is that of `s3` without the content.
    pub fn store(
        &self,
        ctx: &Ctx,
        bucket: &str,
        key: &str,
        headers: HeaderMap,
        data: &[u8],
    ) -> (HeaderMap, u16) {
        if data.len() <= BODY {
            let put = Method::PUT;
            let (headers, _, status) = self.s3(ctx, put, bucket, key, headers, data.to_vec());
            return (headers, status);
        }
        let path = format!("/{bucket}/{key}");
        let send = |method, query, headers, part| {
            let mut call = self.object(method, &path).query(query).body(part);
            call.headers = headers;
            self.emulator.call_as(ctx, self.emulator.operator(), call)
        };
        let reply = in_parts(&send, headers, data).ok();
        reply
            .map(|reply| (reply.headers().clone(), reply.status().as_u16()))
            .unwrap_or_default()
    }

    fn bucket(&self, ctx: &Ctx, bucket: &str, query: &Form) -> (Vec<u8>, u16) {
        let path = format!("/{bucket}/");
        let call = self.object(Method::GET, &path).query(query.clone());
        self.emulator.call(ctx, call).unwrap_or_default()
    }

    pub fn read_object(
        &self,
        ctx: &Ctx,
        bucket: &str,
        key: &str,
        limit: usize,
    ) -> Result<(Vec<u8>, u16)> {
        let path = format!("/{bucket}/{key}");
        let call = self.object(Method::GET, &path);
        let request = call.compose(&self.emulator.host, self.emulator.operator())?;
        read(self.emulator.send(ctx, request, limit))
    }

    /// The objects below a prefix. The role is asked again for each page.
    pub fn list(&self, ctx: &Ctx, bucket: &str, prefix: &str) -> Result<Vec<Object>> {
        const ACTION: &str = "s3:ListBucket";
        let fault = |kind: &'static str| new_fault(ACTION, BUCKET, kind);
        let mut query = Form::of([("list-type", "2"), ("prefix", prefix)]);
        let mut read = BTreeSet::from([String::new()]);
        let (mut objects, mut size) = (Vec::new(), 0);
        loop {
            self.allowed(ctx, ACTION, BUCKET, &[format!("arn:aws:s3:::{bucket}")])?;
            let (data, status) = self.bucket(ctx, bucket, &query);
            let page = (status == 200).then(|| page(&data)).flatten();
            let Some(page) = page else {
                bail!(unanswered(ACTION, BUCKET, status));
            };
            // The caller can delete every object of the list.
            for object in &page.objects {
                if object.key.is_empty() || !object.key.starts_with(prefix) {
                    bail!(fault("the list has an object outside the destination"));
                }
                size += object.key.len();
            }
            ctx.check()?;
            if size > MAX_LISTING {
                bail!(fault("the names of the objects exceed 64 MiB"));
            }
            objects.extend(page.objects);
            if page.next.is_empty() && !page.truncated {
                return Ok(objects);
            }
            if !read.insert(page.next.clone()) {
                bail!(fault("the list names no further page"));
            }
            query.set("continuation-token", page.next);
        }
    }

    /// Whether a tag of CDK says that another deployment uses the place.
    pub fn tagged(&self, ctx: &Ctx, old: &BucketDeployment) -> Result<bool> {
        const ACTION: &str = "s3:GetBucketTagging";
        let bucket = old.destination_bucket_name.as_str();
        self.allowed(ctx, ACTION, BUCKET, &[format!("arn:aws:s3:::{bucket}")])?;
        let (data, status) = self.bucket(ctx, bucket, &Form::of([("tagging", "")]));
        if status == 404 {
            return Ok(false); // The bucket has no tags.
        }
        match (status == 200).then(|| tags(&data)).flatten() {
            Some(tags) => Ok(tags.iter().any(|tag| owns(tag, old))),
            None => bail!(unanswered(ACTION, BUCKET, status)),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_tag_of_the_same_folder_or_one_around_it_or_in_it_owns_the_place() {
        let at = |prefix: &str| BucketDeployment {
            destination_bucket_key_prefix: prefix.into(),
            ..BucketDeployment::default()
        };
        for (tag, prefix, taken) in [
            ("aws-cdk:cr-owned:0123", "", true),
            ("aws-cdk:cr-owned:0123", "a", true),
            ("aws-cdk:cr-owned:a:0123", "a", true),
            ("aws-cdk:cr-owned:a/:0123", "a/b", true),
            ("aws-cdk:cr-owned:a/b:0123", "a", true),
            ("aws-cdk:cr-owned:b:0123", "a", false),
            ("aws-cdk:cr-owned:b:0123", "", true),
            ("aws-cdk:cr-owned", "a", true),
            ("team", "", false),
        ] {
            assert_eq!(owns(tag, &at(prefix)), taken, "{tag} {prefix}");
        }
    }
}
