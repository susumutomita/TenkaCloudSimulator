//! A source belongs to exactly one work unit. Service names are exact, never prefixes.
use anyhow::{Context, Result, bail, ensure};
use regex::Regex;
use serde::Deserialize;
use std::collections::{BTreeMap, BTreeSet};
use std::path::Path;
use std::process::Command;

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Unit {
    pub id: String,
    pub issue: u32,
    pub go: Vec<String>,
    #[serde(default)]
    pub native: Vec<String>,
    #[serde(default)]
    pub catalog: Vec<String>,
    pub after: Vec<String>,
    pub conditions: Vec<String>,
}

impl Unit {
    pub fn services(&self) -> impl Iterator<Item = &String> {
        self.native.iter().chain(&self.catalog)
    }
    pub fn stage(&self) -> &str {
        self.id.split('-').next().unwrap()
    }
}

fn pattern(s: &str) -> Result<Regex> {
    let (dir, file) = s.rsplit_once('/').unwrap_or(("", s));
    ensure!(
        !dir.contains('*') && !s.contains("..") && !s.starts_with('/'),
        "invalid pattern {s}"
    );
    let prefix = if dir.is_empty() {
        String::new()
    } else {
        format!("{}/", regex::escape(dir))
    };
    let name = if file == "*" {
        ".+".into()
    } else {
        regex::escape(file).replace(r"\*", "[^/]*")
    };
    Ok(Regex::new(&format!("^{prefix}{name}$"))?)
}

fn git(root: &Path, args: &[&str]) -> Result<String> {
    let output = Command::new("git")
        .current_dir(root)
        .args(args)
        .env_remove("GIT_DIR")
        .env_remove("GIT_WORK_TREE")
        .output()?;
    ensure!(
        output.status.success(),
        "git {} failed in {}",
        args[0],
        root.display()
    );
    Ok(String::from_utf8(output.stdout)?)
}

// The Go and Rust checkouts can be different worktrees.
pub fn clean_revision(root: &Path) -> Result<String> {
    let head = git(root, &["rev-parse", "--verify", "HEAD"])?;
    let changes = git(
        root,
        &[
            "status",
            "--porcelain",
            "--untracked-files=normal",
            "--",
            // Rust also embeds Python assets and paths from the Go tree.
            // Only comparison receipts may differ from the candidate.
            ".",
            ":(exclude)rust/parity/results",
        ],
    )?;
    ensure!(
        changes.is_empty(),
        "receipts require a clean candidate including shared build inputs"
    );
    Ok(head.trim().to_owned())
}

// Test edits invalidate runner receipts, independently of API replay freshness.
pub fn tests_unchanged(repo: &Path, revision: &str) -> Result<bool> {
    let changed = git(
        repo,
        &[
            "diff",
            "--no-renames",
            "--name-only",
            "-z",
            revision,
            "--",
            "*_test.go",
            "test/",
        ],
    )?;
    let added = git(
        repo,
        &[
            "ls-files",
            "--others",
            "--exclude-standard",
            "-z",
            "--",
            "*_test.go",
            "test/",
        ],
    )?;
    Ok(changed.is_empty() && added.is_empty())
}

// A stage prerequisite names every other unit of that stage. Compute the
// closure even when a prerequisite appears later in the table.
fn invalidate_dependents(rows: &[Unit], dirty: &mut BTreeSet<String>) {
    loop {
        let before = dirty.len();
        let stages: BTreeSet<_> = rows
            .iter()
            .filter(|u| dirty.contains(&u.id))
            .map(Unit::stage)
            .collect();
        for unit in rows {
            if unit
                .after
                .iter()
                .any(|dep| dirty.contains(dep) || stages.contains(dep.as_str()))
            {
                dirty.insert(unit.id.clone());
            }
        }
        if dirty.len() == before {
            return;
        }
    }
}

pub struct Units {
    pub rows: Vec<Unit>,
    test_packages: BTreeSet<String>,
    owners: BTreeMap<String, String>,
    services: BTreeMap<(String, String), String>,
}

