//! S3 object header conversion and the SQLite attributes column.
use http::{HeaderMap, HeaderName, HeaderValue, header};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use tenka_sim_rules::buckets::{Failure, attributes as rules};

mod checksum;
mod mime;
pub(super) mod multipart;

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
struct Checksum {
    algorithm: String,
    #[serde(rename = "type", skip_serializing_if = "String::is_empty")]
    kind: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    value: String,
}

#[derive(Default, Serialize, Deserialize)]
#[serde(default)]
pub(super) struct Attributes {
    #[serde(skip_serializing_if = "Option::is_none")]
    checksum: Option<Checksum>,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    system: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    user: BTreeMap<String, String>,
}

fn invalid() -> Failure {
    Failure::new("InternalError", "Saved S3 object attributes are invalid.")
}

pub(super) fn content_type(h: &HeaderMap) -> &[u8] {
    match super::value(h, "content-type") {
        [] => b"application/octet-stream",
        bytes => bytes,
    }
}

pub(super) fn checksums(h: &HeaderMap, data: &[u8]) -> Result<(), Failure> {
    checksum::checksums(h, data)
}

pub(super) fn checksum_mode(h: &HeaderMap) -> Result<bool, Failure> {
    rules::checksum_mode(super::value(h, "x-amz-checksum-mode"))
}

fn join(headers: &HeaderMap, name: &str) -> Vec<u8> {
    let mut joined = Vec::new();
    for (index, value) in headers.get_all(name).iter().enumerate() {
        if index != 0 {
            joined.push(b',');
        }
        joined.extend_from_slice(value.as_bytes());
    }
    joined
}

pub(super) fn metadata(headers: &HeaderMap) -> Result<Attributes, Failure> {
    let mut attributes = Attributes::default();
    let mut system = 0;
    for name in rules::SYSTEM {
        let bytes = join(headers, name);
        if !bytes.is_empty() {
            let value = String::from_utf8(bytes).map_err(|_| {
                Failure::new("InvalidArgument", format!("{name} must be UTF-8 text."))
            })?;
            system += name.len() + value.len();
            attributes.system.insert(name.into(), value);
        }
    }
    let mut user = 0;
    for key in headers.keys() {
        let Some(name) = key.as_str().strip_prefix(rules::USER) else {
            continue;
        };
        if name.is_empty() {
            return Err(Failure::new(
                "InvalidArgument",
                "User-defined metadata needs a name after x-amz-meta-.",
            ));
        }
        let value = mime::decode(join(headers, key.as_str()));
        user += name.len() + value.len();
        attributes.user.insert(name.into(), value);
    }
    rules::metadata_size(system, user)?;
    Ok(attributes)
}

fn insert(out: &mut HeaderMap, name: &str, value: &str) -> Result<(), Failure> {
    let name = HeaderName::from_bytes(name.as_bytes()).map_err(|_| invalid())?;
    let value = HeaderValue::from_bytes(value.as_bytes()).map_err(|_| invalid())?;
    out.try_insert(name, value).map_err(|_| invalid())?;
    Ok(())
}

impl Attributes {
    fn write_checksum(&self, out: &mut HeaderMap) -> Result<(), Failure> {
        if let Some(checksum) = &self.checksum {
            insert(
                out,
                &format!("x-amz-checksum-{}", checksum.algorithm.to_ascii_lowercase()),
                &checksum.value,
            )?;
            insert(out, "x-amz-checksum-type", &checksum.kind)?;
        }
        Ok(())
    }

    pub(super) fn finish(
        mut self,
        headers: &HeaderMap,
        data: &[u8],
        out: &mut HeaderMap,
    ) -> Result<String, Failure> {
        let algorithm = rules::declared(|name| super::value(headers, name))?;
        checksums(headers, data)?;
        // Every verified value already has the canonical standard base64 form.
        self.checksum = algorithm.map(|a| Checksum {
            algorithm: a.name().into(),
            kind: "FULL_OBJECT".into(),
            value: String::from_utf8_lossy(super::value(headers, a.header())).into_owned(),
        });
        self.write_checksum(out)?;
        self.save()
    }
    fn save(&self) -> Result<String, Failure> {
        // Go's encoding/json escapes HTML-sensitive characters by default.
        Ok(serde_json::to_string(self)
            .map_err(|_| invalid())?
            .replace('&', r"\u0026")
            .replace('<', r"\u003c")
            .replace('>', r"\u003e")
            .replace('\u{2028}', r"\u2028")
            .replace('\u{2029}', r"\u2029"))
    }

    fn load(raw: &str) -> Result<Self, Failure> {
        serde_json::from_str::<Option<Self>>(raw)
            .map(Option::unwrap_or_default)
            .map_err(|_| invalid())
    }
}

