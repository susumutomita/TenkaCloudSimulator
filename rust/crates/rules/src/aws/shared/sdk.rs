//! Admission rules for the simulator's local SDK credential surface.
use alloc::{collections::BTreeMap, format, string::String};

pub mod routes;

pub use crate::aws::s3::sdk as s3;
pub use crate::aws::sts::{Assume, DENIED, assume, duration_allowed, sts_action};

/// Go sts_signature.go limits reserved SDK requests before service dispatch.
/// This includes CloudFormation even though its Query parser accepts 1 MiB.
pub const SIGNED_BODY_LIMIT: usize = 256 << 10;

/// The address that the connection of a request arrived on, and whether it
/// speaks TLS. No header can change either.
#[derive(Clone, Copy, Debug)]
pub struct Arrived {
    pub address: core::net::SocketAddr,
    pub secure: bool,
}
impl Arrived {
    /// The address when it is a numeric loopback one.
    pub fn loopback(&self) -> Option<core::net::SocketAddr> {
        (self.address.ip().is_loopback() && self.address.port() != 0).then_some(self.address)
    }

    /// Where this process serves its data planes to the same client.
    pub fn origin(&self) -> Option<String> {
        let scheme = if self.secure { "https" } else { "http" };
        self.loopback()
            .map(|address| format!("{scheme}://{address}"))
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Service {
    Sts,
    Iam,
    Lambda,
    CloudFormation,
    Ec2,
    Elb,
    Waf,
    Ssm,
    Kms,
    Ecr,
    S3,
    /// A service that only a route of the operator admits.
    Routed(&'static routes::Routed),
    /// The data channel of a session of Systems Manager.
    Messages,
}
impl Service {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Sts => "sts",
            Self::Iam => "iam",
            Self::Lambda => "lambda",
            Self::Ec2 => "ec2",
            Self::Elb => "elasticloadbalancing",
            Self::Waf => "wafv2",
            Self::CloudFormation => "cloudformation",
            Self::Ssm => "ssm",
            Self::Kms => "kms",
            Self::Ecr => "ecr",
            Self::S3 => "s3",
            Self::Routed(service) => service.name,
            Self::Messages => "ssmmessages",
        }
    }
    pub fn matches(self, method: &str, path: &str, mime: &str, target: &str) -> bool {
        if !matches!(self, Self::Lambda | Self::Messages) && method != "POST" {
            return false;
        }
        match self {
            Self::Sts
                if matches!(
                    path,
                    "/_simulator/v1/console-handoffs" | "/_simulator/v1/terminal-handoffs"
                ) =>
            {
                mime == "application/json" && target.is_empty()
            }
            Self::Sts | Self::Iam | Self::CloudFormation | Self::Elb | Self::Ec2 => {
                path == "/"
                    && target.is_empty()
                    && mime.starts_with("application/x-www-form-urlencoded")
            }
            // Native S3 requires its own route and canonical query checks.
            Self::Lambda => {
                crate::lambda::signed_path(method, path)
                    && target.is_empty()
                    && matches!(
                        mime,
                        "" | "application/json"
                            | "application/octet-stream"
                            | "binary/octet-stream"
                    )
            }
            Self::S3 | Self::Routed(_) => false,
            // The path and its query have one exact form. The caller checks it.
            Self::Messages => method == "GET" && target.is_empty(),
            Self::Waf => {
                path == "/"
                    && target.starts_with(crate::waf::TARGET)
                    && mime == "application/x-amz-json-1.1"
            }
            Self::Ecr => {
                path == "/"
                    && target.starts_with(crate::aws::ecr::TARGET)
                    && mime == "application/x-amz-json-1.1"
            }
            Self::Kms => {
                path == "/"
                    && target == "TrentService.DescribeKey"
                    && mime == "application/x-amz-json-1.1"
            }
            Self::Ssm => {
                path == "/"
                    && target.starts_with("AmazonSSM.")
                    && mime == "application/x-amz-json-1.1"
            }
        }
    }
}

pub struct Signature<'a> {
    pub key: &'a str,
    pub date: &'a str,
    pub region: &'a str,
    pub service: Service,
    pub scope: &'a str,
    pub headers: &'a str,
    pub signature: [u8; 32],
}

/// The key of the operator of this simulator.
pub const OPERATOR: &str = "TCSIMOPERATOR";

pub fn reserved(header: &str) -> bool {
    header.contains("Credential=TCSIMOPERATOR/") || header.contains("Credential=TCSIMASIA")
}

pub fn parse(header: &str) -> Option<Signature<'_>> {
    let sig = parse_scope(header)?;
    if sig.service == Service::S3 || !valid_names(sig.headers) {
        return None;
    }
    Some(sig)
}

/// The service of an intact signature that has no owner for it, when the
/// operator routed others. This says nothing about the key.
pub fn unserved<'a>(header: &'a str, routes: &routes::Routes) -> Option<&'a str> {
    const NATIVE: [&str; 3] = ["cloudtrail", "cognito-idp", "ssmmessages"];
    let (sig, name) = parse_parts(header)?;
    let native = NATIVE.contains(&name)
        || sig.is_some_and(|sig| {
            !matches!(sig.service, Service::Routed(_))
                || routes.enabled(name) && sig.key == OPERATOR
        });
    (!routes.is_empty() && !native).then_some(name)
}

pub(in crate::aws) fn parse_scope(header: &str) -> Option<Signature<'_>> {
    parse_parts(header)?.0
}

