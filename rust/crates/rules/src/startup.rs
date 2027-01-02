//! Standalone option invariants, evaluated before activating providers.
use alloc::{collections::BTreeMap, format, string::String};
use core::net::{IpAddr, SocketAddr};

pub mod flags;
pub mod standalone;

type Check = Result<(), String>;

fn lower_label(value: &str, max: usize) -> bool {
    (1..=max).contains(&value.len())
        && value
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

pub(crate) fn bedrock_id(value: &str) -> bool {
    let mut parts = value.split(':');
    let name = parts.next().unwrap_or_default();
    (2..=4).contains(&name.split('.').count())
        && name.split('.').all(|s| lower_label(s, 63))
        && parts.clone().count() <= 2
        && parts.all(|s| lower_label(s, 63))
}

fn ollama_model(value: &str) -> bool {
    fn segment(s: &str) -> bool {
        (1..=128).contains(&s.len())
            && s.as_bytes()[0].is_ascii_alphanumeric()
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'))
    }
    let (name, tag) = value
        .split_once(':')
        .map_or((value, None), |(name, tag)| (name, Some(tag)));
    let lower = value.to_ascii_lowercase();
    name.split('/').count() <= 3
        && name.split('/').all(segment)
        && tag.is_none_or(segment)
        && !lower.ends_with(":cloud")
        && !lower.ends_with("-cloud")
}

pub fn port(value: &str) -> bool {
    value
        .as_bytes()
        .first()
        .is_some_and(|b| matches!(b, b'1'..=b'9'))
        && value.parse::<u16>().is_ok()
}

/// The loopback listener that an Ollama URL names. None when it could be any
/// other place.
pub fn ollama_address(raw: &str) -> Option<SocketAddr> {
    let (scheme, rest) = raw.split_once("://")?;
    let rest = rest.strip_suffix('#').unwrap_or(rest);
    let (host, number) = rest.strip_suffix('/').unwrap_or(rest).rsplit_once(':')?;
    let ip = match host.strip_prefix('[').and_then(|s| s.strip_suffix(']')) {
        Some(ip) => ip,
        None if !host.contains(':') => host,
        _ => return None,
    };
    let ip = ip.parse::<IpAddr>().ok()?.to_canonical();
    if !scheme.eq_ignore_ascii_case("http") || !port(number) || !ip.is_loopback() {
        return None;
    }
    Some(SocketAddr::new(ip, number.parse().ok()?))
}

#[derive(Default)]
pub struct Bedrock<'a> {
    pub backend: Option<&'a str>,
    pub unauthenticated: bool,
    pub url: Option<&'a str>,
    pub helper: bool,
    pub apple_supported: bool,
    pub models: &'a [String],
    pub claude: &'a [String],
    pub timeout_ns: Option<i64>,
    pub concurrency: Option<i64>,
}

fn mappings<'a>(flag: &str, entries: &'a [String]) -> Result<BTreeMap<&'a str, &'a str>, String> {
    let mut map = BTreeMap::new();
    for entry in entries {
        let Some((id, tag)) = entry
            .split_once('=')
            .filter(|(id, tag)| !id.is_empty() && !tag.is_empty())
        else {
            return Err(format!("--{flag} must be MODEL_ID=LOCAL_MODEL"));
        };
        if map.insert(id, tag).is_some() {
            return Err(format!("--{flag} maps {id} more than once"));
        }
    }
    Ok(map)
}

