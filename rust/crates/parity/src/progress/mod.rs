//! Derive progress from the inventory and evidence on each invocation.
mod evidence;
mod units;

use crate::Items;
use anyhow::{Context, Result, ensure};
use serde::{Deserialize, Serialize};
use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::{Path, PathBuf};
use units::Units;

#[derive(Serialize, Deserialize)]
pub struct Whole {
    pub go_commit: String,
    pub rust_commit: Option<String>,
    pub differences: usize,
    pub diagnostic: bool,
    pub schema: Items,
}

#[derive(clap::Args)]
pub struct Status {
    /// Go checkout to inspect. May predate rust/.
    #[arg(long, default_value = ".")]
    repo: PathBuf,
    /// Rust checkout whose current HEAD must match the test runner receipts.
    #[arg(long, default_value = ".")]
    rust_repo: PathBuf,
    /// Defaults to the inventory of the tool checkout.
    #[arg(long, default_value = "rust/parity/inventory.json")]
    inventory: PathBuf,
    /// Results directory, or a single diagnostic compare --out file.
    #[arg(long, default_value = "rust/parity/results")]
    results: PathBuf,
    #[arg(long)]
    unit: Option<String>,
    /// Emit a table for the parent issue.
    #[arg(long)]
    markdown: bool,
}

#[derive(Default)]
struct Tally {
    done: usize,
    pending: Vec<String>,
}
impl Tally {
    fn record(&mut self, kind: &str, name: &str, ok: bool) {
        if ok {
            self.done += 1;
        } else {
            self.pending.push(format!("{kind} {name}"))
        }
    }
    fn show(&self, id: &str, md: bool) {
        let n = self.pending.len();
        if md {
            println!("| {id} | {} | {n} |", self.done);
        } else {
            println!("{id} 移した {} まだ {n}", self.done);
        }
    }
}

// Options selecting another feature require that feature's evidence too.
fn option_unit(name: &str) -> &'static str {
    let name = name.trim_start_matches('-');
    for (prefix, id) in [
        ("entra-", "S6-06"),
        ("github-app", "S6-19"),
        ("local-saml", "S2-23"),
        ("local-sso", "S2-20"),
        ("repair-ec2", "S2-12"),
        ("aws-lambda", "S4-02"),
        ("aws-emulator", "S5-01"),
        ("aws-route", "S5-01"),
        ("aws-delegation", "S5-01"),
        ("aws-support", "S5-02"),
        ("aws-sdk-", "S5-02"),
        ("allow-remote", "S1-3"),
        ("unsafe-no-auth", "S1-3"),
        ("show-token", "S1-3"),
        ("appfabric-", "S3-integration-01"),
        ("artifact-", "S3-management-02"),
        ("ce-", "S3-management-03"),
        ("chatbot-", "S3-management-03"),
        ("code-connection", "S3-integration-01"),
        ("codecatalyst-", "S2-17"),
        ("compute-optimizer-", "S3-management-03"),
        ("continuum-", "S3-management-04"),
        ("controlcatalog-", "S3-management-04"),
        ("devopsguru-", "S3-management-06"),
        ("discovery-", "S3-network-08"),
        ("elemental-inference-", "S3-media-01"),
        ("firehose-", "S3-data-06"),
        ("ground-station-", "S3-network-04"),
        ("health-", "S3-management-07"),
        ("inspector-", "S3-security-03"),
        ("interconnect-", "S3-network-04"),
        ("launchwizard-", "S3-management-08"),
        ("license-manager-product", "S6-15"),
        ("license-manager-", "S3-management-08"),
        ("organizations-", "S3-management-08"),
        ("print-aws-catalog-", "S3-engine-1"),
        ("print-aws-delegation", "S5-01"),
        ("repostspace-", "S3-business-04"),
        ("savingsplans-", "S3-management-09"),
        ("trustedadvisor-", "S3-management-11"),
        ("aws-saml", "S2-23"),
        ("bedrock-", "S2-18"),
        ("battle-", "S4-06"),
        ("build-", "S4-01"),
        ("codebuild-", "S4-01"),
        ("claude-", "S2-18"),
        ("cloud-storage", "S6-08"),
        ("cognito-", "S2-20"),
        ("data-studio-", "S6-13"),
        ("enable-sakura", "S6-16"),
        ("enable-", "S6-15"),
        ("gcp-", "S6-01"),
        ("hosted-zone", "S2-13"),
        ("rds-", "S4-08"),
        ("rosa-", "S6-18"),
        ("vmware-", "S6-18"),
        ("sakura-", "S6-16"),
        ("ssm-", "S2-03"),
        ("state", "S1-2"),
        ("token-file", "S1-2"),
        ("listen", "S1-3"),
        ("universal-ledger", "S6-14"),
    ] {
        if name.starts_with(prefix) {
            return id;
        }
    }
    "S1-4"
}

fn option_units(name: &str) -> impl Iterator<Item = &'static str> {
    // The collector consumes registrations from an existing Cloud Map service.
    std::iter::once(option_unit(name))
        .chain((name == "--discovery-cloud-map-service").then_some("S3-business-02"))
}

