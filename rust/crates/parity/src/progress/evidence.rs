//! Read evidence produced by the comparisons. No editable per-item completion flag.
use anyhow::{Context, Result, ensure};
use serde::Deserialize;
use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::Path;

use super::units::Units;
use crate::Items;

#[derive(Default, Deserialize, PartialEq)]
struct Counts {
    success: usize,
    failure: usize,
}

#[derive(Deserialize)]
struct Trial {
    differences: Vec<String>,
    operations: BTreeMap<String, Counts>,
    exchanges: usize,
    handoffs: usize,
    #[serde(default)]
    observed_optional: BTreeSet<String>,
}

#[derive(Deserialize)]
struct Replay {
    unit: Option<String>,
    diagnostic: Option<bool>,
    rust_commit: Option<String>,
    go_commit: String,
    fixtures: BTreeMap<String, BTreeMap<String, Trial>>,
}

#[derive(Deserialize)]
struct Model {
    id: String,
    source_scope: Vec<String>,
}

#[derive(Deserialize)]
struct Registry {
    models: Vec<Model>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Receipt {
    go_commit: String,
    rust_commit: Option<String>,
    // Successful test runner receipts and the S7 checklist are separate from replays.
    #[serde(default)]
    tests: Vec<Test>,
    #[serde(default)]
    reviewed: Items,
}

#[derive(Deserialize)]
struct Test {
    category: String,
    name: String,
    rust_commit: String,
    exit_code: i32,
}

#[derive(Default)]
pub struct Evidence {
    matched: BTreeMap<(String, String), Counts>,
    pub tests: Items,
    pub reviewed: Items,
    pub models: BTreeSet<String>,
    pub whole: bool,
    schema: Items,
    observed_optional: BTreeSet<String>,
    pub stale: BTreeSet<String>,
}

impl Evidence {
    fn replay(
        &mut self,
        report: Replay,
        owner: Option<&str>,
        units: &Units,
        repo: &Path,
    ) -> Result<()> {
        if let Some(id) = owner {
            ensure!(
                report.unit.as_deref() == owner && report.diagnostic == Some(false),
                "{id}: expected a matching Rust compare --unit result"
            );
        }
        let stale = units.changed(repo, &report.go_commit)?;
        if let Some(id) = owner
            && stale.contains(id)
        {
            self.stale.insert(id.to_string());
            return Ok(());
        }
        ensure!(!report.fixtures.is_empty(), "empty fixtures");
        for (name, trials) in report.fixtures {
            for label in ["right", "left_to_right", "right_to_left"] {
                let trial = trials
                    .get(label)
                    .with_context(|| format!("{name}: missing {label}"))?;
                ensure!(
                    trial.differences.is_empty()
                        && trial.exchanges > 0
                        && trial.exchanges == trials["right"].exchanges
                        && trial.operations == trials["right"].operations
                        && trial.observed_optional == trials["right"].observed_optional
                        && trial
                            .operations
                            .values()
                            .map(|c| c.success + c.failure)
                            .sum::<usize>()
                            <= trial.exchanges
                        && (label == "right" || trial.handoffs > 0),
                    "{name}/{label} is not a matching replay"
                );
            }
            if owner.is_some() && !stale.contains("S7-3") {
                self.observed_optional
                    .extend(trials["right"].observed_optional.iter().cloned());
            }
            // Handoffs verify the same recording, never triple its coverage.
            for (op, count) in &trials["right"].operations {
                let n = self
                    .matched
                    .entry((owner.unwrap_or_default().to_owned(), op.clone()))
                    .or_default();
                n.success += count.success;
                n.failure += count.failure;
            }
        }
        if owner.is_none() {
            self.stale.extend(stale);
        }
        Ok(())
    }

