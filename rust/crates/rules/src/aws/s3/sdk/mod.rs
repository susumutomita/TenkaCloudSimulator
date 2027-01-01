//! Native S3 admission for the local SDK. Keep signed targets separate from
//! the wider set of operations available through simulator access headers.
use crate::aws::shared::sdk::{self, Service, Signature};
use crate::{aws::REGIONS, buckets::Failure};
use alloc::format;

pub mod chunks;
#[derive(Clone, Copy)]
pub struct LocalTls;
/// The bucket that a request names in its host, as the SDKs do on AWS. Only the
/// entrance of a virtual machine knows one: a loopback address has no such host.
#[derive(Clone)]
pub struct HostBucket(pub alloc::string::String);
pub mod endpoint;
mod target;
pub use target::{Query, Target};

pub const LIMIT: usize = 16 << 20;
pub const QUERY_LIMIT: usize = 4096;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Error {
    Mixed,
    Header,
    Unrouted,
    Chunks,
    State,
    Key,
    Stale,
    Signature,
    Delegated,
}

impl Error {
    pub fn failure(self) -> Failure {
        match self {
            Self::Mixed => Failure::new(
                "InvalidRequest",
                "Send the signature or an access token of the simulator, not both.",
            ),
            Self::Header => Failure::new(
                "AuthorizationHeaderMalformed",
                format!(
                    "The Authorization header is not a SigV4 header for this simulator. Its Region has to be one of {}.",
                    REGIONS.join(", ")
                ),
            ),
            Self::Unrouted => Failure::unsupported(
                "TenkaCloud Simulator does not serve this signed S3 request. Its operation, or a query parameter, a header or the spelling of the path, is not supported.",
            ),
            Self::Delegated => Failure::unsupported(
                "This simulator leaves the service to the AWS Emulator, which does not know the roles of the simulator. A role session cannot call the service here.",
            ),
            Self::Chunks => Failure::new(
                "InvalidRequest",
                "The aws-chunked body or its trailing checksum is malformed or incomplete.",
            ),
            Self::State => Failure::new("InternalError", "Identity state could not be read."),
            Self::Key => Failure::new(
                "InvalidAccessKeyId",
                "The local access key and session token are not valid, or their session has ended.",
            ),
            Self::Stale => Failure::new(
                "RequestTimeTooSkewed",
                "The request was signed more than 5 minutes before or after the time of the simulator.",
            ),
            Self::Signature => Failure::new(
                "SignatureDoesNotMatch",
                "The signature does not match the request. Sign the host, every x-amz- header and the SHA-256 of the body with the local secret key.",
            ),
        }
    }
}

/// Select the error protocol, independently of whether the header is valid.
/// Only reserved simulator credentials enter SDK authentication.
pub fn signed(authorization: &str) -> bool {
    authorization
        .split_once("Credential=")
        .and_then(|(_, s)| s.split('/').nth(3))
        == Some("s3")
}

pub fn parse(header: &str) -> Result<Signature<'_>, Error> {
    sdk::parse_scope(header)
        .filter(|s| {
            s.service == Service::S3 && (s.key == "TCSIMOPERATOR" || s.key.starts_with("TCSIMASIA"))
        })
        .ok_or(Error::Header)
}

pub fn signed_names<'a>(names: &str, present: impl Iterator<Item = &'a str>) -> Result<(), Error> {
    let signed = |name: &str| names.split(';').any(|n| n == name);
    if !sdk::valid_names(names)
        || !signed("host")
        || !signed("x-amz-date")
        || present
            .filter(|h| h.starts_with("x-amz-") && *h != "x-amz-content-sha256")
            .any(|h| !signed(h))
    {
        return Err(Error::Signature);
    }
    Ok(())
}

pub fn lifetime(signed: i64, now: i64, expires: Option<i64>) -> Result<(), Error> {
    if !sdk::fresh(now, signed) {
        return Err(Error::Stale);
    }
    if expires.is_some_and(|t| now >= t) {
        return Err(Error::Key);
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn lifetime_includes_five_minutes_but_not_the_session_deadline() {
        let now = 900_000;
        for signed in [600_000, 1_200_000] {
            assert_eq!(lifetime(signed, now, Some(now + 1)), Ok(()));
            assert_eq!(lifetime(signed, now, Some(now)), Err(Error::Key));
        }
        assert_eq!(lifetime(599_999, now, None), Err(Error::Stale));
    }

    #[test]
    fn local_failures_keep_distinct_wire_codes() {
        assert_eq!(Error::Header.failure().code, "AuthorizationHeaderMalformed");
        assert_eq!(Error::Unrouted.failure().code, "NotImplemented");
        assert_eq!(Error::Stale.failure().code, "RequestTimeTooSkewed");
        assert_eq!(Error::Key.failure().code, "InvalidAccessKeyId");
        assert_eq!(Error::Signature.failure().code, "SignatureDoesNotMatch");
    }
}
