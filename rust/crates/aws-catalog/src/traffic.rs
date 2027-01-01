//! What a service serves at paths that its official model does not have, such
//! as the FHIR endpoint of a data store. AWS records no management event for
//! such a request, and each function writes its whole answer.
use crate::{
    Service,
    attach::Platform,
    authorize::Policy,
    generate::{Entropy, Generator},
    raw::Fault,
    region,
    route::{Index, header},
    value::Failure,
};
use http::{Request, Response};
use rusqlite::Connection;
use tenka_sim_rules::sdk::Arrived;
use time::OffsetDateTime;

pub struct Traffic {
    pub model: &'static str,
    /// Whether the request is one of these. It has no `X-Amz-Target`.
    pub owns: fn(&Request<Vec<u8>>) -> bool,
    pub serve: fn(&mut Visit<'_>) -> Response<Vec<u8>>,
}
impl Traffic {
    pub fn finds(&self, request: &Request<Vec<u8>>) -> bool {
        header(request, "x-amz-target").is_empty() && (self.owns)(request)
    }
}

/// What the function works with.
pub struct Visit<'a> {
    pub request: &'a Request<Vec<u8>>,
    pub services: &'a Index,
    pub model: &'static str,
    pub db: &'a Connection,
    pub regions: &'a [String],
    pub account: &'a str,
    pub principal: &'a str,
    pub now: OffsetDateTime,
    pub entropy: &'a mut dyn Entropy,
    pub policy: &'a mut dyn Policy,
    pub platform: &'a dyn Platform,
}

impl Visit<'_> {
    pub fn service(&self) -> Result<&Service, Failure> {
        self.services
            .services()
            .iter()
            .find(|service| service.definition().model == self.model)
            .ok_or_else(crate::authorize::internal)
    }

    pub fn region(&self) -> Result<String, Failure> {
        Ok(region::region(self.service()?, self.request, self.regions)?)
    }

    /// The text of a header, empty when the request does not have it.
    pub fn header(&self, name: &str) -> &str {
        header(self.request, name)
    }

    /// The decoded path.
    pub fn path(&self) -> String {
        path(self.request)
    }

    /// The decision of IAM, which the answer carries in a header.
    pub fn decide(&mut self, action: &str, resource: &str) -> Result<String, Failure> {
        self.policy.decide(self.principal, action, resource)
    }

    /// The address of this process for the same client, or nothing when the
    /// request did not arrive on a numeric loopback socket.
    pub fn origin(&self) -> Option<String> {
        origin(self.request)
    }

    /// The clock of stored times, which have milliseconds.
    pub fn clock(&self) -> OffsetDateTime {
        crate::rds::clock(self.now)
    }

    /// A new identifier of a declared format such as `uuid`.
    pub fn issue(&mut self, format: &str) -> Result<String, Failure> {
        Generator::parse(format)
            .and_then(|generator| generator.issue("", self.entropy))
            .map_err(|_| crate::authorize::internal())
    }
}

pub fn path(request: &Request<Vec<u8>>) -> String {
    percent_encoding::percent_decode_str(request.uri().path())
        .decode_utf8_lossy()
        .into_owned()
}

pub fn origin(request: &Request<Vec<u8>>) -> Option<String> {
    request.extensions().get::<Arrived>()?.origin()
}

/// What IAM answers a denied request with.
pub fn denied(decision: &str) -> Failure {
    Fault {
        kind: "denied".into(),
        message: format!("IAM evaluation: {decision}"),
    }
    .into()
}