    pub fn read(repo: &Path, units: &Units, path: &Path, rust_repo: &Path) -> Result<Self> {
        let mut evidence = Self::default();
        let registry: Registry =
            serde_json::from_slice(&fs::read(rust_repo.join("formal/models.json"))?)?;
        for model in registry.models {
            if model.source_scope.iter().any(|p| {
                p.starts_with("rust/") && p.ends_with(".rs") && rust_repo.join(p).is_file()
            }) {
                evidence.models.insert(model.id);
            }
        }
        // A single file is an explicit diagnostic (including the five-service Go control).
        // In normal use only named migration units can supply operation results.
        if path.is_file() {
            let report: Replay = serde_json::from_slice(&fs::read(path)?)?;
            if report.diagnostic == Some(false) || report.rust_commit.is_some() {
                let candidate = super::units::clean_revision(rust_repo)?;
                ensure!(
                    report.rust_commit.as_ref() == Some(&candidate),
                    "stale Rust replay"
                );
            }
            evidence.replay(report, None, units, repo)?;
            return Ok(evidence);
        }
        let mut revision = None;
        let mut candidate = || -> Result<String> {
            if let Some(sha) = &revision {
                return Ok(String::clone(sha));
            }
            let sha = super::units::clean_revision(rust_repo)?;
            revision = Some(sha.clone());
            Ok(sha)
        };
        for unit in &units.rows {
            let file = path.join(format!("{}.json", unit.id));
            if file.try_exists()? {
                let report: Replay = serde_json::from_slice(&fs::read(&file)?)
                    .with_context(|| file.display().to_string())?;
                if report.diagnostic == Some(false) && report.rust_commit != Some(candidate()?) {
                    evidence.stale.insert(unit.id.clone());
                    continue;
                }
                evidence.replay(report, Some(&unit.id), units, repo)?;
            }
        }
        let whole = path.join("whole.json");
        if whole.try_exists()? {
            let receipt: super::Whole = serde_json::from_slice(&fs::read(whole)?)?;
            evidence.schema = receipt.schema;
            evidence.whole = !receipt.diagnostic
                && receipt.rust_commit == Some(candidate()?)
                && receipt.differences == 0
                && units.changed(repo, &receipt.go_commit)?.is_empty();
        }
        let checks = path.join("checks.json");
        if checks.try_exists()? {
            let receipt: Receipt = serde_json::from_slice(&fs::read(checks)?)?;
            if units.changed(repo, &receipt.go_commit)?.is_empty() {
                if super::units::tests_unchanged(repo, &receipt.go_commit)? {
                    let candidate = candidate()?;
                    for t in receipt.tests {
                        if t.exit_code == 0 && t.rust_commit == candidate {
                            evidence.tests.entry(t.category).or_default().insert(t.name);
                        }
                    }
                }
                // S7 covers files (docs, workflows, licenses) outside of the
                // Go change graph. Require the exact pair of inspected trees.
                if !receipt.reviewed.is_empty()
                    && receipt.rust_commit == Some(candidate()?)
                    && receipt.go_commit == super::units::clean_revision(repo)?
                {
                    evidence.reviewed = receipt.reviewed;
                }
            }
        }
        Ok(evidence)
    }

    pub fn done(&self, kind: &str, name: &str, id: &str) -> bool {
        let counts = |key: &str| {
            self.matched
                .get(&(id.to_owned(), key.to_owned()))
                .or_else(|| self.matched.get(&(String::new(), key.to_owned())))
        };
        let contains = |items: &Items| items.get(kind).is_some_and(|names| names.contains(name));
        match kind {
            "formal" => self.models.contains(name),
            "db.tables" | "db.triggers" => self.whole && contains(&self.schema),
            "db.optional" => {
                self.whole
                    && (self.observed_optional.contains(name)
                        || self
                            .schema
                            .get("db.tables")
                            .is_some_and(|names| names.contains(name)))
            }
            "cli.command"
            | "ref.pages"
            | "routing.sections"
            | "headers"
            | "capability.keys"
            | "aws.catalog.services" => self.whole,
            "ui.modules" | "ui.screens" | "test.go" | "test.e2e" | "test.other" | "listeners"
            | "workers" | "ports" => contains(&self.tests),
            "docs" | "docs.root" | "make" | "scripts" | "tools" | "workflows" | "release"
            | "third_party" | "deps" | "embed" | "formal.other" => contains(&self.reviewed),
            "cfn.native" | "cfn.fill" => ["Create", "Update", "Delete"]
                .iter()
                .all(|op| counts(&format!("{name}:{op}")).is_some_and(|c| c.success > 0)),
            "cli.main" | "cli.sub" | "go.packages" => false,
            _ => counts(name).is_some_and(|n| n.success > 0 && n.failure > 0),
        }
    }
}

#[test]
fn successes_and_failures_do_not_substitute_for_each_other() {
    let mut evidence = Evidence::default();
    let key = "s3:ListBuckets";
    evidence.matched.insert(
        (String::new(), key.to_string()),
        Counts {
            success: 1,
            failure: 0,
        },
    );
    assert!(!evidence.done("aws.native.ops", key, "S2-02"));
    evidence.matched.values_mut().next().unwrap().failure = 1;
    assert!(evidence.done("aws.native.ops", key, "S2-02"));
    assert!(!evidence.done("aws.native.ops", "s3:PutObject", "S2-02"));
}

#[test]
fn whole_covers_only_observed_tables() {
    let mut evidence = Evidence {
        whole: true,
        ..Default::default()
    };
    let name = "aws_kms_aliases";
    assert!(!evidence.done("db.optional", name, "S7-3"));
    evidence.observed_optional.insert(name.to_owned());
    assert!(evidence.done("db.optional", name, "S7-3"));
    assert!(!evidence.done("db.optional", "aws_kms_alias_state", "S7-3"));
    evidence.whole = false;
    assert!(!evidence.done("db.optional", name, "S7-3"));
}
