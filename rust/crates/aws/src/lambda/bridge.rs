//! The Python SDK has no network transport. Construct a fresh native request
//! for each operation, with only the saved execution role and function region.
use crate::parameters::{
    Principal,
    wire::{Fields, encode, normalize},
};
use http::{Request, Response};
use rusqlite::Connection;
use serde::Serialize;
use serde_json::{Value, json, value::RawValue};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::{policy, roles};

mod bucket;
mod object;
#[cfg(test)]
mod tests;

const CAPACITY: usize = 48 << 10;
type Native = Response<Vec<u8>>;
type Reply = Vec<u8>;

pub(crate) fn modules() -> BTreeMap<String, Vec<u8>> {
    macro_rules! files {
        ($($file:literal),+) => {
            BTreeMap::from([$((
                String::from($file),
                include_bytes!(concat!("../../../../../internal/aws/bridge/", $file)).to_vec(),
            )),+])
        };
    }
    files!(
        "boto3.py",
        "cfnresponse.py",
        "botocore/__init__.py",
        "botocore/exceptions.py",
        "http/__init__.py",
        "http/client.py"
    )
}

fn failure(code: &str, message: &str, status: u16) -> Reply {
    encode(&json!({"error":{"code":code,"message":message,"status":status}})).into_bytes()
}
fn invalid(message: &str) -> Reply {
    failure("InvalidRequest", message, 400)
}
fn malformed() -> Reply {
    failure("ServiceException", "Invalid local service response.", 500)
}
fn failed(status: u16) -> Reply {
    failure(
        "ServiceException",
        "Local service operation failed.",
        status,
    )
}
fn large() -> Reply {
    failure(
        "EntityTooLarge",
        "Local SDK native responses support at most 48 KiB before capability encoding.",
        400,
    )
}
fn result<T: Serialize>(value: T) -> Reply {
    // Escape line separators but retain literal HTML characters as in Go's
    // Encoder.SetEscapeHTML(false). The byte count determines S3 page size.
    let Ok(json) = serde_json::to_string(&value) else {
        return malformed();
    };
    format!(r#"{{"result":{json}}}"#)
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029")
        .into_bytes()
}
struct Gateway<'a> {
    writer: Option<&'a crate::cfn::custom_s3::Request>,
    db: &'a mut Connection,
    host: &'a dyn Host,
    principal: &'a str,
    region: &'a str,
}
impl Gateway<'_> {
    fn request(&self, method: &str, path: &str) -> http::request::Builder {
        Request::builder()
            .method(method)
            .uri(path)
            .header("x-simulator-principal", self.principal)
            .header("x-simulator-region", self.region)
    }
    fn s3(&mut self, req: http::Result<Request<Vec<u8>>>) -> Result<Native, Reply> {
        let mut req = req.map_err(|_| invalid("Invalid local request path."))?;
        if matches!(req.method().as_str(), "PUT" | "DELETE" | "POST")
            && let Some(writer) = self.writer
        {
            req.extensions_mut().insert(writer.clone());
        }
        let res = crate::buckets::handle(self.db, self.host, self.principal, self.region, &req)
            .ok_or_else(malformed)?;
        Ok(res)
    }
    fn ssm(&mut self, op: &str, parameters: &RawValue, key: Option<&[u8; 32]>) -> Reply {
        let Ok(req) = self
            .request("POST", "/")
            .header("content-type", "application/x-amz-json-1.1")
            .header("x-amz-target", format!("AmazonSSM.{op}"))
            .body(parameters.get().as_bytes().to_vec())
        else {
            return invalid("Invalid local request path.");
        };
        let res = crate::ssm::handle(
            self.db,
            self.host,
            key,
            Principal::Local(self.principal),
            &req,
        );
        if res.body().len() > CAPACITY {
            return large();
        }
        let status = res.status().as_u16();
        let parsed = serde_json::from_slice::<Value>(res.body());
        if status >= 300 {
            if let Ok(val) = parsed
                && let Some(code) = val["__type"].as_str().filter(|v| !v.is_empty())
            {
                return failure(code, val["message"].as_str().unwrap_or_default(), status);
            }
            return failed(status);
        }
        let Ok(Value::Object(mut map)) = parsed else {
            return malformed();
        };
        map.insert("ResponseMetadata".into(), json!({"HTTPStatusCode":status}));
        result(map)
    }
}

fn envelope(data: &[u8]) -> Result<(String, String, String, &RawValue), Reply> {
    let bad = || invalid("Use a local capability request object.");
    let fields = serde_json::from_slice::<Option<Fields<'_>>>(data)
        .map_err(|_| bad())?
        .unwrap_or(Fields(Vec::new()));
    let (mut service, mut op, mut region) = (String::new(), String::new(), String::new());
    let mut parameters = None;
    let mut unknown = false;
    for (k, v) in fields.0 {
        unknown |= !matches!(
            k.as_str(),
            "service" | "operation" | "region" | "parameters"
        );
        let dest = match k.to_ascii_lowercase().as_str() {
            "service" => &mut service,
            "operation" => &mut op,
            "region" => &mut region,
            "parameters" => {
                parameters = Some(v);
                continue;
            }
            _ => continue,
        };
        if v.get() != "null" {
            *dest = serde_json::from_str(v.get()).map_err(|_| bad())?
        }
    }
    if unknown {
        return Err(invalid("Transport and identity overrides are unsupported."));
    }
    Ok((service, op, region, parameters.unwrap_or(RawValue::NULL)))
}

#[cfg(any(test, target_family = "wasm"))]
pub(crate) fn exchange(
    db: &mut Connection,
    host: &dyn Host,
    role: &str,
    region: &str,
    body: &[u8],
    key: Option<&[u8; 32]>,
) -> Reply {
    scoped_exchange(db, host, role, region, body, key, None)
}
pub(crate) fn scoped_exchange(
    db: &mut Connection,
    host: &dyn Host,
    role: &str,
    region: &str,
    body: &[u8],
    key: Option<&[u8; 32]>,
    writer: Option<&crate::cfn::custom_s3::Request>,
) -> Reply {
    let Some(principal) = role
        .strip_prefix(roles::PREFIX)
        .filter(|name| roles::role_name(name) && !policy::is_administrator(name))
    else {
        return failure(
            "AccessDeniedException",
            "Invalid saved execution-role or region context.",
            403,
        );
    };
    let data = normalize(body);
    let (service, op, requested, parameters) = match envelope(&data) {
        Ok(fields) => fields,
        Err(e) => return e,
    };
    if !requested.is_empty() && requested != region {
        return invalid("The local SDK is bound to the function region.");
    }
    let Ok(Fields(fields)) = serde_json::from_str(parameters.get()) else {
        return invalid("Parameters must be an object.");
    };
    let mut gateway = Gateway {
        writer,
        db,
        host,
        principal,
        region,
    };
    match (service.as_str(), op.as_str()) {
        ("ssm", "GetParameter" | "GetParameters") => gateway.ssm(&op, parameters, key),
        ("s3", "PutObject" | "GetObject" | "DeleteObject") => {
            object::call(&mut gateway, &op, fields)
        }
        ("s3", "ListObjectsV2" | "DeleteObjects") => bucket::call(&mut gateway, &op, fields),
        _ => failure(
            "NotImplementedException",
            "Only declared SSM/S3 execution-role operations are supported.",
            501,
        ),
    }
}