impl Units {
    pub fn read(repo: &Path) -> Result<Self> {
        let path = repo.join("rust/parity/units.json");
        let data = if path.try_exists()? {
            std::fs::read_to_string(path)?
        } else {
            include_str!("../../../../parity/units.json").into()
        };
        let rows: Vec<Unit> = serde_json::from_str(&data)?;
        let mut ids = BTreeSet::new();
        let mut services = BTreeMap::new();
        let mut rules = Vec::new();
        for u in &rows {
            ensure!(
                u.issue > 0
                    && u.id.contains('-')
                    && u.id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
                    && ids.insert(u.id.as_str()),
                "invalid or duplicate unit {}",
                u.id
            );
            ensure!(
                u.conditions.iter().all(|s| !s.is_empty()),
                "invalid conditions in {}",
                u.id
            );
            for (kind, items) in [
                ("aws.native.ops", &u.native),
                ("aws.catalog.ops", &u.catalog),
            ] {
                for service in items {
                    ensure!(
                        services
                            .insert((kind.into(), service.clone()), u.id.clone())
                            .is_none(),
                        "duplicate {kind} service {service}"
                    );
                }
            }
            for glob in &u.go {
                rules.push((pattern(glob)?, u.id.clone()));
            }
        }
        for unit in &rows {
            for dep in &unit.after {
                ensure!(
                    matches!(
                        dep.as_str(),
                        "S0-1" | "S0-2" | "S0-3" | "S0-4" | "S0-5" | "S0-6" | "S0-7"
                    ) || ids.contains(dep.as_str())
                        || rows.iter().any(|u| u.stage() == dep),
                    "unknown prerequisite {dep} in {}",
                    unit.id
                );
            }
        }
        let files = git(
            repo,
            &[
                "ls-files",
                "--cached",
                "--others",
                "--exclude-standard",
                "-z",
                "--",
                "*.go",
            ],
        )?;
        let test_packages = files
            .split_terminator('\0')
            .filter(|s| s.ends_with("_test.go") && repo.join(s).is_file())
            .filter_map(|s| s.rsplit_once('/').map(|(d, _)| d.to_owned()))
            .collect();
        let mut owners = BTreeMap::new();
        let mut problems = Vec::new();
        for file in files
            .split_terminator('\0')
            .filter(|x| !x.ends_with("_test.go") && repo.join(x).is_file())
        {
            let matches = rules
                .iter()
                .filter(|(r, _)| r.is_match(file))
                .map(|(_, id)| id.as_str())
                .collect::<BTreeSet<_>>();
            match matches.len() {
                1 => {
                    owners.insert(file.to_string(), matches.first().unwrap().to_string());
                }
                0 => problems.push(format!("所属なし {file}")),
                _ => problems.push(format!("重複 {file} {matches:?}")),
            }
        }
        ensure!(problems.is_empty(), "{}", problems.join("\n"));
        ensure!(!owners.is_empty(), "no Go sources");
        Ok(Self {
            rows,
            test_packages,
            owners,
            services,
        })
    }

    pub fn get(&self, id: &str) -> Result<&Unit> {
        self.rows
            .iter()
            .find(|u| u.id == id)
            .with_context(|| format!("unknown unit {id}"))
    }

    pub fn sources(&self) -> &BTreeMap<String, String> {
        &self.owners
    }

