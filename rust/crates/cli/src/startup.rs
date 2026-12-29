//! Project validated standalone options onto the seven optional schema groups.
//! No files, listeners, or state are opened during this step.
use std::collections::BTreeSet;

use anyhow::{Result, bail, ensure};
use tenka_simulator::schema;

use crate::Options;

fn owner(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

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
            (1..=128).contains(&value.chars().count())
                && value.trim() == value
                && !value.chars().any(char::is_control),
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

fn repostspace(entries: &[String]) -> Result<bool> {
    const INVALID: &str = "--repostspace-member requires a unique participant=accessor-id";
    ensure!(
        entries.len() <= 1000,
        "re:Post Private accepts up to 1000 member bindings"
    );
    let mut people = BTreeSet::new();
    let mut accessors = BTreeSet::new();
    for entry in entries {
        let Some((name, id)) = entry.split_once('=') else {
            bail!(INVALID)
        };
        ensure!(
            owner(name)
                && name != "simulator-admin"
                && people.insert(name)
                && !matches!(id, "" | "." | "..")
                && id.chars().count() <= 128
                && !id
                    .chars()
                    .any(|c| c == '=' || c.is_control() || c.is_whitespace()),
            INVALID
        );
        ensure!(
            accessors.insert(id),
            "cannot bind re:Post Private member, each participant and accessor must be unique"
        );
    }
    Ok(!entries.is_empty())
}

pub fn schema_options(opts: &Options) -> Result<schema::Options<'_>> {
    ensure!(
        opts.command().is_empty(),
        "unsupported command: {}",
        opts.command()
    );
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
    if opts.get("enable-sakura-server-console") == Some("true") {
        ensure!(
            sakura.is_some(),
            "--enable-sakura-server-console requires --enable-sakura-disks and its full scope"
        );
        ensure!(
            !unauthenticated && opts.get("allow-remote") != Some("true"),
            "--enable-sakura-server-console requires authenticated numeric loopback without --allow-remote"
        );
    }
    let rate = opts
        .get("ce-s3-microusd-per-byte-day")
        .unwrap_or("0")
        .parse::<i64>()?;
    ensure!(
        (0..=1_000_000).contains(&rate),
        "the local Cost Explorer rate must be 0–1000000 micro-USD per byte per observed day"
    );
    let repostspace = repostspace(opts.values("repostspace-member"))?;
    let license_manager = opts.get("enable-license-manager") == Some("true");
    let products = opts.values("license-manager-product");
    ensure!(
        products.is_empty() || (license_manager && products.len() <= 15),
        "enable License Manager before enrolling up to 15 additional product IDs"
    );

    for name in opts.supplied_names() {
        if !matches!(
            name,
            "listen"
                | "state"
                | "token-file"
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
        repostspace,
    })
}
