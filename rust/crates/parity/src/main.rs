#![expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    clippy::disallowed_macros,
    reason = "The standalone parity tool launches servers, replays HTTP and reports differences."
)]

mod catalog_patterns;
mod diff;
mod official;
mod progress;
mod providers;
mod record;
mod schema;
mod simulator;
mod source;
mod whole;

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, ensure};
use clap::Parser;
use serde::Deserialize;
use sha2::{Digest, Sha256};

use source::Repo;

#[derive(Parser)]
enum Command {
    /// Derive resource ownership from a local AWS Emulator source checkout.
    OfficialOwnership {
        #[arg(long)]
        official: PathBuf,
        #[arg(long, default_value = ".")]
        repo: PathBuf,
        /// Write the table here instead of rust/generated/official-ownership.json.
        #[arg(long, conflicts_with = "diff")]
        out: Option<PathBuf>,
        /// Print only owner changes from a previous table. Writes no files.
        #[arg(long)]
        diff: Option<PathBuf>,
    },
    /// Compare bound catalog expressions supplied on stdin by tools/catalogspec.
    CatalogPatterns,
    /// Run an unchanged local e2e with a recording SIMULATOR_BINARY.
    Record {
        #[arg(long)]
        binary: PathBuf,
        /// Let Go bind the requested port itself. Record only lifecycle and SQLite.
        #[arg(long)]
        direct_listener: bool,
        /// New, private output directory.
        #[arg(long)]
        out: PathBuf,
        #[arg(last = true, required = true)]
        command: Vec<std::ffi::OsString>,
    },
    /// Replay one complete local recording and compare the HTTP and SQLite results.
    Replay {
        #[arg(long)]
        records: PathBuf,
        #[arg(long)]
        binary: PathBuf,
        /// Use this executable when reopening each existing state file.
        #[arg(long)]
        resume_with: Option<PathBuf>,
        /// Collect both unordered IAM tag diagnostics on the original Go binary.
        #[arg(long)]
        reference: Option<PathBuf>,
    },
    /// Derive progress by stage and by unit from comparison evidence.
    Status(progress::Status),
    /// Record the selected fixtures and replay them against the second executable.
    Compare {
        #[arg(
            long,
            value_delimiter = ',',
            required_unless_present = "unit",
            conflicts_with = "unit"
        )]
        services: Vec<String>,
        #[arg(long)]
        unit: Option<String>,
        /// Checkout used to build the Rust candidate.
        #[arg(long, default_value = ".")]
        rust_repo: PathBuf,
        /// New results file. Requires a clean Go build with a stamped revision.
        #[arg(long)]
        out: Option<PathBuf>,
        #[arg(long, default_value = "dist/tenkacloud-simulator")]
        left: PathBuf,
        #[arg(long, default_value = "rust/target/release/tenkacloud-simulator")]
        right: PathBuf,
    },
    /// Compare the CLI, HTTP surfaces and fresh SQLite schemas of two simulators.
    Whole {
        /// Checkout used to build the Rust candidate.
        #[arg(long, default_value = ".")]
        rust_repo: PathBuf,
        /// Save a receipt only after every comparison succeeds.
        #[arg(long)]
        out: Option<PathBuf>,
        #[arg(long)]
        left: PathBuf,
        #[arg(long)]
        right: PathBuf,
    },
    /// Export Go SQLite definitions or verify a previous export.
    Schema {
        #[arg(long)]
        binary: PathBuf,
        /// Go source tree matching --binary, for operation-specific DDL.
        #[arg(long, default_value = ".")]
        repo: PathBuf,
        #[arg(long, required_unless_present = "check", conflicts_with = "check")]
        out: Option<PathBuf>,
        #[arg(long, required_unless_present = "out")]
        check: Option<PathBuf>,
    },
    /// List the features of a Go checkout and its matching executable.
    Inventory {
        #[arg(long)]
        repo: PathBuf,
        #[arg(long)]
        binary: PathBuf,
        /// Write a new inventory.
        #[arg(long, required_unless_present = "check", conflicts_with = "check")]
        out: Option<PathBuf>,
        /// Report additions and removals relative to this inventory.
        #[arg(long, required_unless_present = "out")]
        check: Option<PathBuf>,
    },
}

type Items = BTreeMap<String, BTreeSet<String>>;

#[derive(Default)]
struct Inventory {
    items: Items,
    problems: Vec<String>,
}

impl Inventory {
    fn add(&mut self, category: &str, name: impl Into<String>) {
        self.items
            .entry(category.into())
            .or_default()
            .insert(name.into());
    }

    fn group(&mut self, category: &str, group: &str, routes: impl IntoIterator<Item = String>) {
        for route in routes {
            self.add(category, format!("{group}: {route}"));
        }
    }

    fn check(&self, path: &Path) -> Result<()> {
        let lists: BTreeMap<String, Vec<String>> = serde_json::from_slice(&fs::read(path)?)?;
        let mut expected = Items::new();
        for (category, names) in lists {
            let count = names.len();
            let unique: BTreeSet<_> = names.into_iter().collect();
            ensure!(count == unique.len(), "duplicate item in {category}");
            expected.insert(category, unique);
        }
        let empty = BTreeSet::new();
        for category in self
            .items
            .keys()
            .chain(expected.keys())
            .collect::<BTreeSet<_>>()
        {
            let old = expected.get(category).unwrap_or(&empty);
            let new = self.items.get(category).unwrap_or(&empty);
            for name in old.difference(new) {
                println!("- {category} {name}");
            }
            for name in new.difference(old) {
                println!("+ {category} {name}");
            }
        }
        ensure!(
            self.items == expected,
            "inventory differs from {}",
            path.display()
        );
        Ok(())
    }
}