    // Include untracked additions. A new source matching a completed unit reopens it.
    pub fn changed(&self, repo: &Path, revision: &str) -> Result<BTreeSet<String>> {
        ensure!(
            revision.len() == 40 && revision.bytes().all(|b| b.is_ascii_hexdigit()),
            "invalid go_commit"
        );
        let changes = git(
            repo,
            &[
                "diff",
                "--no-renames",
                "--name-only",
                "-z",
                revision,
                "--",
                "*.go",
                "internal/aws/cloudshell_setup.sh",
                "internal/aws/catalog/models/*.json",
                "tools/awsmodels/versions.json",
            ],
        )?;
        let new = git(
            repo,
            &[
                "ls-files",
                "--others",
                "--exclude-standard",
                "-z",
                "--",
                "*.go",
                "internal/aws/cloudshell_setup.sh",
                "internal/aws/catalog/models/*.json",
                "tools/awsmodels/versions.json",
            ],
        )?;
        let mut dirty = BTreeSet::new();
        for path in changes
            .split_terminator('\0')
            .chain(new.split_terminator('\0'))
            .filter(|s| !s.ends_with("_test.go"))
        {
            if let Some(model) = path
                .strip_prefix("internal/aws/catalog/models/")
                .and_then(|v| v.strip_suffix(".json"))
            {
                let id = self
                    .services
                    .get(&("aws.catalog.ops".to_owned(), model.to_owned()))
                    .with_context(|| format!("unassigned embedded service model {path}"))?;
                dirty.insert(id.clone());
            } else if path == "tools/awsmodels/versions.json" {
                dirty.extend(
                    self.rows
                        .iter()
                        .filter(|u| !u.catalog.is_empty())
                        .map(|u| u.id.clone()),
                );
            } else if let Some(id) = self.owners.get(path) {
                dirty.insert(id.clone());
            } else {
                for unit in &self.rows {
                    for glob in &unit.go {
                        if pattern(glob)?.is_match(path) {
                            dirty.insert(unit.id.clone());
                        }
                    }
                }
            }
        }
        invalidate_dependents(&self.rows, &mut dirty);
        Ok(dirty)
    }

