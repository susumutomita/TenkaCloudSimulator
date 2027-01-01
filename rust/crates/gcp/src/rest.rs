//! Google APIs rooted at projects/{project}. The caller supplies an authenticated
//! subject and a bounded body, and parses the media type before dispatch.
use http::Response;
use serde_json::{Value, json};
use std::{collections::BTreeMap, io};
use tenka_sim_rules::gcp::rest::{Method, Project, Refusal, invalid};

/// Numbers as Go writes them: 5 and not 5.0, and an exponent only for those
/// that are very large or small.
struct GoNumbers;

impl serde_json::ser::Formatter for GoNumbers {
    fn write_f64<W: io::Write + ?Sized>(&mut self, out: &mut W, value: f64) -> io::Result<()> {
        // As many digits as are needed. Of two that are as near, Go takes the
        // even one, and so does a format with a precision. Below a power of two
        // that can be the text of another number.
        let shortest = format!("{value:e}");
        let point = shortest.find('.').unwrap_or(shortest.len());
        let decimals = shortest[point..].find('e').unwrap_or(1) - 1;
        let even = format!("{value:.decimals$e}");
        let text = match even.parse::<f64>() {
            Ok(same) if value == same => even,
            _ => shortest,
        };
        let (digits, power) = text.split_once('e').unwrap_or((&text, "0"));
        let power: i32 = power.parse().unwrap_or(0);
        if !(-6..21).contains(&power) {
            let plus = if power > 0 { "+" } else { "" };
            return write!(out, "{digits}e{plus}{power}");
        }
        let (sign, digits) = match digits.strip_prefix('-') {
            Some(digits) => ("-", digits.replace('.', "")),
            None => ("", digits.replace('.', "")),
        };
        let Ok(power) = usize::try_from(power) else {
            let zeros = power.unsigned_abs() as usize;
            return write!(out, "{sign}0.{:0>1$}", digits, zeros + digits.len() - 1);
        };
        match digits.split_at_checked(power + 1) {
            Some((whole, part)) if !part.is_empty() => write!(out, "{sign}{whole}.{part}"),
            _ => write!(out, "{sign}{digits:0<0$}", power + 1),
        }
    }
}

/// JSON as Go's encoding/json writes it, for stored bytes and their hashes.
pub fn go_json(value: &impl serde::Serialize) -> serde_json::Result<String> {
    let mut text = Vec::new();
    value.serialize(&mut serde_json::Serializer::with_formatter(
        &mut text, GoNumbers,
    ))?;
    Ok(String::from_utf8_lossy(&text)
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}

pub fn reply(code: u16, body: &Value) -> Response<Vec<u8>> {
    Response::builder()
        .status(code)
        .header("content-type", "application/json; charset=UTF-8")
        .body(body.to_string().into_bytes())
        .expect("fixed headers")
}

/// An error in the form of google.rpc.Status.
pub fn error(code: u16, status: &str, message: &str) -> Response<Vec<u8>> {
    reply(
        code,
        &json!({"error":{"code":code,"status":status,"message":message}}),
    )
}

pub fn refused(refusal: &Refusal<'_>) -> Response<Vec<u8>> {
    let mut response = error(refusal.code, refusal.status, &refusal.message);
    if let Some(Ok(permission)) = refusal.permission.map(http::HeaderValue::from_str) {
        response
            .headers_mut()
            .insert("x-simulator-gcp-permission", permission);
    }
    response
}

/// Whether the one Content-Type header says JSON, with or without parameters.
pub fn is_json(headers: &http::HeaderMap) -> bool {
    let mut types = headers.get_all("content-type").iter();
    types.next().is_some_and(|ty| {
        ty.to_str().is_ok_and(|text| {
            text.split(';')
                .next()
                .unwrap_or("")
                .trim()
                .eq_ignore_ascii_case("application/json")
                && tenka_sim_wire::local::form_media_type(ty.as_bytes()).is_some()
        })
    }) && types.next().is_none()
}

pub struct Api<'a> {
    pub config: Project<'a>,
    pub prefix: &'a str,
    pub methods: BTreeMap<&'a str, Method<'a>>,
    pub unserved: BTreeMap<&'a str, &'a str>,
    pub valid_id: fn(&str, &str) -> bool,
}

