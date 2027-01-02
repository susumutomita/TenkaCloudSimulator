//! In the emulator, a function with a container image is a small Node.js function, so
//! UpdateFunctionCode refuses an image for it. Tenka sends the request again then, with
//! the code of the same Node.js function for the new image. The emulator has checked
//! the caller's permission before it refuses.
use super::containers::Containers;
use crate::{
    Input, Reply,
    browser::target::decoded,
    clock::Ctx,
    forward::admit::CALL,
    ports::{CodeChanges, Send},
    provision::{ImagePin, stand_in_code, zip::Writer},
    say,
    sign::{Signature, header},
};
use anyhow::{Context, Result, anyhow};
use base64::{Engine, engine::general_purpose::STANDARD};
use http::Method;
use regex::Regex;
use serde_json::{Map, Value, json, value::RawValue};
use std::{collections::BTreeMap, sync::LazyLock};

/// The largest request that can be sent again.
const BODY: usize = 1 << 20;

static CODE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new("^/2015-03-31/functions/(?:(?:arn:aws:lambda:[a-z0-9-]+:)?[0-9]{12}:function:)?([A-Za-z0-9_-]{1,64})/code$")
        .expect("the pattern is valid")
});

/// The function whose code a request changes.
fn changed(request: &Input, service: &str) -> Option<String> {
    let path = decoded(request.uri().path())?; // SDKs escape the colons of an ARN.
    let whole = service == "lambda"
        && request.method() == Method::PUT
        && request.uri().query().unwrap_or_default().is_empty()
        && (1..=BODY).contains(&request.body().len());
    let name = CODE.captures(&path).filter(|_| whole)?.get(1)?;
    Some(name.as_str().into())
}

/// The fields of a request that names an image and no other code.
fn wish(body: &[u8]) -> Option<(BTreeMap<String, Box<RawValue>>, String)> {
    let mut fields: BTreeMap<String, Box<RawValue>> = serde_json::from_slice(body).ok()?;
    let uri: String = serde_json::from_str(fields.remove("ImageUri")?.get()).ok()?;
    let other = ["ZipFile", "S3Bucket", "S3Key", "S3ObjectVersion"];
    let only = !other.iter().any(|name| fields.contains_key(*name));
    (only && !uri.is_empty()).then_some((fields, uri))
}

impl CodeChanges for Containers {
    /// Whether a request can name another image.
    fn changes_code(&self, request: &Input, service: &str) -> bool {
        changed(request, service).is_some()
    }

    /// Looks at the answer to a request, and sends another one if the emulator refused
    /// an image for the stand-in of a container image.
    fn change_code(
        &self,
        ctx: &Ctx,
        request: &Input,
        signature: &Signature,
        body: &[u8],
        answer: Reply,
        send: Send<'_>,
    ) -> Result<Reply> {
        let refused = answer.status() == 400
            && header(answer.headers(), "x-amzn-errortype")
                .starts_with("InvalidParameterValueException");
        let Some(name) = changed(request, &signature.service).filter(|_| refused) else {
            return Ok(answer);
        };
        let Some((mut fields, uri)) = wish(body) else {
            return Ok(answer);
        };
        let (ctx, region) = (ctx.within(CALL), signature.region.as_str());
        let present = match self.emulator.function(&ctx, region, &name) {
            Ok((Some(description), _)) => self
                .emulator
                .stand_in(&ctx, &description)
                .map(|code| (code, description.configuration.architectures)),
            Ok((None, status)) => Err(anyhow!(
                "has no description in the AWS Emulator: status {status}"
            )),
            Err(reason) => Err(reason),
        };
        let (present, mut architectures) = match present {
            Ok(present) => present,
            Err(reason) => {
                say(format_args!(
                    "cannot change the image of the function {name}: it {reason}"
                ));
                return Ok(answer);
            }
        };
        if let Some(stated) = fields.get("Architectures")
            && let Ok(stated) = serde_json::from_str::<Option<Vec<String>>>(stated.get())
        {
            architectures = stated.unwrap_or_default();
        }
        let [architecture] = &architectures[..] else {
            return Ok(answer);
        };
        let account = self.emulator.account(&ctx, region)?;
        let image = match self.find(&ctx, &uri, &account, architecture) {
            Ok(image) => image,
            Err(reason) => return Ok(invalid(answer, &uri, &reason)),
        };
        self.copy(&image);
        let pin = ImagePin {
            name: uri,
            image: image.pinned().into(),
        };
        let code = stand_in_code(&present.config, &pin);
        let mut archive = Writer::default();
        archive
            .create(b"index.js", code.as_bytes())
            .map_err(|_| anyhow!("cannot write the code of the function"))?;
        let archive = Value::String(STANDARD.encode(archive.finish())).to_string();
        let archive = RawValue::from_string(archive).context("the archive is text")?;
        fields.insert("ZipFile".into(), archive);
        send(serde_json::to_vec(&fields)?)
    }
}

/// The refusal of the emulator with the reason that AWS gives.
fn invalid(answer: Reply, uri: &str, reason: &anyhow::Error) -> Reply {
    let message =
        format!("Source image {uri} is not valid: {reason}. Provide a valid source image.");
    let fields = [("Type", "User".into()), ("message", message)];
    let fields = fields.map(|(name, value)| (name.to_owned(), Value::String(value)));
    let content = json!(Map::from_iter(fields)).to_string().into_bytes();
    let (mut head, _) = answer.into_parts();
    head.headers.insert("content-length", content.len().into());
    Reply::from_parts(head, content)
}

#[test]
fn only_an_image_alone_is_a_wish_for_another_image() {
    let of = |text: &str| wish(text.as_bytes()).map(|(fields, uri)| (fields.len(), uri));
    assert_eq!(
        of(r#"{"ImageUri":"a","Publish":true}"#),
        Some((1, "a".into()))
    );
    for text in [
        "[]",
        r#"{"ImageUri":""}"#,
        r#"{"ImageUri":1}"#,
        r#"{"Publish":true}"#,
        r#"{"ImageUri":"a","S3Key":null}"#,
    ] {
        assert_eq!(of(text), None, "{text}");
    }
    let request = |method: &str, path: &str, body: &str| {
        let request = http::Request::builder().method(method).uri(path);
        changed(&request.body(body.into()).unwrap(), "lambda")
    };
    let path = "/2015-03-31/functions/tide/code";
    assert_eq!(request("PUT", path, "{}"), Some("tide".into()));
    let arn = "/2015-03-31/functions/arn:aws:lambda:eu-west-1:000000000000:function:tide/code";
    assert_eq!(request("PUT", arn, "{}"), Some("tide".into()));
    let escaped = arn.replace(':', "%3A"); // The AWS SDKs send it so.
    assert_eq!(request("PUT", &escaped, "{}"), Some("tide".into()));
    for (method, path, body) in [
        ("POST", path, "{}"),
        ("PUT", path, ""),
        ("PUT", "/2015-03-31/functions/tide/code?x=1", "{}"),
        ("PUT", "/2015-03-31/functions/tide:1/code", "{}"),
    ] {
        assert_eq!(request(method, path, body), None, "{method} {path} {body}");
    }
}