impl Bedrock<'_> {
    pub fn validate(&self) -> Check {
        let count = self.models.len() + self.claude.len();
        let Some(backend) = self.backend else {
            if self.url.is_some()
                || self.helper
                || count > 0
                || self.timeout_ns.is_some()
                || self.concurrency.is_some()
            {
                return Err("Bedrock Runtime flags require --bedrock-runtime-backend".into());
            }
            return Ok(());
        };
        if self.unauthenticated {
            return Err("--bedrock-runtime-backend requires authenticated access; cannot combine with --unsafe-no-auth".into());
        }
        match backend {
            "ollama" => {
                if self.helper {
                    return Err(
                        "--bedrock-apple-helper applies only to --bedrock-runtime-backend apple"
                            .into(),
                    );
                }
                if self.url.is_some_and(|u| ollama_address(u).is_none()) {
                    return Err("--bedrock-ollama-url: the Ollama URL must be http://<numeric loopback IP>:<port>, for example http://127.0.0.1:11434".into());
                }
            }
            "apple" => {
                if self.url.is_some() {
                    return Err(
                        "--bedrock-ollama-url applies only to --bedrock-runtime-backend ollama"
                            .into(),
                    );
                }
                if !self.helper {
                    return Err("--bedrock-runtime-backend apple: the Apple Foundation Models backend is unavailable: explicitly configure an optional native helper; no other backend is selected".into());
                }
                if !self.apple_supported {
                    return Err("--bedrock-runtime-backend apple: The Apple Foundation Models backend requires an Apple silicon Mac.".into());
                }
            }
            _ => return Err("--bedrock-runtime-backend must be ollama or apple".into()),
        }
        if count == 0 {
            return Err("--bedrock-runtime-backend requires at least one --bedrock-model or --claude-platform-model MODEL_ID=LOCAL_MODEL mapping".into());
        }
        let models = mappings("bedrock-model", self.models)?;
        let claude = mappings("claude-platform-model", self.claude)?;
        if count > 32 {
            return Err("Bedrock Runtime requires 1–32 operator model mappings".into());
        }
        for (kind, map) in [("Bedrock", models), ("Claude", claude)] {
            for (id, tag) in map {
                let valid = if kind == "Claude" {
                    id.strip_prefix("claude-")
                        .is_some_and(|s| lower_label(s, 120))
                } else {
                    bedrock_id(id)
                };
                if !valid {
                    return Err(format!("invalid {kind} model ID {id:?}"));
                }
                let local = if backend == "ollama" {
                    ollama_model(tag)
                } else {
                    tag == "system"
                };
                if !local {
                    return Err(format!(
                        "invalid or non-local {backend} model name for {id}"
                    ));
                }
            }
        }
        if self
            .timeout_ns
            .is_some_and(|n| !(1_000_000_000..=300_000_000_000).contains(&n))
        {
            return Err("inference timeout must be between 1s and 5m0s".into());
        }
        if self.concurrency.is_some_and(|n| !(1..=8).contains(&n)) {
            return Err("inference concurrency must be between 1 and 8".into());
        }
        Ok(())
    }
}

/// These checks precede route parsing and preserve command-line order.
pub struct Routing {
    pub implicit: bool,
    pub remote: bool,
    pub unauthenticated: bool,
    pub battle: bool,
    pub ephemeral: bool,
    pub sdk: bool,
}

impl Routing {
    pub fn validate(&self, flags: &[String]) -> Check {
        if (self.implicit || !flags.is_empty())
            && (self.unauthenticated || self.remote || self.battle)
        {
            return Err("AWS service routing requires authenticated standalone loopback".into());
        }
        for flag in flags {
            if flag == "cloudfront.viewers=aws-emulator" && (!self.sdk || !self.ephemeral) {
                return Err(
                    "local CloudFront viewers require an ephemeral simulator with --aws-sdk-dir"
                        .into(),
                );
            }
            if flag == "cloudformation.resources=tenka" && !self.ephemeral {
                return Err(
                    "delegated CloudFormation extensions require an ephemeral simulator".into(),
                );
            }
        }
        Ok(())
    }
}

pub struct Listener {
    pub remote: bool,
    pub unauthenticated: bool,
    pub show_token: bool,
    pub private_aws: bool,
    pub cognito: bool,
    pub sakura_scope: bool,
    pub sakura_console: bool,
    pub rds_topology: bool,
    pub battle: bool,
}

