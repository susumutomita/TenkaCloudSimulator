//! Observe the schema after shutdown. Preserve Go's DDL and creation order,
//! including the effect of automatically created indexes on sqlite_master.
use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::Path;

use anyhow::{Context, Result, ensure};
use regex::Regex;
use rusqlite::{Connection, OpenFlags};
use serde_json::json;

use crate::{Items, simulator::Simulator};

const OPTIONS: &[(&str, &[&str])] = &[
    (
        "sakura",
        &[
            "--enable-sakura-disks",
            "--sakura-owner",
            "simulator-admin",
            "--sakura-project",
            "local-project",
            "--sakura-environment",
            "local-env",
            "--sakura-zone",
            "is1a",
        ],
    ),
    ("cost-explorer", &["--ce-s3-microusd-per-byte-day", "1"]),
    ("license-manager", &["--enable-license-manager"]),
    ("telco-automation", &["--enable-telco-automation"]),
    ("rosa", &["--rosa-owner", "learner"]),
    ("vmware-cloud", &["--vmware-cloud-owner", "learner"]),
    ("repostspace", &["--repostspace-member", "alice=user-1"]),
];

const ALL: usize = (1 << OPTIONS.len()) - 1;

#[derive(Debug, PartialEq, Eq)]
pub struct Object {
    pub kind: String,
    pub name: String,
    pub table: String,
    pub sql: Option<String>,
}

pub struct Schema {
    pub objects: Vec<Object>,
    pub pragmas: BTreeMap<String, String>,
}

impl Schema {
    pub fn read(dir: &Path) -> Result<Self> {
        let db =
            Connection::open_with_flags(dir.join("state.db"), OpenFlags::SQLITE_OPEN_READ_ONLY)?;
        let mut query =
            db.prepare("SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY rowid")?;
        let objects = query
            .query_map([], |r| {
                Ok(Object {
                    kind: r.get(0)?,
                    name: r.get(1)?,
                    table: r.get(2)?,
                    sql: r.get(3)?,
                })
            })?
            .collect::<rusqlite::Result<_>>()?;
        let mut pragmas = BTreeMap::new();
        for name in [
            "user_version",
            "application_id",
            "encoding",
            "auto_vacuum",
            "page_size",
            "journal_mode",
        ] {
            let value = db.query_row(
                &format!("SELECT CAST({name} AS TEXT) FROM pragma_{name}"),
                [],
                |r| r.get(0),
            )?;
            pragmas.insert(name.to_owned(), value);
        }
        Ok(Self { objects, pragmas })
    }

    pub fn all_options(sim: &Simulator) -> Result<Self> {
        Self::capture(sim, ALL)
    }

    fn capture(sim: &Simulator, mask: usize) -> Result<Self> {
        let args: Vec<_> = OPTIONS
            .iter()
            .enumerate()
            .filter(|(bit, _)| mask & (1 << bit) != 0)
            .flat_map(|(_, (_, args))| args.iter().copied())
            .collect();
        let dir = tempfile::tempdir()?;
        sim.with_server(dir.path(), &args, |_| Ok(()))
            .with_context(|| format!("startup {args:?}"))?;
        Self::read(dir.path())
    }

    fn tables(&self) -> BTreeSet<String> {
        self.objects
            .iter()
            .filter(|o| o.kind == "table" && o.name != "sqlite_sequence")
            .map(|o| o.name.clone())
            .collect()
    }
}

type Files = BTreeMap<String, String>;

