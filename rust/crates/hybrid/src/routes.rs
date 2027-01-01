//! Which of the two owners answers for a service. The operator names them with
//! `--aws-route`, or leaves them to the bundled policy.
use crate::{
    provision,
    universe::{BROWSER, DEFAULT, OPERATIONS, SERVICES},
};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_rules::{
    delegation::{Rule, owner},
    startup,
};

/// The names of CloudFront distributions need the listener for browsers.
pub const NAMED_DISTRIBUTION: &str = "AWS::CloudFront::Distribution";
const PROJECTS: &str = "codebuild.projects";
const SPECIAL: [&str; 7] = [
    "browser.endpoints",
    "cloudformation.resources",
    "cloudfront.viewers",
    "cognito.federation",
    "iam.policy-conditions",
    "sts.assumed-roles",
    "wafv2.cloudfront",
];

fn backend(owner: &str) -> &'static str {
    if owner == "aws" {
        "aws-emulator"
    } else {
        "tenka"
    }
}

fn rules(browser: bool) -> Vec<&'static Rule> {
    let more = if browser { BROWSER } else { &[] };
    DEFAULT.iter().chain(more).collect()
}

/// The routes of the bundled policy in the form of `--aws-route`, and the types
/// that Tenka prepares in stacks.
fn bundled(browser: bool) -> Result<(Vec<String>, Vec<&'static str>), String> {
    let rules = rules(browser);
    let mut routes = Vec::new();
    for service in std::iter::once(&"*").chain(SERVICES) {
        routes.push(format!(
            "{service}={}",
            backend(owner(&rules, "serve", service)?)
        ));
    }
    for feature in SPECIAL {
        if let Ok(owner) = owner(&rules, "expose", feature) {
            routes.push(format!("{feature}={}", backend(owner)));
        }
    }
    let mut moved = OPERATIONS
        .iter()
        .filter(|name| name.starts_with("codebuild:"));
    if moved.all(|name| owner(&rules, "serve", name) == Ok("aws")) {
        routes.push(format!("{PROJECTS}=aws-emulator"));
    }
    let types = provision::TYPES
        .iter()
        .copied()
        .filter(|kind| owner(&rules, "provision", kind) == Ok("tenka"))
        .collect();
    Ok((routes, types))
}

/// The routes of one start, and what Tenka prepares in the stacks of the emulator.
#[derive(Clone, Debug, Default)]
pub struct Plan {
    pub routes: Vec<String>,
    pub types: Vec<&'static str>,
    /// The operator left AWS to the emulator and asked Tenka to fill in what its
    /// stacks lack. The start then also chooses what goes with it.
    pub completed: bool,
}

impl Plan {
    /// An operator who names no owners gets the bundled policy. One who leaves
    /// everything to the emulator, with `cloudformation.resources=tenka`, gets the
    /// work of that policy for all routes that he does not name. `browser` tells
    /// whether the start can serve browsers.
    pub fn of(flags: &[String], browser: bool, signing_names: &str) -> Result<Self, String> {
        if flags.is_empty() {
            let (routes, types) = bundled(browser)?;
            return Ok(Self {
                routes,
                types,
                completed: false,
            });
        }
        startup::routes(flags, signing_names)?;
        let asks = |route: &str| flags.iter().any(|flag| flag == route);
        if !browser || !asks("*=aws-emulator") || !asks("cloudformation.resources=tenka") {
            return Ok(Self {
                routes: flags.to_vec(),
                ..Self::default()
            });
        }
        let (defaults, mut types) = bundled(true)?;
        let name = |route: &str| {
            route
                .split_once('=')
                .map_or(route, |(name, _)| name)
                .to_owned()
        };
        let mut named = flags.iter().map(|flag| name(flag)).collect::<BTreeSet<_>>();
        // These two serve new stacks only, and only the logging of web ACLs. The
        // resource types do the same for every stack.
        let mut routes = flags
            .iter()
            .filter(|flag| {
                !matches!(
                    name(flag).as_str(),
                    "cloudformation.resources" | "wafv2.cloudfront"
                )
            })
            .cloned()
            .collect::<Vec<_>>();
        // One route can need another one. What the operator's own routes rule out
        // stays with the AWS Emulator.
        loop {
            let before = routes.len();
            for route in &defaults {
                if named.contains(&name(route)) {
                    continue;
                }
                routes.push(route.clone());
                if startup::routes(&routes, signing_names).is_ok() {
                    named.insert(name(route));
                } else {
                    routes.pop();
                }
            }
            if routes.len() == before {
                break;
            }
        }
        if !routes
            .iter()
            .any(|route| route == "browser.endpoints=aws-emulator")
        {
            types.retain(|kind| *kind != NAMED_DISTRIBUTION);
        }
        Ok(Self {
            routes,
            types,
            completed: true,
        })
    }
}

/// The checked routes.
#[derive(Clone, Debug, Default)]
pub struct Assignments {
    external: BTreeMap<String, bool>,
    /// The emulator answers for every name that is not in `external`.
    others: bool,
    signing_names: &'static str,
    pub browser: bool,
    pub viewers: bool,
    pub federation: bool,
    /// Roles of the emulator can use this simulator.
    pub roles: bool,
    /// Tenka evaluates the conditions of policies that the emulator cannot.
    pub conditions: bool,
}

