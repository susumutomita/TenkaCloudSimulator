//! Official catalog routing, independent of authorization. The signing scope
//! is a selector only. Native EC2 dispatches selected operations explicitly.
use crate::{Route, Service, rest};
use http::Request;
use std::collections::BTreeMap;
mod bind;
#[cfg(test)]
mod tests;

pub struct Index {
    services: Vec<Service>,
    // A legacy alias can route requests but isn't a separately listed service.
    listed: usize,
    targets: BTreeMap<String, usize>,
    signing: BTreeMap<String, Vec<Routes>>,
    queries: BTreeMap<String, usize>,
}

struct Routes {
    service: usize,
    routes: Vec<rest::Route>,
}

pub struct Resolved<'a> {
    pub service: &'a Service,
    pub name: String,
    pub labels: BTreeMap<String, String>,
}

pub struct Refusal<'a> {
    pub service: Option<&'a Service>,
    pub code: &'static str,
    pub status: u16,
    pub message: String,
}

pub(crate) fn header<'a>(r: &'a Request<Vec<u8>>, key: &str) -> &'a str {
    // A nonempty malformed selector must not permit an unsigned fallback.
    r.headers()
        .get(key)
        .map_or("", |v| std::str::from_utf8(v.as_bytes()).unwrap_or("�"))
}

pub fn credential_service(r: &Request<Vec<u8>>) -> &str {
    let auth = header(r, "authorization");
    let Some((_, tail)) = auth.split_once("Credential=") else {
        return "";
    };
    let scope = tail.split_once(',').map_or(tail, |(s, _)| s).trim();
    let mut parts = scope.split('/');
    let Some(service) = parts.nth(3) else {
        return "";
    };
    if parts.next().is_some() && parts.next().is_none() {
        service
    } else {
        ""
    }
}

pub fn rest_service(r: &Request<Vec<u8>>) -> &str {
    if header(r, "authorization").is_empty() {
        header(r, "x-simulator-service")
    } else {
        credential_service(r)
    }
}

fn foreign(model: &str, arn: Option<&String>) -> bool {
    let Some(arn) = arn.filter(|a| !a.is_empty()) else {
        return false;
    };
    if !matches!(model, "ivs" | "ivs-realtime") {
        return false;
    }
    let kind = arn.splitn(6, ':').nth(5).and_then(|s| s.split('/').next());
    let realtime = matches!(
        kind,
        Some(
            "composition"
                | "encoder-configuration"
                | "ingest-configuration"
                | "public-key"
                | "stage"
                | "storage-configuration"
        )
    );
    realtime != (model == "ivs-realtime")
}

impl<'a> Refusal<'a> {
    fn unknown(service: Option<&'a Service>, status: u16, message: impl Into<String>) -> Self {
        Self {
            service,
            code: "UnknownOperationException",
            status,
            message: message.into(),
        }
    }
}

impl Index {
    pub fn services(&self) -> &[Service] {
        &self.services[..self.listed]
    }
    pub fn owns(&self, r: &Request<Vec<u8>>) -> bool {
        let target = header(r, "x-amz-target");
        if !target.is_empty() {
            return target.rsplit_once('.').is_some_and(|(prefix, _)| {
                !prefix.is_empty() && self.targets.contains_key(prefix)
            });
        }
        let signing = rest_service(r);
        if self.cbor(r).is_some() || crate::dispatch::question::find(self, r).is_some() {
            return true;
        }
        self.signing.contains_key(signing)
            || self
                .queries
                .get(signing)
                .is_some_and(|&i| self.services[i].model().metadata.protocol != "ec2")
    }
    pub fn query(&self, r: &Request<Vec<u8>>) -> Option<&Service> {
        if !header(r, "x-amz-target").is_empty() {
            return None;
        }
        self.queries
            .get(rest_service(r))
            .map(|&i| &self.services[i])
    }

    /// Query callers use query() and the form action dispatcher instead.
    pub fn resolve(&self, r: &Request<Vec<u8>>) -> Result<Resolved<'_>, Refusal<'_>> {
        let target = header(r, "x-amz-target");
        let absent = || Refusal::unknown(None, 404, "No catalog service owns this request.");
        let (service, name, labels) = if !target.is_empty() {
            let (prefix, name) = target.rsplit_once('.').ok_or_else(absent)?;
            let &idx = self
                .targets
                .get(target)
                .or_else(|| self.targets.get(prefix))
                .ok_or_else(absent)?;
            let service = &self.services[idx];
            if r.method() != http::Method::POST || r.uri().path() != "/" {
                return Err(Refusal {
                    service: Some(service),
                    code: "SerializationException",
                    status: 400,
                    message: "Use POST on the regional root for JSON protocol operations.".into(),
                });
            }
            (service, name, BTreeMap::new())
        } else {
            let candidates = self.signing.get(rest_service(r)).ok_or_else(absent)?;
            let bindings = rest::Bindings::new(r);
            let mut best = None;
            let mut literals = 0;
            for candidate in candidates {
                let service = &self.services[candidate.service];
                for route in &candidate.routes {
                    if best.is_some() && route.literals <= literals {
                        continue;
                    }
                    if let Some(labels) = route.matches(&bindings)
                        && !foreign(&service.definition().model, labels.get("resourceArn"))
                    {
                        literals = route.literals;
                        best = Some((service, route.op.as_str(), labels));
                    }
                }
            }
            best.ok_or_else(|| {
                Refusal::unknown(
                    Some(&self.services[candidates[0].service]),
                    404,
                    "No official operation matches this method and path.",
                )
            })?
        };
        match service.route(name) {
            Route::Declared { .. } => Ok(Resolved {
                service,
                name: name.into(),
                labels,
            }),
            Route::OfficialOnly => Err(Refusal::unknown(
                Some(service),
                501,
                format!(
                    "The simulator does not implement {} {name}.",
                    service.definition().title
                ),
            )),
            Route::Unknown => Err(Refusal::unknown(
                Some(service),
                400,
                format!("Unknown operation {name}."),
            )),
        }
    }
}

impl Index {
    /// The bytes that the operation of this request accepts as its body. Most
    /// have the common limit. An upload declares its own.
    pub fn body_limit(&self, r: &Request<Vec<u8>>) -> usize {
        let declared = self.resolve(r).ok().and_then(|found| {
            let Route::Declared { spec, .. } = found.service.route(&found.name) else {
                return None;
            };
            spec["BodyLimit"].as_u64()
        });
        declared.map_or(crate::form::MAX_REQUEST_BYTES, |bytes| bytes as usize)
    }

    pub(crate) fn cbor(&self, r: &Request<Vec<u8>>) -> Option<&Service> {
        if header(r, "smithy-protocol") != "rpc-v2-cbor" || !header(r, "x-amz-target").is_empty() {
            return None;
        }
        let signing = rest_service(r);
        // CBOR scans bindings sorted by model name after registration.
        self.services()
            .iter()
            .find(|s| s.model().metadata.protocol == "json" && s.model().signing_name() == signing)
    }
}