#[derive(Debug)]
pub struct Request<'a> {
    pub method: &'a str,
    pub escaped_path: &'a str,
    pub raw_query: &'a str,
    pub body: &'a [u8],
    pub is_json: bool,
}

#[derive(Debug)]
pub struct Checked<'a> {
    key: String,
    pub ids: Vec<String>,
    pub query: BTreeMap<String, String>,
    pub body: &'a [u8],
}

impl Checked<'_> {
    pub fn key(&self) -> &str {
        &self.key
    }
}

/// A percent-encoded part of a path or query.
pub fn decode(raw: &str, query: bool) -> Option<String> {
    let mut bytes = raw.bytes();
    let mut out = Vec::with_capacity(raw.len());
    while let Some(byte) = bytes.next() {
        out.push(match byte {
            b'%' => {
                let hi = char::from(bytes.next()?).to_digit(16)?;
                let lo = char::from(bytes.next()?).to_digit(16)?;
                (hi * 16 + lo) as u8
            }
            b'+' if query => b' ',
            other => other,
        });
    }
    String::from_utf8(out).ok()
}

/// The decoded parameters of a query in their order, None when it is malformed.
pub fn pairs(raw: &str) -> Option<Vec<(String, String)>> {
    if raw.contains(';') {
        return None;
    }
    raw.split('&')
        .filter(|p| !p.is_empty())
        .map(|pair| {
            let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
            Some((decode(name, true)?, decode(value, true)?))
        })
        .collect()
}