impl Status {
    pub fn run(&self) -> Result<()> {
        let units = Units::read(&self.repo)?;
        let inventory: Items = serde_json::from_slice(&fs::read(&self.inventory)?)?;
        ensure!(
            self.results.exists(),
            "missing results {}",
            self.results.display()
        );
        let evidence =
            evidence::Evidence::read(&self.repo, &units, &self.results, &self.rust_repo)?;
        let mut by_unit: BTreeMap<_, Tally> = units
            .rows
            .iter()
            .map(|u| (u.id.as_str(), Tally::default()))
            .collect();
        let mut stages: BTreeMap<_, _> = units
            .rows
            .iter()
            .map(|u| (u.stage(), Tally::default()))
            .collect();
        let mut total = Tally::default();
        // Resolve direct evidence first, then switches, then multi-unit packages.
        let mut groups = [vec![], vec![], vec![]];
        for (kind, items) in &inventory {
            for item in items {
                let u = units.get(units.owner(kind, item)?)?;
                let phase = match kind.as_str() {
                    "cli.main" | "cli.sub" => 1,
                    "go.packages" => 2,
                    _ => 0,
                };
                groups[phase].push((kind, item, u));
            }
        }
        let mut complete = BTreeSet::new();
        let mut without_items = BTreeSet::new();
        for group in groups {
            for (kind, item, u) in group {
                let ok = !evidence.stale.contains(&u.id)
                    && match kind.as_str() {
                        "cli.main" | "cli.sub" => {
                            let mut ok = evidence.whole;
                            for selected in option_units(item) {
                                units.get(selected)?;
                                ok &= complete.contains(selected)
                                    || (without_items.contains(selected)
                                        && units.unit_packages(selected).is_some_and(|packages| {
                                            packages
                                                .iter()
                                                .all(|p| evidence.done("test.go", p, selected))
                                        }));
                            }
                            ok
                        }
                        "go.packages" => units.package(item).iter().all(|id| {
                            complete.contains(id)
                                || (without_items.contains(id)
                                    && evidence.done("test.go", item, id))
                        }),
                        _ => evidence.done(kind, item, &u.id),
                    };
                by_unit
                    .get_mut(u.id.as_str())
                    .unwrap()
                    .record(kind, item, ok);
                stages.entry(u.stage()).or_default().record(kind, item, ok);
                total.record(kind, item, ok);
            }
            without_items = by_unit
                .iter()
                .filter(|(_, t)| t.pending.is_empty() && t.done == 0)
                .map(|(&id, _)| id)
                .collect();
            complete = by_unit
                .iter()
                .filter(|(_, t)| t.pending.is_empty() && t.done > 0)
                .map(|(&id, _)| id)
                .collect();
        }
        if self.markdown {
            println!("| 段階・単位 | 移した | まだ |\n| --- | ---: | ---: |");
        }
        if let Some(id) = &self.unit {
            let t = by_unit.get(id.as_str()).context("unknown unit")?;
            t.show(id, self.markdown);
            for name in &t.pending {
                println!("まだ {name}");
            }
            ensure!(t.pending.is_empty(), "{id}: {} pending", t.pending.len());
        } else {
            total.show("合計", self.markdown);
            for (id, t) in &stages {
                t.show(id, self.markdown);
            }
            for unit in &units.rows {
                by_unit[unit.id.as_str()].show(&unit.id, self.markdown);
            }
            eprintln!(
                "{} Go files, {} units",
                units.sources().len(),
                units.rows.len()
            );
        }
        Ok(())
    }
}

// Snapshot the candidate before running the comparison and check it again
// before writing. A Go-on-Go diagnostic deliberately has no Rust revision.
pub fn compared_revision(right: &Path, repo: &Path) -> Result<Option<String>> {
    if crate::record::replay::diagnostic(right)? {
        return Ok(None);
    }
    let commit = units::rust_candidate(repo)?;
    let target = repo
        .canonicalize()?
        .join("rust/target/parity-verify")
        .join(&commit);
    let artifact = target.join("release").join(format!(
        "tenkacloud-simulator{}",
        std::env::consts::EXE_SUFFIX
    ));
    ensure!(
        !right.canonicalize()?.starts_with(&target),
        "comparison requires an independent executable"
    );
    let expected = executable_hash(right)?;
    // Use a separate Cargo output tree for each clean revision, so a stale
    // executable in target/release cannot certify itself. No network access.
    let build = std::process::Command::new("cargo")
        .current_dir(repo.join("rust"))
        .args([
            "build",
            "--locked",
            "--offline",
            "--release",
            "--bin",
            "tenkacloud-simulator",
            "--target-dir",
        ])
        .arg(&target)
        .status()?;
    ensure!(
        build.success()
            && executable_hash(&artifact)? == expected
            && executable_hash(right)? == expected
            && units::rust_candidate(repo)? == commit,
        "the compared executable does not match a build of {commit}"
    );
    Ok(Some(commit))
}

fn executable_hash(path: &Path) -> Result<[u8; 32]> {
    use sha2::{Digest, Sha256};
    use std::io::Read;
    let mut file = fs::File::open(path)?;
    let mut sha = Sha256::new();
    let mut chunk = [0; 65536];
    loop {
        let n = file.read(&mut chunk)?;
        if n == 0 {
            return Ok(sha.finalize().into());
        }
        sha.update(&chunk[..n]);
    }
}

pub fn services(root: &Path, id: &str) -> Result<Vec<String>> {
    let units = Units::read(root)?;
    let services: Vec<_> = units.get(id)?.services().cloned().collect();
    ensure!(
        !services.is_empty(),
        "{id} has no registered replay services"
    );
    Ok(services)
}

#[test]
fn license_products_configure_the_gcp_license_manager() {
    assert_eq!(option_unit("--license-manager-product"), "S6-15");
    assert_eq!(option_unit("--enable-license-manager"), "S6-15");
}

#[test]
fn discovery_requires_both_the_collector_and_cloud_map() {
    assert_eq!(
        option_units("--discovery-cloud-map-service").collect::<Vec<_>>(),
        ["S3-network-08", "S3-business-02"]
    );
}