    pub fn owner<'a>(&'a self, kind: &str, item: &str) -> Result<&'a str> {
        let service = item.split(':').next().unwrap();
        let id = match kind {
            "aws.native.ops" | "aws.catalog.ops" | "aws.catalog.services" => {
                let category = if kind == "aws.catalog.services" {
                    "aws.catalog.ops"
                } else {
                    kind
                };
                self.services
                    .get(&(category.into(), service.into()))
                    .with_context(|| format!("unassigned {kind} {item}"))?
                    .as_str()
            }
            "azure.arm" => "S6-03",
            "azure.queue" | "azure.blob" => "S6-04",
            "azure.data" => {
                if service == "table" {
                    "S6-04"
                } else {
                    "S6-05"
                }
            }
            "gcp.catalog" => "S6-07",
            "gcp.dedicated" => match service {
                "cloudStorage" | "gcpPubSub" => "S6-08",
                "gcpKMS" | "gcpSecretManager" => "S6-21",
                "gcpCertificateAuthority" | "gcpDns" => "S6-09",
                "gcpEventarc" | "gcpCloudTasks" | "gcpCloudScheduler" => "S6-22",
                "gcpWorkflows" => "S6-10",
                "gcpAppEngine" | "gcpCloudFunctions" => "S6-11",
                "gcpBigQuery" => "S6-12",
                "gcpBigtable" => "S6-23",
                "gcpBatch" | "gcpDataflow" | "gcpCloudSQL" | "gcpDataStudio" => "S6-13",
                "gcpEarthEngine" | "gcpUniversalLedger" => "S6-14",
                "gcpMediaCDN" => "S6-24",
                "gcpErrorReporting" | "gcpProfiler" | "gcpTrace" | "gcpFirebaseStorage"
                | "gcpLicenseManager" | "gcpTelcoAutomation" => "S6-15",
                _ => bail!("unassigned {kind} {item}"),
            },
            "other.ops" => match service {
                "GitHub App" => "S6-19",
                "Microsoft Graph" | "Microsoft Entra sign-in" => "S6-06",
                "ROSA" | "VMware Cloud on AWS" => "S6-18",
                "Claude Platform on AWS" => "S2-18",
                _ if service.starts_with("Sakura Object Storage") => "S6-17",
                _ if service.starts_with("Sakura ") => "S6-16",
                _ => bail!("unassigned {kind} {item}"),
            },
            "cfn.fill" => "S5-04",
            "cfn.native" => "S2-15",
            "cli.command" | "cli.main" | "cli.sub" => "S1-4",
            "http.control"
                if matches!(item, "/_simulator/cloudshell" | "/_simulator/v1/cloudshell") =>
            {
                "S4-09"
            }
            "http.other" if item.ends_with(": PUT /_simulator/cloudshell") => "S4-09",
            "capability.keys" | "headers" | "http.control" => "S1-3",
            "http.docs" | "ref.pages" | "routing.sections" => "S1-5",
            "http.other" => match service {
                s if s.starts_with("EC2 instance") => "S4-07",
                s if s.starts_with("Lambda Runtime") => "S4-02",
                s if s.starts_with("Cloud Storage") => "S6-08",
                s if s.starts_with("ビルド") => "S4-01",
                s if s.starts_with("ECR") => "S3-integration-02",
                s if s.contains("Cognito") => "S2-20",
                _ => "S1-3",
            },
            "db.tables" | "db.optional" | "db.triggers" => "S7-3",
            "go.packages" => {
                let mut ids = self.package(item);
                match ids.len() {
                    0 => bail!("no sources for package {item}"),
                    1 => ids.pop_first().unwrap(),
                    _ => "S7-2",
                }
            }
            "listeners" | "embed" => self
                .owners
                .get(item.split_ascii_whitespace().next().unwrap())
                .with_context(|| format!("missing source {item}"))?
                .as_str(),
            "ports" => self
                .owners
                .get("internal/aws/catalog/ports.go")
                .context("missing catalog protocol listener source")?
                .as_str(),
            "workers" => "S1-4",
            "ui.screens" | "ui.modules" => "S7-1",
            "test.e2e" | "test.go" | "test.other" => "S7-2",
            "formal" | "formal.other" => "S7-4",
            "docs" | "docs.root" | "third_party" | "deps" => "S7-5",
            "release" | "make" | "scripts" | "tools" | "workflows" => "S7-6",
            _ => bail!("unknown inventory category {kind}"),
        };
        Ok(&self.get(id)?.id)
    }

    pub fn unit_packages(&self, id: &str) -> Option<BTreeSet<&str>> {
        let packages: BTreeSet<_> = self
            .owners
            .iter()
            .filter(|(_, u)| u.as_str() == id)
            .filter_map(|(path, _)| path.rsplit_once('/').map(|(dir, _)| dir))
            .collect();
        (!packages.is_empty()).then_some(packages)
    }

    pub fn package(&self, name: &str) -> BTreeSet<&str> {
        let mut ids: BTreeSet<_> = self
            .owners
            .iter()
            .filter(|(path, _)| path.rsplit_once('/').is_some_and(|(dir, _)| dir == name))
            .map(|(_, id)| id.as_str())
            .collect();
        // Packages containing only tests (e.g. internal/gcp) belong to S7-2.
        if ids.is_empty() && self.test_packages.contains(name) {
            ids.insert("S7-2");
        }
        ids
    }
}

#[test]
fn recursive_unit_directories_and_filename_globs_are_distinct() -> Result<()> {
    let tree = pattern("internal/core/*")?;
    let file = pattern("internal/aws/s3*.go")?;
    assert!(tree.is_match("internal/core/state/schema.go"));
    assert!(!tree.is_match("internal/corex/schema.go"));
    assert!(file.is_match("internal/aws/s3.go"));
    assert!(file.is_match("internal/aws/s3_tags.go"));
    assert!(!file.is_match("internal/aws/s3tags/tags.go"));
    assert!(!file.is_match("internal/aws/s3xgo"));
    Ok(())
}

#[test]
fn shared_engine_edits_reopen_services_and_whole_stage_dependents() -> Result<()> {
    let mut rows: Vec<Unit> = serde_json::from_str(include_str!("../../../../parity/units.json"))?;
    rows.reverse();
    let mut dirty = BTreeSet::from(["S3-engine-1".to_owned()]);
    invalidate_dependents(&rows, &mut dirty);
    for id in ["S3-engine-2", "S3-data-01", "S7-1", "S7-3", "S8-1"] {
        assert!(dirty.contains(id), "missing dependent {id}");
    }
    assert!(!dirty.contains("S2-02"));
    Ok(())
}
