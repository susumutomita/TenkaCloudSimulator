//! Project validated standalone options onto the seven optional schema groups.
//! No files, listeners, or state are opened during this step.
use anyhow::{Error, Result, bail, ensure};
use tenka_simulator::schema;

use crate::Options;
mod connections;
mod fixtures;
mod validation;
pub use connections::connections;
pub use fixtures::{codecatalyst, ledger_key, operator_file};
pub use validation::{SIGNING_NAMES, listen_host};

use tenka_sim_rules::startup::standalone;

/// What Cost Explorer charges for a local S3 byte and day. Zero is off.
pub fn byte_day_price(opts: &Options) -> Result<i64> {
    let price = opts.get("ce-s3-microusd-per-byte-day").unwrap_or("0");
    Ok(price.parse()?)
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
    let cloud_owner = opts.get("cloud-storage-owner").unwrap_or_default();
    standalone::owners(unauthenticated, cloud_owner, rosa, vmware).map_err(Error::msg)?;
    let sakura = schema::Sakura::configure(
        opts.get("enable-sakura-disks") == Some("true"),
        unauthenticated,
        [
            "sakura-environment",
            "sakura-project",
            "sakura-zone",
            "sakura-owner",
        ]
        .map(|name| opts.values(name).last().map(String::as_str)),
    )
    .map_err(Error::msg)?;
    validation::runtime(opts)?;
    validation::listener(opts, sakura.is_some())?;
    validation::workers(opts)?;
    let cost_explorer = standalone::cost_explorer(byte_day_price(opts)?).map_err(Error::msg)?;
    validation::projects(opts)?;
    let license_manager = opts.get("enable-license-manager") == Some("true");
    standalone::enrollment(license_manager, opts.values("license-manager-product"))
        .map_err(Error::msg)?;

    for name in opts.supplied_names() {
        // Explicitly disabling a default-off switch has no effect on startup.
        if opts.disabled_by_default(name) {
            continue;
        }
        #[cfg(unix)]
        if name == "battle-runtime-config" && opts.get(name).is_some_and(|s| !s.is_empty()) {
            continue;
        }
        // The validation above refused routes to another owner than this program.
        #[cfg(unix)]
        if name.starts_with("codebuild-") {
            continue;
        }
        if !matches!(
            name,
            "listen"
                | "aws-route"
                | "aws-emulator-dir"
                | "aws-lambda-layer"
                | "aws-lambda-agent-image"
                | "aws-lambda-engine"
                | "aws-lambda-host"
                | "aws-lambda-host-ca"
                | "aws-lambda-network"
                | "aws-saml-metadata-ca"
                | "entra-directory"
                | "hosted-zone"
                | "unsafe-no-auth"
                | "allow-remote"
                | "state"
                | "code-connection"
                | "codecatalyst-fixture"
                | "health-events-file"
                | "continuum-package-file"
                | "rds-private-postgres-topology"
                | "token-file"
                | "ssm-key-file"
                | "aws-sdk-dir"
                | "aws-support-dir"
                | "build-engine"
                | "build-host"
                | "build-image"
                | "build-network"
                | "build-privileged"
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
                | "license-manager-product"
                | "enable-firebase-storage"
                | "cloud-storage-owner"
                | "gcp-project"
                | "gcp-project-number"
                | "enable-telco-automation"
                | "bedrock-runtime-backend"
                | "bedrock-ollama-url"
                | "bedrock-runtime-timeout"
                | "bedrock-runtime-concurrency"
                | "bedrock-model"
                | "universal-ledger-operator-key-file"
        ) {
            bail!("unsupported startup option: --{name}");
        }
    }
    // Amazon Bedrock Runtime itself has no connection to the backend here. An
    // operator must not take its refusals for a model that is not mapped.
    if let Some(mapping) = opts
        .values("bedrock-model")
        .iter()
        .find(|mapping| !tenka_simulator::inference::serves(mapping))
    {
        bail!("unsupported startup option: --bedrock-model {mapping}");
    }
    Ok(schema::Options {
        cloud_owner: Some(cloud_owner),
        gcp_project: opts.get("gcp-project").zip(opts.get("gcp-project-number")),
        sakura,
        cost_explorer,
        license_manager,
        license_products: opts.values("license-manager-product"),
        firebase_storage: opts.get("enable-firebase-storage") == Some("true"),
        telco_automation: opts.get("enable-telco-automation") == Some("true"),
        universal_ledger_key: None,
        rosa,
        vmware_cloud: vmware,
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
    fn a_model_is_mapped_only_to_a_service_that_uses_it() {
        let flags = "--bedrock-runtime-backend=ollama --bedrock-model=local.amazon-q-business=a:1";
        let args = flags.split(' ').map(String::from).collect::<Vec<_>>();
        let crate::Invocation::Run(opts) = crate::parse(&args).unwrap() else {
            panic!("expected an invocation");
        };
        schema_options(&opts).unwrap();
        for other in [
            "--bedrock-model=amazon.nova-micro-v1:0=a:1",
            "--claude-platform-model=claude-a=a:1",
        ] {
            assert!(
                diagnostic(&format!("{flags} {other}"))
                    .starts_with("unsupported startup option: --")
            );
        }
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