/// A signature with the name of its service, and the same signature for a
/// service that signed requests can have here.
fn parse_parts(header: &str) -> Option<(Option<Signature<'_>>, &str)> {
    if header.len() > 4096 {
        return None;
    }
    let mut fields = BTreeMap::new();
    for part in header.strip_prefix("AWS4-HMAC-SHA256 ")?.split(',') {
        let (key, value) = part.trim().split_once('=')?;
        if value.is_empty() || fields.insert(key, value).is_some() {
            return None;
        }
    }
    if fields.len() != 3 {
        return None;
    }
    let (key, scope) = fields.get("Credential")?.split_once('/')?;
    let mut parts = scope.split('/');
    let date = parts.next()?;
    let region = parts.next()?;
    let name = parts.next()?;
    let service = match name {
        "lambda" => Some(Service::Lambda),
        "iam" => Some(Service::Iam),
        "cloudformation" => Some(Service::CloudFormation),
        "s3" => Some(Service::S3),
        "elasticloadbalancing" => Some(Service::Elb),
        "ec2" => Some(Service::Ec2),
        "wafv2" => Some(Service::Waf),
        "sts" => Some(Service::Sts),
        "ssm" => Some(Service::Ssm),
        "kms" => Some(Service::Kms),
        "ssmmessages" => Some(Service::Messages),
        "ecr" => Some(Service::Ecr),
        name => routes::routed(name).map(Service::Routed),
    };
    if !key.starts_with("TCSIM")
        || date.len() != 8
        || !matches!(
            region,
            "us-east-1" | "us-west-2" | "ap-northeast-1" | "eu-west-1"
        )
        || parts.next()? != "aws4_request"
        || parts.next().is_some()
    {
        return None;
    }
    let hex = fields.get("Signature")?;
    if hex.len() != 64 || !hex.bytes().all(|c| c.is_ascii_hexdigit()) {
        return None;
    }
    let mut signature = [0; 32];
    for (i, byte) in signature.iter_mut().enumerate() {
        *byte = u8::from_str_radix(&hex[2 * i..2 * i + 2], 16).ok()?;
    }
    let headers = *fields.get("SignedHeaders")?;
    let signature = service.map(|service| Signature {
        key,
        date,
        region,
        service,
        scope,
        headers,
        signature,
    });
    Some((signature, name))
}

pub(in crate::aws) fn valid_names(headers: &str) -> bool {
    let mut previous = "";
    let mut count = 0;
    for name in headers.split(';') {
        if previous >= name
            || !name
                .bytes()
                .all(|b| b == b'-' || b.is_ascii_lowercase() || b.is_ascii_digit())
        {
            return false;
        }
        previous = name;
        count += 1;
    }
    (2..=64).contains(&count)
}

pub const UNIQUE: [&str; 8] = [
    "content-type",
    "x-amz-target",
    "x-amz-date",
    "x-amz-security-token",
    "x-amz-content-sha256",
    "x-simulator-principal",
    "x-simulator-service",
    "x-simulator-region",
];
pub const BOUND: [&str; 5] = [
    "x-amz-security-token",
    "x-amz-target",
    "x-simulator-principal",
    "x-simulator-region",
    "x-simulator-service",
];
pub fn fresh(now: i64, signed: i64) -> bool {
    now.abs_diff(signed) <= 300_000
}

#[derive(Debug, PartialEq, Eq)]
pub struct QueryError(pub u16, pub &'static str, pub &'static str);
impl QueryError {
    pub fn invalid(message: &'static str) -> Self {
        Self(400, "ValidationError", message)
    }
}
pub type Fields = BTreeMap<alloc::string::String, alloc::string::String>;
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn regional_service_protocols() {
        const JSON: &str = "application/x-amz-json-1.1";
        const FORM: &str = "application/x-www-form-urlencoded; charset=utf-8";
        const ACL: &str = "AWSWAF_20190729.GetWebACL";
        for service in [Service::Elb, Service::Ec2] {
            assert!(service.matches("POST", "/", FORM, ""));
            assert!(!service.matches("POST", "/", FORM, ACL));
            assert!(!service.matches("POST", "/_elb/us-east-1/app/80/", FORM, ""));
            assert!(!service.matches("GET", "/", FORM, ""));
        }
        assert!(Service::Waf.matches("POST", "/", JSON, ACL));
        assert!(!Service::Waf.matches("POST", "/", FORM, ACL));
        assert!(!Service::Waf.matches("POST", "/", JSON, "AmazonSSM.GetParameter"));
        const IMAGES: &str = "AmazonEC2ContainerRegistry_V20150921.ListImages";
        assert!(Service::Ecr.matches("POST", "/", JSON, IMAGES));
        assert!(!Service::Ecr.matches("POST", "/", FORM, IMAGES));
        assert!(!Service::Ecr.matches("POST", "/v2/", JSON, IMAGES));
        assert!(!Service::Ecr.matches("POST", "/", JSON, ACL));
    }
    #[test]
    fn scoped_admission() {
        assert!(fresh(0, -300000));
        assert!(!fresh(0, 300001));
        assert!(Service::Ssm.matches(
            "POST",
            "/",
            "application/x-amz-json-1.1",
            "AmazonSSM.GetParameter"
        ));
        assert!(!Service::Iam.matches(
            "POST",
            "/",
            "application/x-amz-json-1.1",
            "AmazonSSM.GetParameter"
        ));
        assert!(!Service::Ssm.matches(
            "GET",
            "/",
            "application/x-amz-json-1.1",
            "AmazonSSM.GetParameter"
        ));
    }
}
