//! Gives the emulator its own digests, and clients theirs.
use super::{
    Line,
    body::file,
    layers::{LargeLayer, To, digest_of},
};
use crate::{
    browser::site::{Body, collect, empty, full},
    form::Form,
};
use anyhow::{Context, Result};
use http::{
    HeaderMap, HeaderValue, Method, Request, Response, StatusCode, Uri,
    header::{CONTENT_LENGTH, RANGE},
};

/// The largest manifest that is read into memory.
pub const MANIFEST_LIMIT: usize = 4 << 20;
const UNREADABLE: &str = "the manifest cannot be read";

/// What a path names at its end. A repository can have either word in the middle of
/// its name.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Kind<'a> {
    Manifest,
    Referrers,
    Blob(&'a str),
    Other,
}

impl<'a> Kind<'a> {
    fn of(path: &'a str) -> Self {
        let mut parts = path.rsplitn(3, '/');
        match (parts.next(), parts.next(), parts.next()) {
            (Some(name), Some("manifests"), Some(_)) if !name.is_empty() => Self::Manifest,
            (Some(name), Some("referrers"), Some(_)) if !name.is_empty() => Self::Referrers,
            (Some(digest), Some("blobs"), Some(_)) => Self::Blob(digest),
            _ => Self::Other,
        }
    }
}

impl Line {
    pub async fn send(&self, mut request: Request<Body>) -> Result<Response<Body>> {
        if self.layers.is_idle() {
            return (self.exchange)(request).await;
        }
        let asked = request.uri().path().to_owned();
        let kind = Kind::of(&asked);
        let (read, head) = (
            request.method() == Method::GET,
            request.method() == Method::HEAD,
        );
        let path = if kind == Kind::Manifest && request.method() == Method::PUT {
            let content = std::mem::replace(request.body_mut(), empty());
            let content = collect(content, MANIFEST_LIMIT)
                .await
                .ok()
                .context(UNREADABLE)?;
            // One text decides about the content and about the digest in the path,
            // because other uploads can add a name at any moment.
            let stored = self.layers.stored(&content);
            self.layers.same(&content, &stored);
            let path = asked.replacen(&digest_of(&content), &digest_of(&stored), 1);
            *request.body_mut() = full(stored);
            path
        } else if kind == Kind::Referrers {
            asked.clone() // They name their subject as clients do.
        } else {
            // The digest in the path of a layer or a manifest, and the one at the end of
            // an upload or in a request to share a layer.
            self.layers.named_text(&asked, To::Emulator)
        };
        let query = self.query(request.uri())?;
        *request.uri_mut() = match query.as_str() {
            "" => path.parse()?,
            query => format!("{path}?{query}").parse()?,
        };
        let large = match kind {
            Kind::Blob(digest) if read || head => self.layers.find(digest),
            _ => None,
        };
        if large.is_some() {
            request.headers_mut().remove(RANGE);
        }
        let mut answer = (self.exchange)(request).await?;
        if answer.status() == StatusCode::OK {
            if let Some(layer) = large {
                answer = whole(answer, &layer, read);
            } else if read && matches!(kind, Kind::Manifest | Kind::Referrers) {
                answer = self.manifest(answer, kind == Kind::Manifest).await?;
            }
        }
        self.rename(answer.headers_mut());
        Ok(answer)
    }

    fn query(&self, uri: &Uri) -> Result<String> {
        let query = Form::parse(uri.query().unwrap_or_default()).context("invalid query")?;
        let mut named = Form::default();
        for (name, values) in query.iter() {
            for value in values {
                named.add(name, &self.layers.named_text(value, To::Emulator));
            }
        }
        Ok(named.encode())
    }

    async fn manifest(&self, answer: Response<Body>, tells: bool) -> Result<Response<Body>> {
        let (mut parts, content) = answer.into_parts();
        let content = collect(content, MANIFEST_LIMIT)
            .await
            .ok()
            .context(UNREADABLE)?;
        let text = self.layers.named(&content, To::Client);
        if tells {
            self.layers.same(&text, &content);
        }
        // Every digest has the same length, and so has the text.
        parts.headers.remove("transfer-encoding");
        Ok(Response::from_parts(parts, full(text)))
    }

    fn rename(&self, headers: &mut HeaderMap) {
        for value in headers.values_mut() {
            let named = self.layers.named(value.as_bytes(), To::Client);
            if let Ok(named) = HeaderValue::from_bytes(&named) {
                *value = named;
            }
        }
    }
}

/// The layer that the emulator has only a mark of.
fn whole(answer: Response<Body>, layer: &LargeLayer, read: bool) -> Response<Body> {
    let (mut parts, _) = answer.into_parts();
    parts.headers.remove("transfer-encoding");
    parts.headers.insert(CONTENT_LENGTH, layer.size.into());
    let content = if read {
        file(layer.file.clone(), layer.size)
    } else {
        empty()
    };
    Response::from_parts(parts, content)
}