// The seven options should only add objects. Check this on every subset so
// that a conditional change to a column, index or trigger cannot be lost.
fn startup(sim: &Simulator, files: &mut Files) -> Result<BTreeSet<String>> {
    let base = Schema::capture(sim, 0)?;
    let combined = Schema::capture(sim, ALL)?;
    let base_tables = base.tables();
    let mut owner = BTreeMap::new();
    let mut groups = BTreeMap::new();
    let mut singles = BTreeMap::new();
    for (bit, (name, args)) in OPTIONS.iter().enumerate() {
        let single = Schema::capture(sim, 1 << bit)?;
        let tables: Vec<_> = single.tables().difference(&base_tables).cloned().collect();
        ensure!(!tables.is_empty(), "no tables for {name}");
        for table in &tables {
            ensure!(
                owner.insert(table.clone(), 1 << bit).is_none(),
                "shared optional table {table}"
            );
        }
        singles.insert(1 << bit, single);
        groups.insert(*name, json!({"args":args,"tables":tables}));
    }
    let flag = |o: &Object| owner.get(&o.table).copied().unwrap_or(0usize);
    let verify = |mask: usize, actual: &Schema| -> Result<()> {
        ensure!(
            actual.pragmas == base.pragmas,
            "unexpected PRAGMA for mask {mask}"
        );
        // sqlite_sequence moves to the first AUTOINCREMENT table.
        let expected = combined
            .objects
            .iter()
            .filter(|o| o.name != "sqlite_sequence" && (flag(o) == 0 || flag(o) & mask != 0));
        let mut rows = actual
            .objects
            .iter()
            .filter(|o| o.name != "sqlite_sequence");
        for object in expected {
            let got = rows.next();
            ensure!(
                Some(object) == got,
                "mask {mask}: expected {object:?}, got {got:?}"
            );
        }
        ensure!(
            rows.next().is_none(),
            "additional schema objects for mask {mask}"
        );
        Ok(())
    };
    verify(0, &base)?;
    verify(ALL, &combined)?;
    for mask in 1..ALL {
        if mask % 16 == 0 {
            eprintln!("schema: {mask}/{} combinations", ALL + 1);
        }
        if let Some(single) = singles.remove(&mask) {
            verify(mask, &single)?;
        } else {
            verify(mask, &Schema::capture(sim, mask)?)?;
        }
    }

    let mut order = Vec::<(&str, usize)>::new();
    for object in &combined.objects {
        let Some(sql) = &object.sql else { continue }; // implicit index
        if object.name == "sqlite_sequence" {
            continue;
        }
        let bit = flag(object);
        let name = if bit == 0 {
            "default"
        } else {
            OPTIONS[bit.trailing_zeros() as usize].0
        };
        let file = files.entry(format!("{name}.sql")).or_default();
        file.push_str(sql);
        file.push_str(";\n");
        if let Some((last, count)) = order.last_mut()
            && *last == name
        {
            *count += 1;
        } else {
            order.push((name, 1));
        }
    }
    let manifest = json!({"combinations": ALL+1, "pragmas":base.pragmas, "options":groups,
        "creation_order": order.into_iter().map(|(name,n)|json!({"file":format!("{name}.sql"),"statements":n})).collect::<Vec<_>>()});
    files.insert(
        "startup.json".into(),
        serde_json::to_string_pretty(&manifest)? + "\n",
    );
    Ok(combined
        .tables()
        .difference(&base_tables)
        .cloned()
        .collect())
}

// These paths need an operation, a separate database or a provisioned runtime.
// Keep their literal DDL separate from SQL observed in the binary. Do not run
// SQL read from a source checkout or pass it off as a runtime observation.
const CONDITIONAL: &[(&str, &[&str])] = &[
    (
        "--battle-runtime-config with pinned VM assets",
        &[
            "aws/ec2_cloudformation_runtime_unix",
            "aws/ec2_command_backend_unix",
            "aws/ssm_commands",
            "aws/ssm_commands_native_state",
        ],
    ),
    (
        "--battle-runtime-config with sessionImageSHA256",
        &["aws/ssm_sessions"],
    ),
    (
        "EC2 stack launch with Battle runtime",
        &[
            "aws/ec2_vm_backend_unix",
            "aws/ec2_guest_lease",
            "aws/ec2_guest_attachment",
        ],
    ),
    ("EC2 guest NIC reservation", &["aws/ec2_vm_nic_unix"]),
    (
        "SSM PutInventory for a leased guest",
        &["aws/ssm_inventory_store"],
    ),
    (
        "--rds-private-postgres-topology with --rds-owned-postgres-config and a PostgreSQL bundle",
        &["aws/catalog/rds_owned_runtime_linux_amd64"],
    ),
    ("DeliverCURReport", &["aws/cost_usage_reports"]),
    (
        "KMS alias operation (newKMSAliasStoreTx)",
        &["aws/kms_aliases"],
    ),
    (
        "ConfigurePipelineEvents with native CodePipeline and AWS Emulator Events",
        &["aws/pipeline_notices"],
    ),
    (
        "entragraph.Open on a dedicated directory database",
        &["azure/entragraph/state"],
    ),
];