impl Listener {
    pub fn validate(&self, host: &str) -> Check {
        let local = !self.remote && !self.unauthenticated;
        let loopback = host
            .parse::<IpAddr>()
            .is_ok_and(|ip| ip.to_canonical().is_loopback());
        if self.private_aws && (!local || host != "127.0.0.1" || self.battle || self.show_token) {
            return Err("private AWS SDK and SSM options require authenticated standalone 127.0.0.1 without token display".into());
        }
        if self.cognito && (!local || !loopback) {
            return Err(
                "--cognito-local-federation-config requires authenticated numeric loopback".into(),
            );
        }
        if self.sakura_console {
            if !self.sakura_scope {
                return Err("--enable-sakura-server-console requires --enable-sakura-disks and its full scope".into());
            }
            if !local || !loopback {
                return Err("--enable-sakura-server-console requires authenticated numeric loopback without --allow-remote".into());
            }
        }
        if !self.remote && !loopback {
            return Err("non-loopback binding requires --allow-remote; use a trusted authenticated host proxy".into());
        }
        if self.unauthenticated && self.show_token {
            return Err(
                "--show-token requires authentication; it cannot be combined with --unsafe-no-auth"
                    .into(),
            );
        }
        if self.unauthenticated && self.remote {
            return Err("--unsafe-no-auth cannot be combined with --allow-remote".into());
        }
        if self.rds_topology && !local {
            return Err(
                "--rds-private-postgres-topology requires authenticated numeric loopback".into(),
            );
        }
        if self.battle && !local {
            return Err("Battle runtime requires authenticated numeric loopback".into());
        }
        Ok(())
    }
}

fn identifier(s: &str, max: usize) -> bool {
    lower_label(s, max) && s.as_bytes()[0].is_ascii_lowercase() && !s.ends_with('-')
}

pub fn project(id: &str, number: &str) -> Check {
    if id.is_empty() {
        return Err("Batch requires a database, project, owner, locations, authenticated subject and interpreter".into());
    }
    if number.is_empty() {
        return Err("Workflows requires a database and a project number".into());
    }
    if id.len() < 6
        || !identifier(id, 30)
        || !number
            .as_bytes()
            .first()
            .is_some_and(|b| matches!(b, b'1'..=b'9'))
        || number.parse::<u64>().is_err()
    {
        return Err("invalid or duplicate synthetic project".into());
    }
    Ok(())
}

pub fn products(ids: &[String]) -> Check {
    if ids.iter().any(|s| !identifier(s, 63)) {
        return Err("invalid License Manager product ID".into());
    }
    Ok(())
}

pub fn worker_options(worker: i64, child: i64, history: bool, actions: &[String]) -> Check {
    if child != 0 && (!(3..=1023).contains(&child) || worker == child) {
        return Err("child builds require a distinct inherited worker socket".into());
    }
    if worker == 0 && (history || !actions.is_empty() || child != 0) {
        return Err("CodeBuild worker options require an isolated worker".into());
    }
    if (child != 0) != actions.iter().any(|s| s == "codebuild:StartBuild") {
        return Err("child worker and codebuild:StartBuild must be enabled together".into());
    }
    Ok(())
}

// Service names from knownServices in internal/aws/service_routes.go.
// Additional emulator-only signing names come from the SDK model list.
fn native(name: &str) -> bool {
    matches!(
        name,
        "s3" | "lambda"
            | "sts"
            | "iam"
            | "cloudformation"
            | "ssm"
            | "cognito-idp"
            | "kms"
            | "cloudtrail"
            | "wafv2"
            | "elasticloadbalancing"
            | "ec2"
            | "ssmmessages"
            | "application-autoscaling"
            | "codeconnections"
            | "codepipeline"
            | "codestar-connections"
            | "codebuild"
            | "dynamodb"
            | "ecr"
            | "events"
            | "logs"
            | "secretsmanager"
            | "states"
            | "sqs"
    )
}