fn query(raw: &str, method: &Method<'_>) -> Result<BTreeMap<String, String>, Refusal<'static>> {
    let mut values = BTreeMap::new();
    for (name, value) in pairs(raw).ok_or_else(|| invalid("Malformed query parameters."))? {
        let entry = values.entry(name).or_insert((value, 0));
        entry.1 += 1;
    }
    values
        .into_iter()
        .map(|(name, (value, count))| {
            method.parameter(&name, &value, count > 1)?;
            Ok((name, value))
        })
        .collect()
}

impl Api<'_> {
    /// The checked form of a whole request, or the finished refusal.
    pub fn admit<'a>(
        &self,
        subject: &str,
        request: &'a http::Request<Vec<u8>>,
    ) -> Result<Checked<'a>, Box<Response<Vec<u8>>>> {
        self.check(
            Some(subject),
            Request {
                method: request.method().as_str(),
                escaped_path: request.uri().path(),
                raw_query: request.uri().query().unwrap_or_default(),
                body: request.body(),
                is_json: is_json(request.headers()),
            },
        )
        .map_err(|refusal| Box::new(refused(&refusal)))
    }

    pub fn check<'a>(
        &self,
        subject: Option<&str>,
        request: Request<'a>,
    ) -> Result<Checked<'a>, Refusal<'_>> {
        let mut parts: Vec<_> = request
            .escaped_path
            .strip_prefix(self.prefix)
            .unwrap_or(request.escaped_path)
            .split('/')
            .take(12)
            .collect();
        let mut key = request.method.to_owned();
        let mut project = "";
        let mut verb = "";
        let mut ids = Vec::new();
        if (3..=11).contains(&parts.len()) && parts[0] == "projects" {
            project = parts[1];
            let last = parts.len() - 1;
            if let Some((name, action)) = parts[last].split_once(':') {
                parts[last] = name;
                verb = action;
            }
            for (i, pair) in parts[2..].chunks(2).enumerate() {
                key.push(if i == 0 { ' ' } else { '/' });
                key.push_str(pair[0]);
                if let Some(raw) = pair.get(1) {
                    ids.push(decode(raw, false).ok_or_else(|| invalid("Invalid path."))?);
                    key.push_str("/*");
                }
            }
            if !verb.is_empty() {
                key.push(':');
                key.push_str(verb);
            }
        }
        let method = self.config.authorize(
            subject,
            project,
            verb,
            self.methods.get(key.as_str()),
            self.unserved.get(key.as_str()).copied(),
        )?;
        for (i, id) in ids.iter().enumerate() {
            self.config.check_id(parts[2 + 2 * i], id, self.valid_id)?;
        }
        let query = query(request.raw_query, method)?;
        let body = method.body(request.body, request.is_json)?;
        Ok(Checked {
            key,
            ids,
            query,
            body,
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn numbers_are_written_as_go_does() {
        let text = go_json(&[
            5.0,
            -0.0,
            0.1,
            1e-6,
            1e-7,
            -1.5e-9,
            1e20,
            1.25e21,
            2f64.powi(50) + 0.25,
            1_000_000_000_000_000_200.0,
            2f64.powi(-24),
            0.00015,
        ]);
        assert_eq!(
            text.unwrap(),
            "[5,-0,0.1,0.000001,1e-7,-1.5e-9,100000000000000000000,1.25e+21,1125899906842624.2,1000000000000000300,5.960464477539063e-8,0.00015]"
        );
    }
    #[test]
    fn checks_before_service_dispatch() {
        let api = Api {
            config: Project {
                service: "Test",
                project: "demo",
                owner: "owner",
                locations: &["here"],
            },
            prefix: "/test/v1/",
            methods: BTreeMap::from([
                (
                    "POST locations/*/things/*:run",
                    Method {
                        permission: "test.things.run",
                        query: &["mode"],
                        body_limit: 20,
                    },
                ),
                (
                    "DELETE locations/*/things/*",
                    Method {
                        permission: "test.things.delete",
                        query: &[],
                        body_limit: 0,
                    },
                ),
            ]),
            unserved: BTreeMap::from([("GET locations/*/things/*", "Not here.")]),
            valid_id: |_, id| !id.is_empty() && id != "bad",
        };
        let run = "/test/v1/projects/demo/locations/here/things/a%2Db:run";
        let get = "/test/v1/projects/demo/locations/here/things/a";
        let owner = Some("owner");
        let check = |subject, method, path, raw_query, body| {
            api.check(
                subject,
                Request {
                    method,
                    escaped_path: path,
                    raw_query,
                    body,
                    is_json: true,
                },
            )
        };
        let ok = check(
            owner,
            "POST",
            run,
            "mode=a+b&$alt=json%3Benum-encoding%3Dint",
            b" {} ",
        )
        .unwrap();
        assert_eq!(ok.ids, ["here", "a-b"]);
        assert_eq!(ok.query["mode"], "a b");
        assert_eq!(ok.body, b"{}");
        assert_eq!(ok.key(), "POST locations/*/things/*:run");
        for subject in [None, Some("other")] {
            let denied = check(subject, "POST", run, "unknown", b"").unwrap_err();
            assert_eq!(
                (denied.code, denied.permission),
                (403, Some("test.things.run"))
            );
            assert_eq!(check(subject, "GET", get, "", b"").unwrap_err().code, 403);
        }
        assert_eq!(
            check(owner, "GET", get, "", b"").unwrap_err().message,
            "Not here."
        );
        for (path, code) in [
            (run.replace("demo", "else"), 403),
            (run.replace("here", "there"), 400),
            (run.replace("a%2Db", "bad"), 400),
            (format!("{get}:getIamPolicy"), 501),
            ("projects/".repeat(50), 501),
        ] {
            assert_eq!(
                api.check(
                    owner,
                    Request {
                        method: "POST",
                        escaped_path: &path,
                        raw_query: "",
                        body: b"",
                        is_json: false
                    }
                )
                .unwrap_err()
                .code,
                code
            );
        }
        for q in [
            "mode=x&%6dode=y",
            "other=1",
            "mode=%",
            "alt=xml",
            "mode=a;b",
        ] {
            assert_eq!(check(owner, "POST", run, q, b"").unwrap_err().code, 400);
        }
        assert_eq!(
            check(owner, "POST", run, "", &[0; 21]).unwrap_err().code,
            400
        );
        assert_eq!(
            check(owner, "DELETE", get, "", b"{}").unwrap_err().code,
            400
        );
    }
}