fn conditional(repo: &Path, missing: &BTreeSet<String>, files: &mut Files) -> Result<()> {
    let ddl = Regex::new(
        r"(?s)\x60\s*((?:CREATE (?:TABLE|TRIGGER) IF NOT EXISTS |ALTER TABLE )[^\x60]+)\x60",
    )?;
    let table = Regex::new(r"CREATE TABLE IF NOT EXISTS (\w+)")?;
    let mut found = BTreeSet::new();
    let mut manifest = Vec::new();
    for (condition, paths) in CONDITIONAL {
        for path in *paths {
            let source = format!("internal/{path}.go");
            let go = fs::read_to_string(repo.join(&source)).with_context(|| source.clone())?;
            let mut sql = String::new();
            for literal in ddl.captures_iter(&go) {
                sql.push_str(literal[1].trim_end().trim_end_matches(';'));
                sql.push_str(";\n");
            }
            let tables: Vec<_> = table.captures_iter(&sql).map(|c| c[1].to_owned()).collect();
            ensure!(!tables.is_empty(), "missing conditional DDL in {source}");
            found.extend(tables.iter().cloned());
            let file = format!("source-{}.sql", tables[0]);
            manifest.push(json!({"when":condition,"source":source,"file":file,"tables":tables}));
            files.insert(file, sql);
        }
    }
    for table in missing.difference(&found) {
        eprintln!("SQL not exported: {table}");
    }
    ensure!(
        &found == missing,
        "conditional DDL and db.optional disagree"
    );
    files.insert(
        "source-only.json".into(),
        serde_json::to_string_pretty(&manifest)? + "\n",
    );
    Ok(())
}

pub fn export(binary: &Path, repo: &Path, out: Option<&Path>, check: Option<&Path>) -> Result<()> {
    let sim = Simulator::new(binary)?;
    let mut files = Files::new();
    let observed = startup(&sim, &mut files)?;
    let inventory: Items = serde_json::from_str(include_str!("../../../parity/inventory.json"))?;
    let missing: BTreeSet<_> = inventory["db.optional"]
        .difference(&observed)
        .cloned()
        .collect();
    println!(
        "{} startup combinations, {} optional tables observed",
        ALL + 1,
        observed.len()
    );
    for name in &missing {
        println!("not observed at startup: {name}");
    }
    conditional(repo, &missing, &mut files)?;
    if let Some(path) = check {
        let mut names = files.keys().cloned().collect::<BTreeSet<_>>();
        for entry in fs::read_dir(path)? {
            names.insert(
                entry?
                    .file_name()
                    .into_string()
                    .map_err(|_| anyhow::anyhow!("invalid filename"))?,
            );
        }
        let mut changed = false;
        for name in names {
            if files.get(&name).is_none_or(|expected| {
                fs::read(path.join(&name)).as_deref().ok() != Some(expected.as_bytes())
            }) {
                changed = true;
                eprintln!("schema differs: {}", path.join(name).display());
            }
        }
        ensure!(!changed, "schema export differs");
    } else if let Some(path) = out {
        fs::create_dir_all(path)?;
        for (name, contents) in files {
            fs::write(path.join(name), contents)?;
        }
    }
    Ok(())
}