pub fn routes(flags: &[String], signing_names: &str) -> Result<bool, String> {
    let mut routes = BTreeMap::new();
    for flag in flags {
        let (service, backend) = flag.split_once('=').unwrap_or((flag, ""));
        let special = match service {
            "browser.endpoints" | "cloudfront.viewers" => Some(("one", "aws-emulator")),
            "sts.assumed-roles" => Some(("a single", "aws-emulator")),
            "cognito.federation" | "iam.policy-conditions" | "wafv2.cloudfront" => {
                Some(("one", "tenka"))
            }
            "cloudformation.resources" => Some(("a single", "tenka")),
            _ => None,
        };
        if let Some((count, owner)) = special {
            if backend != owner || routes.insert(service, false).is_some() {
                return Err(format!("expected {count} {service}={owner} route"));
            }
            continue;
        }
        if service == "codebuild.projects" {
            if backend != "aws-emulator" {
                return Err("unsupported route group owner for codebuild.projects".into());
            }
        } else if !matches!(backend, "tenka" | "aws-emulator")
            || (service != "*"
                && !native(service)
                && !signing_names
                    .split_ascii_whitespace()
                    .any(|name| name == service))
        {
            return Err("invalid --aws-route signing service or backend".into());
        } else if backend == "tenka" && service != "*" && !native(service) {
            return Err(format!("tenka does not serve signed {service} requests"));
        }
        if routes.insert(service, backend == "aws-emulator").is_some() {
            return Err(format!("duplicate --aws-route for {service}"));
        }
    }
    let has = |s: &str| routes.contains_key(s);
    let external = |s: &str| {
        routes
            .get(s)
            .or_else(|| routes.get("*"))
            .copied()
            .unwrap_or(false)
    };
    if has("browser.endpoints") && (!has("cloudfront.viewers") || !external("cognito-idp")) {
        return Err("browser endpoints require delegated viewers and Cognito".into());
    }
    if has("cognito.federation") && (!has("browser.endpoints") || !external("lambda")) {
        return Err("a federated Cognito sign-in requires browser endpoints and Lambda in the same AWS Emulator".into());
    }
    if has("cloudfront.viewers") && !external("s3") {
        return Err("CloudFront viewers require S3 in the same AWS Emulator".into());
    }
    if has("sts.assumed-roles") && (!external("sts") || !external("iam")) {
        return Err("delegated role requests require STS and IAM in the same AWS Emulator".into());
    }
    if has("iam.policy-conditions") && (!has("sts.assumed-roles") || !external("cloudformation")) {
        return Err("iam.policy-conditions=tenka requires sts.assumed-roles and CloudFormation in the same AWS Emulator".into());
    }
    let edge = has("wafv2.cloudfront");
    let stacks = has("cloudformation.resources");
    if edge && !stacks {
        return Err("wafv2.cloudfront=tenka requires cloudformation.resources=tenka".into());
    }
    let waf = external("wafv2") && external("logs");
    if stacks && (!external("cloudformation") || !waf && (edge || !external("cognito-idp"))) {
        return Err("resource providers require CloudFormation and their service owners in the same AWS Emulator".into());
    }
    if has("codebuild.projects") {
        if (!has("codebuild") && !has("*")) || external("codebuild") {
            return Err("codebuild.projects requires codebuild=tenka".into());
        }
        if !external("iam") {
            return Err("delegated CodeBuild projects require delegated IAM".into());
        }
    }
    Ok(routes.values().any(|external| *external))
}

// net/mail returns bare dot-atoms unchanged. Display names, comments and
// quoted local parts do not round-trip as the input address.
fn email(value: &str) -> bool {
    fn atom(s: &str) -> bool {
        !s.is_empty()
            && s.chars().all(|c| {
                !c.is_ascii() || c.is_ascii_alphanumeric() || "!#$%&'*+-/=?^_`{|}~".contains(c)
            })
    }
    let Some((local, domain)) = value.split_once('@') else {
        return false;
    };
    value.len() <= 64
        && local.split('.').all(atom)
        && (domain.split('.').all(atom)
            || domain
                .strip_prefix('[')
                .and_then(|d| d.strip_suffix(']'))
                .is_some_and(|d| d.parse::<IpAddr>().is_ok()))
}