#[derive(Deserialize)]
struct ManualGroup {
    category: String,
    name: String,
    when_sha256: Option<(String, String)>,
    sha256: BTreeMap<String, Vec<String>>,
    routes: Vec<String>,
}

// The checkout being measured may predate rust/. Use the reviewed data of this tool.
fn manual(repo: &Repo, inventory: &mut Inventory) -> Result<()> {
    let groups: Vec<ManualGroup> =
        serde_json::from_str(include_str!("../../../parity/manual.json"))?;
    let mut reviewed = BTreeSet::new();
    let mut changed = BTreeSet::new();
    for group in groups {
        // A version-specific supplement can only extend a separately pinned group.
        if let Some((path, hash)) = group.when_sha256 {
            ensure!(reviewed.contains(&path), "unreviewed route selector {path}");
            if format!("{:x}", Sha256::digest(fs::read(repo.root.join(&path))?)) != hash {
                continue;
            }
        }
        ensure!(
            !group.sha256.is_empty(),
            "missing sources for {}",
            group.name
        );
        for (path, hashes) in group.sha256 {
            let matches = fs::read(repo.root.join(&path))
                .is_ok_and(|bytes| hashes.contains(&format!("{:x}", Sha256::digest(bytes))));
            if !matches {
                changed.insert(path.clone());
            }
            reviewed.insert(path);
        }
        inventory.group(&group.category, &group.name, group.routes);
    }
    for path in repo.go_files() {
        if (path.starts_with("internal/azure/entragraph/")
            || path.starts_with("internal/azure/entraidp/"))
            && !reviewed.contains(path)
        {
            changed.insert(path.to_owned());
        }
    }
    for path in &changed {
        eprintln!("読み直し: {path} (rust/parity/manual.json)");
    }
    ensure!(changed.is_empty(), "manual routes need review");
    Ok(())
}

fn main() -> Result<()> {
    if record::is_wrapper() {
        return record::wrap();
    }
    match Command::parse() {
        Command::OfficialOwnership {
            official,
            repo,
            out,
            diff,
        } => official::run(&official, &repo, out, diff.as_deref()),
        Command::CatalogPatterns => catalog_patterns::run(),
        Command::Replay {
            records,
            binary,
            resume_with,
            reference,
        } => record::replay::run(
            &records,
            &binary,
            resume_with.as_deref(),
            reference.as_deref(),
        ),
        Command::Status(status) => status.run(),
        Command::Compare {
            rust_repo,
            services,
            unit,
            out,
            left,
            right,
        } => {
            let selected = match &unit {
                Some(id) => progress::services(Path::new("."), id)?,
                None => services,
            };
            record::replay::compare(
                &selected,
                &left,
                &right,
                out.as_deref(),
                unit.as_deref(),
                &rust_repo,
            )
        }
        Command::Record {
            binary,
            out,
            command,
            direct_listener,
        } => record::run(&binary, &out, &command, direct_listener),
        Command::Whole {
            left,
            right,
            out,
            rust_repo,
        } => {
            let rust_commit = out
                .as_ref()
                .map(|_| progress::compared_revision(&right, &rust_repo))
                .transpose()?
                .flatten();
            let schema = whole::compare(
                &left.canonicalize().context("--left")?,
                &right.canonicalize().context("--right")?,
            )?;
            if let Some(path) = out {
                ensure!(
                    rust_commit == progress::compared_revision(&right, &rust_repo)?,
                    "candidate changed during whole comparison"
                );
                let receipt = progress::Whole {
                    go_commit: record::replay::revision(&left)?,
                    differences: 0,
                    schema,
                    diagnostic: rust_commit.is_none(),
                    rust_commit,
                };
                serde_json::to_writer_pretty(fs::File::create_new(path)?, &receipt)?;
            }
            Ok(())
        }
        Command::Schema {
            binary,
            repo,
            out,
            check,
        } => schema::export(
            &binary.canonicalize().context("--binary")?,
            &repo,
            out.as_deref(),
            check.as_deref(),
        ),
        Command::Inventory {
            repo,
            binary,
            out,
            check,
        } => inventory(repo, binary, out, check),
    }
}

fn inventory(
    repo: PathBuf,
    binary: PathBuf,
    out: Option<PathBuf>,
    check: Option<PathBuf>,
) -> Result<()> {
    let repo = Repo::open(repo)?;
    let mut inventory = Inventory::default();
    manual(&repo, &mut inventory)?;
    let snapshot = simulator::describe(&binary.canonicalize().context("--binary")?)?;
    source::collect(&repo, &snapshot, &mut inventory)?;
    providers::collect(&repo, &snapshot, &mut inventory)?;

    let count: usize = inventory.items.values().map(BTreeSet::len).sum();
    println!("{} categories, {count} items", inventory.items.len());
    if let Some(path) = check {
        inventory.check(&path)?;
    }
    ensure!(
        inventory.problems.is_empty(),
        "{}",
        inventory.problems.join("\n")
    );
    if let Some(path) = out {
        // Never replace a good inventory if an extractor lost a whole category.
        ensure!(
            inventory.items.len() == 46 && inventory.items.values().all(|items| !items.is_empty()),
            "expected all 46 inventory categories"
        );
        let mut json = serde_json::to_string_pretty(&inventory.items)?;
        json.push('\n');
        fs::write(path, json)?;
    }
    Ok(())
}
