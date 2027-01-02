//! Standalone startup decisions. Paths and command metadata arrive as
//! values so validation never touches the filesystem or opens a listener.
use super::Check;
use crate::scope;
use alloc::{format, string::String};

pub struct Early {
    pub routes: bool,
    pub policy: bool,
    pub print_delegation: bool,
    pub owned_postgres: bool,
    pub battle: bool,
    pub discovery: bool,
}

impl Early {
    pub fn validate(&self) -> Check {
        if self.routes && (self.policy || self.print_delegation) {
            return Err("--aws-route cannot be combined with --aws-delegation-policy or --print-aws-delegation".into());
        }
        if self.owned_postgres {
            if self.battle {
                return Err(
                    "--rds-owned-postgres-config cannot be combined with --battle-runtime-config"
                        .into(),
                );
            }
            if self.discovery {
                return Err("--rds-owned-postgres-config cannot be combined with --discovery-cloud-map-service: it serves no AWS catalog".into());
            }
        }
        Ok(())
    }
}

pub fn owners(
    unauthenticated: bool,
    cloud: &str,
    rosa: Option<&str>,
    vmware: Option<&str>,
) -> Check {
    if !scope::owner(cloud) {
        return Err(
            "--cloud-storage-owner must contain 1–64 ASCII letters, digits, underscores or hyphens"
                .into(),
        );
    }
    let invalid = |name: &str| unauthenticated || !scope::owner(name);
    if rosa.is_some_and(invalid) {
        return Err("--rosa-owner requires authentication and 1–64 ASCII letters, digits, underscores or hyphens".into());
    }
    if vmware.is_some_and(invalid) {
        return Err("--vmware-cloud-owner must contain 1–64 ASCII letters, digits, underscores or hyphens, and needs authentication".into());
    }
    Ok(())
}

/// Immutable exercise configuration, never taken from an HTTP request.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Sakura<'a> {
    pub environment: &'a str,
    pub project: &'a str,
    pub zone: &'a str,
    pub owner: &'a str,
}

impl<'a> Sakura<'a> {
    pub fn configure(
        enabled: bool,
        unauthenticated: bool,
        fields: [Option<&'a str>; 4],
    ) -> Result<Option<Self>, String> {
        if !enabled {
            // An explicitly empty flag still configures a scope.
            if fields.iter().any(Option::is_some) {
                return Err("Sakura scope flags require --enable-sakura-disks".into());
            }
            return Ok(None);
        }
        if unauthenticated {
            return Err("--enable-sakura-disks requires authenticated access; cannot combine with --unsafe-no-auth".into());
        }
        let [environment, project, zone, owner] = fields.map(Option::unwrap_or_default);
        for (field, value) in [("environment", environment), ("project", project)] {
            if !scope::field(value) {
                return Err(format!(
                    "invalid disk configuration: explicit local {field} is required"
                ));
            }
        }
        if !(1..=64).contains(&owner.len()) {
            return Err("invalid disk configuration: owner must contain 1-64 ASCII letters, digits, underscores or hyphens".into());
        }
        if !scope::owner(owner) {
            return Err("invalid disk configuration: invalid local owner syntax".into());
        }
        if !(1..=32).contains(&zone.len()) {
            return Err(
                "invalid disk configuration: explicit literal local zone is required".into(),
            );
        }
        if zone.starts_with('-') || !super::lower_label(zone, 32) {
            return Err("invalid disk configuration: invalid local zone syntax".into());
        }
        Ok(Some(Self {
            environment,
            project,
            zone,
            owner,
        }))
    }
}

pub fn cost_explorer(rate: i64) -> Result<bool, String> {
    if !(0..=1_000_000).contains(&rate) {
        return Err(
            "the local Cost Explorer rate must be 0–1000000 micro-USD per byte per observed day"
                .into(),
        );
    }
    Ok(rate != 0)
}

pub fn enrollment(enabled: bool, products: &[String]) -> Check {
    if !products.is_empty() && (!enabled || products.len() > 15) {
        return Err(
            "enable License Manager before enrolling up to 15 additional product IDs".into(),
        );
    }
    super::products(products)
}

pub struct Directory<'a> {
    pub absolute: bool,
    pub name: Option<&'a str>,
}

pub enum Support<'a> {
    Missing,
    NotDirectory(&'a str),
    Directory { mode: Option<u32> },
}

pub struct Emulator<'a> {
    pub implicit: bool,
    pub dir: Option<Directory<'a>>,
    pub entra: Option<Directory<'a>>,
    pub layer: bool,
    pub hosted_zone: bool,
    pub metadata_ca: bool,
    pub build: bool,
}

