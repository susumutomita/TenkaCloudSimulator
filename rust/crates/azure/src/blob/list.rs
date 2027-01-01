//! Listings of containers and blobs, and the signed marker of the next page.
use super::store::{Account, Entity, json, stamp};
use crate::storage::{INTERNAL, QUERY, Result, because, escape};
use base64::{
    Engine, alphabet,
    engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig},
};
use hmac::{Hmac, KeyInit, Mac};
use serde::{Deserialize, Serialize};
use sha2_blob::Sha256;
use std::{borrow::Cow, fmt::Write};
use tenka_sim_rules::azure::{CURSOR_BYTES, ENV, blob as rules};

/// Unused bits at the end of a text do not matter.
const BASE64: GeneralPurpose = GeneralPurpose::new(
    &alphabet::URL_SAFE,
    GeneralPurposeConfig::new()
        .with_encode_padding(false)
        .with_decode_allow_trailing_bits(true)
        .with_decode_padding_mode(DecodePaddingMode::RequireNone),
);

/// What a listing shows. Without a container it shows the containers.
pub(super) struct Listing<'a> {
    pub container: Option<&'a str>,
    pub prefix: &'a str,
    pub marker: &'a str,
    pub limit: i64,
    pub metadata: bool,
}

/// A marker continues only the listing that gave it.
#[derive(Deserialize, PartialEq, Serialize)]
#[serde(rename_all = "PascalCase")]
struct Cursor<'a> {
    environment: Cow<'a, str>,
    account: Cow<'a, str>,
    operation: Cow<'a, str>,
    container: Cow<'a, str>,
    prefix: Cow<'a, str>,
    after: Cow<'a, str>,
}

fn sign(key: &[u8; CURSOR_BYTES], data: &[u8]) -> Result<Hmac<Sha256>> {
    let mut mac = Hmac::<Sha256>::new_from_slice(key).map_err(|_| INTERNAL)?;
    mac.update(data);
    Ok(mac)
}

impl Listing<'_> {
    fn cursor<'a>(&'a self, account: &'a str, after: &'a str) -> Cursor<'a> {
        Cursor {
            environment: ENV.into(),
            account: account.into(),
            operation: if self.container.is_some() {
                "ListBlobs".into()
            } else {
                "ListContainers".into()
            },
            container: self.container.unwrap_or_default().into(),
            prefix: self.prefix.into(),
            after: after.into(),
        }
    }

    fn next(&self, account: &str, key: &[u8; CURSOR_BYTES], after: &str) -> Result<String> {
        let raw = json(&self.cursor(account, after))?;
        let signature = sign(key, raw.as_bytes())?.finalize().into_bytes();
        Ok(format!(
            "{}.{}",
            BASE64.encode(raw),
            BASE64.encode(signature)
        ))
    }

    /// The name after which the page begins.
    fn after(&self, account: &str, key: &[u8; CURSOR_BYTES]) -> Result<String> {
        if self.marker.is_empty() {
            return Ok(String::new());
        }
        let read = || {
            if self.marker.len() > 16000 {
                return None;
            }
            let (raw, signature) = self.marker.split_once('.')?;
            // A line break within a text does not matter either.
            let decode = |text: &str| BASE64.decode(text.replace(['\r', '\n'], "")).ok();
            let raw = decode(raw)?;
            sign(key, &raw)
                .ok()?
                .verify_slice(&decode(signature)?)
                .ok()?;
            let saved: Cursor<'_> = serde_json::from_slice(&raw).ok()?;
            (saved == self.cursor(account, &saved.after)).then(|| saved.after.into_owned())
        };
        read().ok_or(because(
            QUERY.status,
            QUERY.code,
            "The marker does not match this listing scope.",
        ))
    }

    pub(super) fn xml(&self, account: &Account<'_>, key: &[u8; CURSOR_BYTES]) -> Result<String> {
        let after = self.after(account.name, key)?;
        let mut items = String::new();
        let (kind, scope, last) = if let Some(container) = self.container {
            account.parent(container)?;
            let (page, more) = account.blob_page(container, self.prefix, &after, self.limit)?;
            for blob in &page {
                let properties = format!(
                    "<Content-Length>{}</Content-Length><Content-Type>{}</Content-Type><Content-MD5>{}</Content-MD5><BlobType>BlockBlob</BlobType>",
                    blob.length,
                    escape(&blob.media),
                    escape(&blob.md5)
                );
                self.item(&mut items, "Blob", &blob.entity, &properties)?;
            }
            let last = page.into_iter().last().filter(|_| more);
            (
                "Blobs",
                format!(" ContainerName=\"{}\"", escape(container)),
                last.map(|blob| blob.entity.name),
            )
        } else {
            let (page, more) = account.container_page(self.prefix, &after, self.limit)?;
            for entity in &page {
                self.item(&mut items, "Container", entity, "")?;
            }
            let last = page.into_iter().last().filter(|_| more);
            ("Containers", String::new(), last.map(|entity| entity.name))
        };
        let next = match last {
            Some(name) => self.next(account.name, key, &name)?,
            None => String::new(),
        };
        let out = format!(
            "<EnumerationResults ServiceEndpoint=\"/{}/\"{scope}><Prefix>{}</Prefix><MaxResults>{}</MaxResults><{kind}>{items}</{kind}><NextMarker>{next}</NextMarker></EnumerationResults>",
            escape(account.name),
            escape(self.prefix),
            self.limit
        );
        if out.len() > rules::MAX_LISTING_BYTES {
            return Err(rules::LISTING_SIZE.into());
        }
        Ok(out)
    }

    fn item(&self, out: &mut String, kind: &str, entity: &Entity, properties: &str) -> Result<()> {
        let date = stamp(entity.modified)?;
        let _ = write!(
            out,
            "<{kind}><Name>{}</Name><Properties><Last-Modified>{date}</Last-Modified><Etag>{}</Etag>{properties}</Properties>",
            escape(&entity.name),
            escape(&entity.etag)
        );
        if self.metadata {
            out.push_str("<Metadata>");
            for (name, value) in &entity.metadata {
                let _ = write!(out, "<{name}>{}</{name}>", escape(value));
            }
            out.push_str("</Metadata>");
        }
        let _ = write!(out, "</{kind}>");
        Ok(())
    }
}
