//! Admission rules for the simulator's local SDK credential surface.
use alloc::collections::BTreeMap;

pub mod s3;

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
    S3,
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
            Self::S3 => "s3",
        }
    }
    pub fn matches(self, method: &str, path: &str, mime: &str, target: &str) -> bool {
        if self != Self::Lambda && method != "POST" {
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
            Self::S3 => false,
            Self::Waf => {
                path == "/"
                    && target.starts_with(crate::waf::TARGET)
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

fn parse_scope(header: &str) -> Option<Signature<'_>> {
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
    let service = match parts.next()? {
        "lambda" => Service::Lambda,
        "iam" => Service::Iam,
        "cloudformation" => Service::CloudFormation,
        "s3" => Service::S3,
        "elasticloadbalancing" => Service::Elb,
        "ec2" => Service::Ec2,
        "wafv2" => Service::Waf,
        "sts" => Service::Sts,
        "ssm" => Service::Ssm,
        "kms" => Service::Kms,
        _ => return None,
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
    Some(Signature {
        key,
        date,
        region,
        service,
        scope,
        headers,
        signature,
    })
}

fn valid_names(headers: &str) -> bool {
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
pub fn sts_action(fields: &Fields) -> Result<&str, QueryError> {
    let get = |name: &str| fields.get(name).map(|v| v.as_str()).unwrap_or_default();
    if get("Version") != "2011-06-15" {
        return Err(QueryError::invalid("Use STS Version 2011-06-15."));
    }
    let action = get("Action");
    if !matches!(action, "AssumeRole" | "GetCallerIdentity") {
        return Err(QueryError(
            501,
            "NotImplemented",
            "Only GetCallerIdentity and AssumeRole are implemented.",
        ));
    }
    for key in fields.keys().map(|v| v.as_str()) {
        if !(matches!(key, "Action" | "Version")
            || action == "AssumeRole"
                && matches!(
                    key,
                    "RoleArn" | "RoleSessionName" | "DurationSeconds" | "ExternalId"
                ))
        {
            return Err(QueryError::invalid("Unsupported STS Query field."));
        }
    }
    Ok(action)
}

pub struct Assume<'a> {
    pub role: &'a str,
    pub name: &'a str,
    pub external: &'a str,
    pub duration: i64,
}
pub const DENIED: QueryError = QueryError(
    403,
    "AccessDenied",
    "The caller is not authorized to assume this role.",
);
pub fn assume(fields: &Fields) -> Result<Assume<'_>, QueryError> {
    let get = |name: &str| fields.get(name).map(|v| v.as_str()).unwrap_or_default();
    let supported = |c: u8| c.is_ascii_alphanumeric() || b"_+=,.@-".contains(&c);
    let name = get("RoleSessionName");
    if !(2..=64).contains(&name.len()) || !name.bytes().all(supported) {
        return Err(QueryError::invalid(
            "RoleSessionName must contain 2–64 supported characters.",
        ));
    }
    let external = get("ExternalId");
    if fields.contains_key("ExternalId")
        && (!(2..=1224).contains(&external.len())
            || !external
                .bytes()
                .all(|b| supported(b) || matches!(b, b':' | b'/')))
    {
        return Err(QueryError::invalid(
            "ExternalId must contain 2–1224 supported characters.",
        ));
    }
    let duration = match fields.get("DurationSeconds") {
        None => 3600,
        Some(s) => s
            .parse::<i64>()
            .ok()
            .filter(|v| (900..=43200).contains(v))
            .ok_or_else(|| {
                QueryError::invalid("DurationSeconds must be an integer from 900 to 43200.")
            })?,
    };
    let role = get("RoleArn")
        .strip_prefix(crate::roles::PREFIX)
        .ok_or(DENIED)?;
    if !crate::roles::role_name(role) || role == crate::policy::ADMINISTRATOR {
        return Err(DENIED);
    }
    Ok(Assume {
        role,
        name,
        external,
        duration,
    })
}
pub fn duration_allowed(duration: i64, limit: i64, chained: bool) -> Result<(), QueryError> {
    if duration > limit || chained && duration > 3600 {
        return Err(QueryError::invalid(
            "Duration exceeds the role or role-chaining limit.",
        ));
    }
    Ok(())
}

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
