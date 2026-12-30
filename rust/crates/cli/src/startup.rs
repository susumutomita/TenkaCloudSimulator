//! Project validated standalone options onto the seven optional schema groups.
//! No files, listeners, or state are opened during this step.
use anyhow::{Result, bail, ensure};
use tenka_simulator::schema;

use crate::Options;
mod connections;
mod validation;
pub use connections::connections;
pub use validation::listen_host;

use tenka_sim_rules::scope::{field as valid_field, owner};
fn sakura(opts: &Options, unauthenticated: bool) -> Result<Option<schema::Sakura<'_>>> {
    if opts.get("enable-sakura-disks") != Some("true") {
        // An explicitly empty flag still configures a scope.
        ensure!(
            ![
                "sakura-environment",
                "sakura-project",
                "sakura-zone",
                "sakura-owner"
            ]
            .iter()
            .any(|name| opts.supplied(name)),
            "Sakura scope flags require --enable-sakura-disks"
        );
        return Ok(None);
    }
    ensure!(
        !unauthenticated,
        "--enable-sakura-disks requires authenticated access; cannot combine with --unsafe-no-auth"
    );
    let scope = schema::Sakura {
        environment: opts.get("sakura-environment").unwrap_or_default(),
        project: opts.get("sakura-project").unwrap_or_default(),
        zone: opts.get("sakura-zone").unwrap_or_default(),
        owner: opts.get("sakura-owner").unwrap_or_default(),
    };
    for (field, value) in [
        ("environment", scope.environment),
        ("project", scope.project),
    ] {
        ensure!(
            valid_field(value),
            "invalid disk configuration: explicit local {field} is required"
        );
    }
    ensure!(
        (1..=64).contains(&scope.owner.len()),
        "invalid disk configuration: owner must contain 1-64 ASCII letters, digits, underscores or hyphens"
    );
    ensure!(
        owner(scope.owner),
        "invalid disk configuration: invalid local owner syntax"
    );
    ensure!(
        (1..=32).contains(&scope.zone.len()),
        "invalid disk configuration: explicit literal local zone is required"
    );
    ensure!(
        !scope.zone.starts_with('-')
            && scope
                .zone
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-'),
        "invalid disk configuration: invalid local zone syntax"
    );
    Ok(Some(scope))
}