pub fn members(bindings: &[String]) -> Check {
    let mut members = BTreeMap::new();
    for binding in bindings {
        let (address, principal) = binding.split_once('=').unwrap_or_default();
        if !email(address)
            || !(1..=64).contains(&principal.len())
            || !principal
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"+=,.@_-".contains(&b))
            || principal == "simulator-admin"
        {
            return Err("supply one member email and non-administrator exercise principal".into());
        }
        let folded = address
            .chars()
            .map(|c| unicode_case_mapping::case_folded(c).map_or(c as u32, |v| v.get()))
            .collect::<alloc::vec::Vec<_>>();
        if let Some(prior) = members.get(principal) {
            if prior != &folded {
                return Err("Organizations principal belongs to a different member address".into());
            }
        } else {
            members.insert(principal, folded);
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn model_limits_and_order() {
        let mut args = Bedrock {
            backend: Some("ollama"),
            models: &["amazon.titan:1=org/name:tag".into()],
            claude: &["claude-sonnet-4-6=llama3.2:1b".into()],
            timeout_ns: Some(300_000_000_000),
            concurrency: Some(8),
            ..Default::default()
        };
        assert_eq!(args.validate(), Ok(()));
        args.concurrency = Some(9);
        args.timeout_ns = Some(999_999_999);
        assert_eq!(
            args.validate().unwrap_err(),
            "inference timeout must be between 1s and 5m0s"
        );
        args.timeout_ns = Some(1_000_000_000);
        assert_eq!(
            args.validate().unwrap_err(),
            "inference concurrency must be between 1 and 8"
        );
        let models = ["amazon.titan=a:CLOUD".into()];
        args.models = &models;
        assert_eq!(
            args.validate().unwrap_err(),
            "invalid or non-local ollama model name for amazon.titan"
        );
        let models = ["bad=x".into(), "bad=y".into()];
        args.models = &models;
        assert_eq!(
            args.validate().unwrap_err(),
            "--bedrock-model maps bad more than once"
        );
    }

    #[test]
    fn local_model_endpoints() {
        for url in [
            "http://127.0.0.2:1",
            "HTTP://[::1]:65535/",
            "http://[::ffff:127.0.0.1]:80",
        ] {
            assert!(ollama_address(url).is_some());
        }
        for url in [
            "http://localhost:1",
            "http://127.0.0.1:01",
            "http://127.0.0.1:0",
            "http://[::1]:65536",
            "https://[::1]:80",
            "http://127.0.0.1:80?",
            "http://127.0.0.1:80/path",
        ] {
            assert!(ollama_address(url).is_none());
        }
    }

    #[test]
    fn project_and_member_identifiers() {
        assert!(project("abc-01", "18446744073709551615").is_ok());
        for (id, num) in [
            ("abc-01", "001"),
            ("abc-01", "18446744073709551616"),
            ("a-001", "1"),
            ("a-001-", "1"),
        ] {
            assert!(project(id, num).is_err());
        }
        assert!(products(&["a".into(), "b-1".into()]).is_ok());
        assert!(products(&["a-".into()]).is_err());
        assert!(members(&["a@b=user".into(), "A@B=user".into()]).is_ok());
        assert!(members(&["a@b=user".into(), "c@b=user".into()]).is_err());
        assert!(members(&["a@b=simulator-admin".into()]).is_err());
    }

    #[test]
    fn worker_and_routes() {
        let actions = ["codebuild:StartBuild".into()];
        assert!(worker_options(3, 1023, false, &actions).is_ok());
        assert!(worker_options(3, 3, false, &actions).is_err());
        assert!(worker_options(3, 1024, false, &actions).is_err());
        assert!(worker_options(0, 0, true, &[]).is_err());
        assert!(worker_options(3, 0, false, &actions).is_err());
        assert_eq!(
            routes(
                &[
                    "*=tenka".into(),
                    "iam=aws-emulator".into(),
                    "codebuild.projects=aws-emulator".into()
                ],
                ""
            ),
            Ok(true)
        );
        assert_eq!(
            routes(&["s3=tenka".into(), "s3=aws-emulator".into()], ""),
            Err("duplicate --aws-route for s3".into())
        );
    }
}
