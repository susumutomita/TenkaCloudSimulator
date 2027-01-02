//! The services that the operator routed to this simulator. Only for them the
//! operator signs requests of more services than the native SDK surface has.
use alloc::collections::BTreeSet;

/// How a request names its operation.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Wire {
    /// The prefix of X-Amz-Target and the version of AWS JSON.
    Json(&'static str, &'static str),
    /// The version of a Query API.
    Query(&'static str),
    /// Paths and methods.
    Rest,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Routed {
    pub name: &'static str,
    wire: Wire,
}

const fn json(name: &'static str, prefix: &'static str, version: &'static str) -> Routed {
    Routed {
        name,
        wire: Wire::Json(prefix, version),
    }
}

const SERVICES: [Routed; 21] = [
    json(
        "application-autoscaling",
        "AnyScaleFrontendService.",
        "application/x-amz-json-1.1",
    ),
    json(
        "codebuild",
        "CodeBuild_20161006.",
        "application/x-amz-json-1.1",
    ),
    json(
        "codeconnections",
        "com.amazonaws.codeconnections.CodeConnections_20231201.",
        "application/x-amz-json-1.0",
    ),
    json(
        "codepipeline",
        "CodePipeline_20150709.",
        "application/x-amz-json-1.1",
    ),
    json(
        "codestar-connections",
        "com.amazonaws.codestar.connections.CodeStar_connections_20191201.",
        "application/x-amz-json-1.0",
    ),
    json(
        "cognito-idp",
        "AWSCognitoIdentityProviderService.",
        "application/x-amz-json-1.1",
    ),
    json(
        "dynamodb",
        "DynamoDB_20120810.",
        "application/x-amz-json-1.0",
    ),
    json(
        "ecr",
        "AmazonEC2ContainerRegistry_V20150921.",
        "application/x-amz-json-1.1",
    ),
    json("events", "AWSEvents.", "application/x-amz-json-1.1"),
    json("logs", "Logs_20140328.", "application/x-amz-json-1.1"),
    json(
        "secretsmanager",
        "secretsmanager.",
        "application/x-amz-json-1.1",
    ),
    json("sqs", "AmazonSQS.", "application/x-amz-json-1.0"),
    json("ssm", "AmazonSSM.", "application/x-amz-json-1.1"),
    json("states", "AWSStepFunctions.", "application/x-amz-json-1.0"),
    json("wafv2", "AWSWAF_20190729.", "application/x-amz-json-1.1"),
    Routed {
        name: "cloudformation",
        wire: Wire::Query("2010-05-15"),
    },
    Routed {
        name: "ec2",
        wire: Wire::Query("2016-11-15"),
    },
    Routed {
        name: "iam",
        wire: Wire::Query("2010-05-08"),
    },
    Routed {
        name: "sts",
        wire: Wire::Query("2011-06-15"),
    },
    Routed {
        name: "lambda",
        wire: Wire::Rest,
    },
    Routed {
        name: "s3",
        wire: Wire::Rest,
    },
];

/// A service that a route can have.
pub fn routed(name: &str) -> Option<&'static Routed> {
    SERVICES.iter().find(|service| service.name == name)
}

/// A name of an operation.
pub fn action(name: &str) -> bool {
    (1..=128).contains(&name.len())
        && name.as_bytes()[0].is_ascii_alphabetic()
        && name.bytes().all(|b| b.is_ascii_alphanumeric())
}

/// The services whose requests name the operation in X-Amz-Target, with the prefix
/// of those names.
pub fn targets() -> impl Iterator<Item = (&'static str, &'static str)> {
    SERVICES.iter().filter_map(|service| match service.wire {
        Wire::Json(prefix, _) => Some((service.name, prefix)),
        _ => None,
    })
}

impl Routed {
    /// Whether a POST request to `/` belongs to the service.
    pub fn matches(&self, mime: &str, target: &str) -> bool {
        let media = mime.split(';').next().unwrap_or_default();
        match self.wire {
            Wire::Json(prefix, json) => {
                // Some SDKs leave out the namespace of a prefix.
                let name = prefix.trim_end_matches('.');
                let short = name.rfind('.').map_or(0, |at| at + 1);
                let operation = target
                    .strip_prefix(prefix)
                    .or_else(|| target.strip_prefix(&prefix[short..]));
                media == json && operation.is_some_and(action)
            }
            Wire::Query(_) => target.is_empty() && media == "application/x-www-form-urlencoded",
            Wire::Rest => false,
        }
    }

    /// The version that the body of a request to a Query API must name.
    pub fn version(&self) -> Option<&'static str> {
        match self.wire {
            Wire::Query(version) => Some(version),
            _ => None,
        }
    }
}

/// The routes of one start of the program.
#[derive(Clone, Debug, Default)]
pub struct Routes(BTreeSet<&'static str>);

impl Routes {
    /// The services of `service=tenka` options that were checked before.
    pub fn local<'a>(options: impl IntoIterator<Item = &'a str>) -> Self {
        let mut names = BTreeSet::new();
        for option in options {
            match option.strip_suffix("=tenka") {
                Some("*") => names.extend(SERVICES.iter().map(|service| service.name)),
                Some(name) => names.extend(routed(name).map(|service| service.name)),
                None => {}
            }
        }
        Self(names)
    }
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }
    pub fn enabled(&self, name: &str) -> bool {
        self.0.contains(name)
    }
}

#[test]
fn a_route_admits_only_the_protocol_of_its_service() {
    let routes = Routes::local(["codebuild=tenka", "kms=tenka"]);
    assert!(routes.enabled("codebuild") && !routes.enabled("kms") && !routes.enabled("logs"));
    assert!(Routes::local(["*=tenka"]).enabled("logs"));
    let connections = routed("codeconnections").unwrap();
    for (mime, target, expected) in [
        (
            "application/x-amz-json-1.0",
            "CodeConnections_20231201.ListHosts",
            true,
        ),
        (
            "application/x-amz-json-1.1",
            "CodeConnections_20231201.ListHosts",
            false,
        ),
        (
            "application/x-amz-json-1.0",
            "CodeConnections_20231201.",
            false,
        ),
        (
            "application/x-amz-json-1.0",
            "CodeBuild_20161006.ListHosts",
            false,
        ),
    ] {
        assert_eq!(
            connections.matches(mime, target),
            expected,
            "{mime} {target}"
        );
    }
    let iam = routed("iam").unwrap();
    assert!(iam.matches("application/x-www-form-urlencoded; charset=utf-8", ""));
}