pub fn schema_options(opts: &Options) -> Result<schema::Options<'_>> {
    ensure!(
        opts.command().is_empty(),
        "unsupported command: {}",
        opts.command()
    );
    validation::early(opts)?;
    let unauthenticated = opts.get("unsafe-no-auth") == Some("true");
    let rosa = opts.get("rosa-owner").filter(|name| !name.is_empty());
    let vmware = opts
        .get("vmware-cloud-owner")
        .filter(|name| !name.is_empty());
    ensure!(
        rosa.is_none_or(|name| !unauthenticated && owner(name)),
        "--rosa-owner requires authentication and 1–64 ASCII letters, digits, underscores or hyphens"
    );
    ensure!(
        vmware.is_none_or(|name| !unauthenticated && owner(name)),
        "--vmware-cloud-owner must contain 1–64 ASCII letters, digits, underscores or hyphens, and needs authentication"
    );
    let sakura = sakura(opts, unauthenticated)?;
    validation::runtime(opts)?;
    validation::listener(opts, sakura.is_some())?;
    validation::workers(opts)?;
    let rate = opts
        .get("ce-s3-microusd-per-byte-day")
        .unwrap_or("0")
        .parse::<i64>()?;
    ensure!(
        (0..=1_000_000).contains(&rate),
        "the local Cost Explorer rate must be 0–1000000 micro-USD per byte per observed day"
    );
    validation::projects(opts)?;
    let license_manager = opts.get("enable-license-manager") == Some("true");
    let products = opts.values("license-manager-product");
    ensure!(
        products.is_empty() || (license_manager && products.len() <= 15),
        "enable License Manager before enrolling up to 15 additional product IDs"
    );

    for name in opts.supplied_names() {
        // Explicitly disabling a default-off switch has no effect on startup.
        if opts.disabled_by_default(name) {
            continue;
        }
        if !matches!(
            name,
            "listen"
                | "unsafe-no-auth"
                | "allow-remote"
                | "state"
                | "code-connection"
                | "rds-private-postgres-topology"
                | "token-file"
                | "ssm-key-file"
                | "aws-sdk-dir"
                | "show-token"
                | "rosa-owner"
                | "vmware-cloud-owner"
                | "enable-sakura-disks"
                | "sakura-environment"
                | "sakura-project"
                | "sakura-zone"
                | "sakura-owner"
                | "ce-s3-microusd-per-byte-day"
                | "repostspace-member"
                | "enable-license-manager"
                | "enable-telco-automation"
        ) {
            bail!("unsupported startup option: --{name}");
        }
    }
    Ok(schema::Options {
        sakura,
        cost_explorer: rate != 0,
        license_manager,
        telco_automation: opts.get("enable-telco-automation") == Some("true"),
        rosa,
        vmware_cloud: vmware.is_some(),
        repostspace: opts.values("repostspace-member"),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn diagnostic(flags: &str) -> String {
        let args = flags
            .split_ascii_whitespace()
            .map(String::from)
            .collect::<Vec<_>>();
        let crate::Invocation::Run(opts) = crate::parse(&args).unwrap() else {
            panic!("expected an invocation");
        };
        schema_options(&opts).unwrap_err().to_string()
    }

    #[test]
    fn private_topology_requires_authenticated_numeric_loopback() {
        let flag = "--rds-private-postgres-topology";
        for host in ["127.0.0.1:0", "[::1]:0"] {
            let args = [flag.to_owned(), format!("--listen={host}")];
            let crate::Invocation::Run(opts) = crate::parse(&args).unwrap() else {
                panic!("expected an invocation");
            };
            schema_options(&opts).unwrap();
        }
        for mode in ["--allow-remote", "--unsafe-no-auth"] {
            assert_eq!(
                diagnostic(&format!("{flag} {mode}")),
                "--rds-private-postgres-topology requires authenticated numeric loopback"
            );
        }
        assert_eq!(
            diagnostic(&format!("{flag} --listen=localhost:0")),
            "non-loopback binding requires --allow-remote; use a trusted authenticated host proxy"
        );
        assert_eq!(
            diagnostic(&format!("{flag} --unsafe-no-auth --allow-remote")),
            "--unsafe-no-auth cannot be combined with --allow-remote"
        );
    }

    #[test]
    fn authentication_precedes_backend_and_route_parsing() {
        assert_eq!(
            diagnostic("--unsafe-no-auth --bedrock-runtime-backend=invalid --aws-route=s3=tenka"),
            "--bedrock-runtime-backend requires authenticated access; cannot combine with --unsafe-no-auth"
        );
        assert_eq!(
            diagnostic("--unsafe-no-auth --bedrock-ollama-url=http://localhost:80"),
            "Bedrock Runtime flags require --bedrock-runtime-backend"
        );
        for flags in [
            "--unsafe-no-auth --aws-route=s3=tenka",
            "--allow-remote --aws-route=cloudfront.viewers=aws-emulator",
            "--allow-remote --aws-emulator-dir=/tmp/1234",
        ] {
            assert_eq!(
                diagnostic(flags),
                "AWS service routing requires authenticated standalone loopback"
            );
        }
    }

    #[test]
    fn ephemeral_route_checks_follow_flag_order() {
        let viewers = "--aws-route=cloudfront.viewers=aws-emulator";
        let resources = "--aws-route=cloudformation.resources=tenka";
        let error = "local CloudFront viewers require an ephemeral simulator with --aws-sdk-dir";
        assert_eq!(diagnostic(viewers), error);
        assert_eq!(
            diagnostic(&format!(
                "--state=db --aws-sdk-dir=/tmp/sdk {viewers} {resources}"
            )),
            error
        );
        assert_eq!(
            diagnostic(&format!("--state=db {resources} {viewers}")),
            "delegated CloudFormation extensions require an ephemeral simulator"
        );
    }

    #[test]
    fn listener_then_private_aws_then_cognito_then_sakura() {
        let console = "--enable-sakura-server-console";
        let cognito = "--cognito-local-federation-config";
        let private = "--aws-sdk-dir=/tmp/sdk";
        assert_eq!(
            diagnostic(&format!("--listen=localhost {private} {cognito} {console}")),
            "address localhost: missing port in address"
        );
        assert_eq!(
            diagnostic(&format!(
                "--listen=localhost:0 {private} {cognito} {console}"
            )),
            "private AWS SDK and SSM options require authenticated standalone 127.0.0.1 without token display"
        );
        assert_eq!(
            diagnostic(&format!("--listen=localhost:0 {cognito} {console}")),
            "--cognito-local-federation-config requires authenticated numeric loopback"
        );
        assert_eq!(
            diagnostic(&format!("--listen=[::1]:0 {cognito} {console}")),
            "--enable-sakura-server-console requires --enable-sakura-disks and its full scope"
        );
        let scope = "--enable-sakura-disks --sakura-environment=local --sakura-project=demo --sakura-owner=alice --sakura-zone=z";
        assert_eq!(
            diagnostic(&format!("--listen=localhost:0 {console} {scope}")),
            "--enable-sakura-server-console requires authenticated numeric loopback without --allow-remote"
        );
    }
}