impl Emulator<'_> {
    pub fn routes(&self, routes: &[String], signing_names: &str) -> Check {
        const INVALID: &str = "--aws-emulator-dir must be an absolute AWS Emulator port directory";
        if !self.implicit {
            let external = super::routes(routes, signing_names)?;
            if self.dir.is_some() && !external {
                return Err("--aws-emulator-dir requires an aws-emulator route".into());
            }
            if external && self.dir.is_none() {
                return Err(INVALID.into());
            }
        }
        if let Some(dir) = &self.dir
            && (!dir.absolute || !dir.name.is_some_and(super::port))
        {
            return Err(INVALID.into());
        }
        Ok(())
    }

    pub fn support_path(&self, absolute: bool, sdk: bool, lambda: bool) -> Check {
        if !sdk && (self.build || lambda) {
            return Err("--build-engine and --aws-lambda-engine require --aws-sdk-dir".into());
        }
        if !absolute {
            return Err("--aws-support-dir must be an absolute path".into());
        }
        Ok(())
    }

    // OpenSupport checks an existing directory before UseSupport requires
    // an emulator. A new directory would be created with owner-only access.
    pub fn support(&self, path: Support<'_>) -> Check {
        match path {
            Support::NotDirectory(path) => {
                return Err(format!("--aws-support-dir: mkdir {path}: not a directory"));
            }
            Support::Directory { mode: Some(bits) } if bits & 0o077 != 0 => {
                return Err(
                    "--aws-support-dir must be a directory that only its owner can read".into(),
                );
            }
            _ => {}
        }
        if self.dir.is_none() {
            return Err("--aws-support-dir requires --aws-emulator-dir".into());
        }
        Ok(())
    }

    pub fn services(&self, routes: &[String]) -> Check {
        if self.dir.is_some() || self.implicit {
            return Ok(());
        }
        if self.layer {
            return Err("--aws-lambda-layer requires a policy that lets tenka provision AWS::Lambda::Function".into());
        }
        if self.hosted_zone {
            return Err("--hosted-zone requires Amazon Route 53 and CloudFormation in the AWS Emulator, and a policy that lets tenka provision a type".into());
        }
        if self.metadata_ca {
            return Err("--aws-saml-metadata-ca requires --aws-route cognito.federation=tenka or a policy that lets tenka expose cognito.federation".into());
        }
        if let Some(entra) = &self.entra {
            if !entra.absolute {
                return Err("--entra-directory must be an absolute path".into());
            }
            if routes.is_empty() {
                return Err("--entra-directory requires --aws-emulator-dir".into());
            }
            if !self.build {
                return Err("--entra-directory requires container builds or a policy that lets tenka provision AWS::Lambda::Function".into());
            }
        }
        Ok(())
    }
}

/// The engine of a start that no AWS Emulator accompanies, so that nothing can use it.
/// Beside an emulator the start itself can choose an omitted engine. The parts that
/// use the engine check its options there, after that choice.
pub enum Engine {
    Omitted,
    Invalid,
    Available,
}

impl Engine {
    pub fn build(&self, has_options: bool) -> Check {
        let message = match self {
            Self::Omitted if has_options => {
                "--build-image, --build-network, --build-host and --build-privileged require --build-engine"
            }
            Self::Omitted => return Ok(()),
            Self::Invalid => {
                "--build-engine must be the absolute path of a Docker-compatible command"
            }
            Self::Available => {
                "--build-engine requires CodeBuild builds in tenka, and IAM, STS and role sessions in the same AWS Emulator"
            }
        };
        Err(message.into())
    }

    pub fn lambda(&self, has_options: bool) -> Check {
        let message = match self {
            Self::Omitted if has_options => {
                "--aws-lambda-agent-image and --aws-lambda-network require --aws-lambda-engine"
            }
            Self::Omitted => return Ok(()),
            Self::Invalid => {
                "--aws-lambda-engine must be the absolute path of a Docker-compatible command"
            }
            Self::Available => {
                "--aws-lambda-engine requires a policy that lets tenka provision AWS::Lambda::Function, and Amazon ECR and role sessions in the same AWS Emulator"
            }
        };
        Err(message.into())
    }
}

pub struct Worker<'a> {
    pub fd: i64,
    pub clock: i64,
    pub local: bool,
    pub routes: &'a [String],
    pub battle: bool,
    pub owned_postgres: bool,
    pub private_topology: bool,
}

impl Worker<'_> {
    fn native(&self, service: &str) -> bool {
        self.routes
            .iter()
            .any(|s| s == "*=tenka" || s.split_once('=') == Some((service, "tenka")))
    }

    pub fn options(&self, child: i64, history: bool, actions: &[String]) -> Check {
        super::worker_options(self.fd, child, history, actions)?;
        if self.local {
            for action in actions {
                let service = action.split_once(':').unwrap_or_default().0;
                if !matches!(service, "ssm" | "codebuild") || !self.native(service) {
                    return Err(format!("no compatible route for {action}"));
                }
            }
        }
        Ok(())
    }

    pub fn launch(&self) -> Check {
        if self.fd != 0
            && (!(3..=1023).contains(&self.fd)
                || self.battle
                || self.clock != 0
                || (self.local && !self.native("codebuild")))
        {
            return Err(
                "isolated worker requires authenticated local CodeBuild and IAM routes".into(),
            );
        }
        if self.owned_postgres && !self.private_topology {
            return Err(
                "--rds-owned-postgres-config requires --rds-private-postgres-topology".into(),
            );
        }
        if self.clock != 0 && !(self.clock == 3 && self.battle) {
            return Err("invalid owned clock launch".into());
        }
        Ok(())
    }
}

#[test]
fn support_permissions_precede_the_missing_emulator() {
    let local = Emulator {
        implicit: false,
        dir: None,
        entra: None,
        layer: false,
        hosted_zone: false,
        metadata_ca: false,
        build: false,
    };
    let existing = |bits| local.support(Support::Directory { mode: Some(bits) });
    assert_eq!(
        existing(0o750).unwrap_err(),
        "--aws-support-dir must be a directory that only its owner can read"
    );
    assert_eq!(
        existing(0o700).unwrap_err(),
        "--aws-support-dir requires --aws-emulator-dir"
    );
}