impl Assignments {
    pub fn of(routes: &[String], signing_names: &'static str) -> Result<Self, String> {
        startup::routes(routes, signing_names)?;
        let mut all = Self {
            signing_names,
            ..Self::default()
        };
        for route in routes {
            let (name, backend) = route.split_once('=').unwrap_or((route, ""));
            let external = backend == "aws-emulator";
            match name {
                "browser.endpoints" => all.browser = true,
                "cloudfront.viewers" => all.viewers = true,
                "cognito.federation" => all.federation = true,
                "iam.policy-conditions" => all.conditions = true,
                "sts.assumed-roles" => all.roles = true,
                // The older way to complete a stack, for new stacks only.
                "cloudformation.resources" | "wafv2.cloudfront" => {
                    return Err(format!(
                        "--aws-route {name}=tenka needs *=aws-emulator, --aws-sdk-dir and --state :memory: in this version"
                    ));
                }
                "*" => all.others = external,
                _ => {
                    all.external.insert(name.to_owned(), external);
                }
            }
        }
        if routes.iter().any(|route| route.starts_with("*=")) {
            for service in SERVICES {
                all.external
                    .entry((*service).to_owned())
                    .or_insert(all.others);
            }
        }
        Ok(all)
    }

    /// Whether any request goes to the emulator.
    pub fn leaves(&self) -> bool {
        self.others || self.external.values().any(|external| *external)
    }

    /// Whether the emulator answers for a signing name. It ignores the case of a
    /// name. Another spelling must not lead a request past the checks that this
    /// simulator makes for a service.
    pub fn delegated(&self, service: &str) -> bool {
        let formed = service.len() <= 64
            && service.starts_with(|first: char| first.is_ascii_alphabetic())
            && service
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'-');
        let known = || {
            self.signing_names
                .split_ascii_whitespace()
                .any(|name| name == service)
        };
        formed
            && match self.external.get(service) {
                Some(external) => *external,
                None => {
                    self.others && (!service.bytes().any(|b| b.is_ascii_uppercase()) || known())
                }
            }
    }

    /// Whether the emulator answers for an operation of a service of Tenka.
    pub fn group_delegated(&self, service: &str, target: &str) -> bool {
        service == "codebuild"
            && self.external.get(PROJECTS) == Some(&true)
            && target
                .strip_prefix("CodeBuild_20161006.")
                .is_some_and(|operation| {
                    OPERATIONS
                        .iter()
                        .any(|name| name.strip_prefix("codebuild:") == Some(operation))
                })
    }

    /// The service has operations with another owner.
    pub fn divided(&self, service: &str) -> bool {
        service == "codebuild" && self.external.get(PROJECTS) == Some(&true)
    }

    /// Whether a service has a route to either owner.
    pub fn enabled(&self, service: &str) -> bool {
        self.external.contains_key(service) && SERVICES.contains(&service)
            || self.delegated(service)
    }

    /// Tenka answers for the service, and a route says so.
    pub fn owned(&self, service: &str) -> bool {
        self.enabled(service) && !self.delegated(service)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn flags(text: &str) -> Vec<String> {
        text.split_ascii_whitespace().map(String::from).collect()
    }

    /// The routes of the start script of ProtoShip, which knows only the emulator.
    const SCRIPT: &str = "*=aws-emulator cloudfront.viewers=aws-emulator browser.endpoints=aws-emulator cloudformation.resources=tenka wafv2.cloudfront=tenka sts.assumed-roles=aws-emulator";

    #[test]
    fn a_script_that_knows_only_the_emulator_gets_the_bundled_work() {
        let plan = Plan::of(&flags(SCRIPT), true, "athena").unwrap();
        assert!(plan.completed && plan.types.contains(&NAMED_DISTRIBUTION));
        for route in [
            "codebuild=tenka",
            "codepipeline=tenka",
            "iam.policy-conditions=tenka",
            "cognito.federation=tenka",
            "codebuild.projects=aws-emulator",
        ] {
            assert!(plan.routes.iter().any(|r| r == route), "{route}");
        }
        let all = Assignments::of(&plan.routes, "athena").unwrap();
        assert!(all.delegated("lambda") && all.delegated("athena") && all.delegated("new-service"));
        assert!(!all.delegated("Lambda") && !all.delegated("a b") && !all.delegated("codebuild"));
        assert!(all.owned("codebuild") && all.divided("codebuild"));
        assert!(all.group_delegated("codebuild", "CodeBuild_20161006.CreateProject"));
        assert!(!all.group_delegated("codebuild", "CodeBuild_20161006.StartBuild"));
    }

    #[test]
    fn an_owner_that_the_operator_names_stays() {
        let named = format!("{SCRIPT} codepipeline=aws-emulator");
        let plan = Plan::of(&flags(&named), true, "").unwrap();
        let all = Assignments::of(&plan.routes, "").unwrap();
        assert!(all.delegated("codepipeline") && all.owned("codebuild"));
        // Without the files for browsers, nothing is added.
        let plain = Plan::of(&flags("s3=aws-emulator"), true, "").unwrap();
        assert!(!plain.completed && plain.types.is_empty());
        assert!(Assignments::of(&flags(SCRIPT), "").is_err());
    }
}
