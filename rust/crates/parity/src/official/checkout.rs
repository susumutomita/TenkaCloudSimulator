//! Read the official checkout as data. No downloads, compilation or execution.
use std::collections::BTreeMap;
use std::fs;
use std::path::Path;
use std::process::Command;

use anyhow::{Context, Result, ensure};
use regex::Regex;

use super::Counts;

pub(super) type Operations = BTreeMap<String, bool>;

pub(super) struct Checkout {
    pub commit: String,
    pub services: BTreeMap<String, Operations>,
    pub dirty: bool,
}

fn git(root: &Path, args: &[&str]) -> Result<String> {
    let output = Command::new("git")
        .current_dir(root)
        .env_remove("GIT_DIR")
        .env_remove("GIT_WORK_TREE")
        .args(args)
        .output()?;
    ensure!(
        output.status.success(),
        "git {args:?} failed in {}",
        root.display()
    );
    Ok(String::from_utf8(output.stdout)?.trim().to_owned())
}

pub(super) fn normalize(id: &str) -> String {
    id.chars()
        .filter(char::is_ascii_alphanumeric)
        .collect::<String>()
        .to_ascii_lowercase()
}

impl Checkout {
    pub fn read(root: &Path, counts: &mut Counts) -> Result<Self> {
        ensure!(
            git(root, &["rev-parse", "--show-prefix"])?.is_empty(),
            "--official must be a checkout root"
        );
        let commit = git(root, &["rev-parse", "--verify", "HEAD"])?;
        let dirty = !git(root, &["status", "--porcelain", "--", "services"])?.is_empty();
        let services = scan(root, counts)?;
        Ok(Self {
            commit,
            services,
            dirty,
        })
    }
}

fn scan(root: &Path, counts: &mut Counts) -> Result<BTreeMap<String, Operations>> {
    let sdk = Regex::new(r"\*\*SDK id:\*\* `([^`]+)`")?;
    let heading = Regex::new(r"(?m)^## ([A-Za-z0-9_]+)\s*$")?;
    let declaration = Regex::new(r#"const NAME: &'static str\s*=\s*"([^"]+)""#)?;
    let mut services = BTreeMap::new();
    for service in fs::read_dir(root.join("services"))? {
        let entry = service?;
        if !entry.file_type()?.is_dir() {
            continue;
        }
        let dir = entry.path();
        let ops = dir.join("src/ops");
        if !ops.try_exists()? {
            continue;
        }
        let doc = fs::read_to_string(dir.join("OPERATIONS.md"))
            .with_context(|| dir.display().to_string())?;
        let sdk = sdk
            .captures(&doc)
            .with_context(|| format!("missing SDK id in {}", dir.display()))?;
        let id = normalize(&sdk[1]);
        let mut operations = Operations::new();
        for entry in fs::read_dir(&ops)? {
            let path = entry?.path();
            if !path.extension().is_some_and(|s| s == "rs") || path.ends_with("mod.rs") {
                continue;
            }
            let source = fs::read_to_string(&path).with_context(|| path.display().to_string())?;
            let name = if let Some(caps) = declaration.captures(&source) {
                caps[1].to_owned()
            } else {
                // Some handlers declare no NAME. Recover the SDK spelling from the index.
                let stem = path
                    .file_stem()
                    .and_then(|s| s.to_str())
                    .context("invalid operation file")?
                    .replace('_', "");
                let mut names = heading
                    .captures_iter(&doc)
                    .map(|c| c[1].to_owned())
                    .filter(|name| name.eq_ignore_ascii_case(&stem));
                let name = names
                    .next()
                    .with_context(|| format!("unknown operation {}", path.display()))?;
                ensure!(
                    names.next().is_none(),
                    "ambiguous operation {}",
                    path.display()
                );
                name
            };
            let stub = source
                .lines()
                .any(|line| line.starts_with("//! SCAFFOLDED, NOT IMPLEMENTED:"));
            ensure!(
                operations.insert(name.clone(), !stub).is_none(),
                "duplicate {id}:{name}"
            );
            if stub {
                counts.official_unimplemented += 1;
            } else {
                counts.official_implemented += 1;
            }
        }
        ensure!(!operations.is_empty(), "no operations in {}", ops.display());
        ensure!(
            !id.is_empty() && services.insert(id.clone(), operations).is_none(),
            "empty or duplicate SDK id {id}"
        );
    }
    ensure!(!services.is_empty(), "no official services found");
    Ok(services)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_a_leading_marker_means_unimplemented() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let service = dir.path().join("services/example");
        let ops = service.join("src/ops");
        fs::create_dir_all(&ops)?;
        fs::write(
            service.join("OPERATIONS.md"),
            "**SDK id:** `Example`\n## ListIDs\n",
        )?;
        fs::write(
            ops.join("list_ids.rs"),
            "// example: //! SCAFFOLDED, NOT IMPLEMENTED:\n",
        )?;
        fs::write(
            ops.join("put.rs"),
            r#"// metadata
//! SCAFFOLDED, NOT IMPLEMENTED: Put
const NAME: &'static str = "Put";
"#,
        )?;
        let result = scan(dir.path(), &mut Counts::default())?;
        assert_eq!(
            result["example"],
            Operations::from([("ListIDs".into(), true), ("Put".into(), false)])
        );
        Ok(())
    }
}