pub(super) fn copy(
    raw: &str,
    replacement: Option<Attributes>,
    algorithm: Option<rules::Algorithm>,
    data: &[u8],
) -> Result<(String, String), Failure> {
    let source = Attributes::load(raw)?;
    let selected = match (algorithm, source.checksum.as_ref()) {
        (Some(a), _) => Some(a),
        (None, Some(c)) => Some(
            rules::Algorithm::ALL
                .into_iter()
                .find(|a| a.name() == c.algorithm)
                .ok_or_else(invalid)?,
        ),
        _ => None,
    };
    let mut attrs = replacement.unwrap_or(source);
    let mut xml = String::new();
    if let Some(a) = selected {
        let name = a.name();
        let value = checksum::digest(a, data);
        xml = format!(
            "<ChecksumType>FULL_OBJECT</ChecksumType><Checksum{name}>{value}</Checksum{name}>"
        );
        attrs.checksum = Some(Checksum {
            algorithm: name.into(),
            kind: "FULL_OBJECT".into(),
            value,
        });
    }
    Ok((attrs.save()?, xml))
}
pub(super) fn check_saved(raw: &str) -> Result<(), Failure> {
    Attributes::load(raw).map(|_| ())
}

pub(super) fn restore(
    raw: &str,
    checksum: bool,
    signed: bool,
    status: u16,
    out: &mut HeaderMap,
) -> Result<(), Failure> {
    let attributes = Attributes::load(raw)?;
    let read = rules::read(checksum, signed, status);
    if !signed {
        out.insert(
            header::CONTENT_DISPOSITION,
            HeaderValue::from_static("attachment"),
        );
    }
    if read.checksum {
        attributes.write_checksum(out)?;
    }
    if read.user {
        let mut missing = 0;
        for (name, value) in attributes.user {
            if rules::user_value_allowed(&value) {
                insert(
                    out,
                    &format!("{}{name}", rules::USER),
                    &mime::encode(&value),
                )?;
            } else {
                missing += 1;
            }
        }
        if missing != 0 {
            insert(out, "x-amz-missing-meta", &missing.to_string())?;
        }
    }
    if read.system {
        out.remove(header::CACHE_CONTROL);
        out.insert(
            header::VARY,
            HeaderValue::from_static(
                "Authorization, Cookie, X-Simulator-Principal, X-Simulator-Token",
            ),
        );
        for (name, value) in attributes.system {
            if !rules::SYSTEM.contains(&name.as_str()) {
                return Err(invalid());
            }
            insert(out, &name, &value)?;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn persisted_metadata_is_not_a_browser_rendering_instruction() {
        let mut h = HeaderMap::new();
        assert_eq!(content_type(&h), b"application/octet-stream");
        h.insert(
            "content-type",
            HeaderValue::from_bytes(b"text/\xff").unwrap(),
        );
        assert_eq!(content_type(&h), b"text/\xff");
        h.insert("content-disposition", HeaderValue::from_static("inline"));
        h.append("x-amz-meta-team", HeaderValue::from_static("A&B"));
        h.append(
            "x-amz-meta-team",
            HeaderValue::from_static("=?UTF-8?Q?=C3=A9?="),
        );
        h.insert(
            "x-amz-meta-other",
            HeaderValue::from_static("=?UTF-8?Q?=0A?="),
        );
        h.insert(
            "x-amz-checksum-crc64nvme",
            HeaderValue::from_static("rosUhgp5mIg="),
        );
        let mut put = HeaderMap::new();
        let raw = metadata(&h)
            .unwrap()
            .finish(&h, b"123456789", &mut put)
            .unwrap();
        assert_eq!(
            raw,
            r#"{"checksum":{"algorithm":"CRC64NVME","type":"FULL_OBJECT","value":"rosUhgp5mIg="},"system":{"Content-Disposition":"inline"},"user":{"other":"\n","team":"A\u0026B,é"}}"#
        );
        assert_eq!(put["x-amz-checksum-type"], "FULL_OBJECT");
        for status in [200, 206, 304] {
            for signed in [true, false] {
                let mut answer = HeaderMap::new();
                restore(&raw, true, signed, status, &mut answer).unwrap();
                assert_eq!(
                    answer["content-disposition"],
                    if signed { "inline" } else { "attachment" }
                );
                assert_eq!(answer.contains_key("vary"), signed);
                assert_eq!(
                    answer.contains_key("x-amz-checksum-crc64nvme"),
                    status == 200
                );
                assert_eq!(answer.contains_key("x-amz-meta-team"), status != 304);
                if status != 304 {
                    assert_eq!(answer["x-amz-missing-meta"], "1");
                    assert_eq!(answer["x-amz-meta-team"], "=?UTF-8?B?QSZCLMOp?=");
                }
            }
        }
        h.insert(
            "x-amz-checksum-crc32c",
            HeaderValue::from_static("4waSgw=="),
        );
        checksums(&h, b"123456789").unwrap();
        assert_eq!(
            metadata(&h)
                .unwrap()
                .finish(&h, b"changed", &mut put)
                .unwrap_err()
                .code,
            "InvalidRequest"
        );
        h.remove("x-amz-checksum-crc64nvme");
        assert_eq!(checksums(&h, b"changed").unwrap_err().code, "BadDigest");
    }
}
