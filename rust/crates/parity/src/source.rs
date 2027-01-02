//! Read working files (including unstaged edits), with Git as the file list.
use std::fs;
use std::path::PathBuf;
use std::process::Command;

use anyhow::{Context, Result, ensure};
use regex::Regex;

use crate::{Inventory, simulator::Snapshot};

pub struct Repo {
    pub root: PathBuf,
    files: Vec<String>,
}

impl Repo {
    pub fn open(root: PathBuf) -> Result<Self> {
        let output = Command::new("git")
            .current_dir(&root)
            .args(["ls-files", "-z"])
            .output()?;
        ensure!(
            output.status.success(),
            "git ls-files failed in {}",
            root.display()
        );
        let files = String::from_utf8(output.stdout)?
            .split_terminator('\0')
            .map(String::from)
            .collect();
        Ok(Self { root, files })
    }

    pub fn read(&self, path: &str) -> Result<String> {
        fs::read_to_string(self.root.join(path)).with_context(|| path.to_owned())
    }

    pub fn go_files(&self) -> impl Iterator<Item = &str> {
        self.files.iter().map(String::as_str).filter(|p| {
            (p.starts_with("internal/") || p.starts_with("cmd/"))
                && p.ends_with(".go")
                && !p.ends_with("_test.go")
        })
    }
}

pub fn between<'a>(text: &'a str, start: &str, end: &str) -> Result<&'a str> {
    text.split_once(start)
        .and_then(|(_, rest)| rest.split_once(end))
        .map(|(body, _)| body)
        .with_context(|| format!("missing or unterminated {start}"))
}

pub fn matches(pattern: &str, text: &str) -> Result<Vec<String>> {
    let values: Vec<_> = Regex::new(pattern)?
        .captures_iter(text)
        .map(|c| c[1].to_owned())
        .collect();
    ensure!(!values.is_empty(), "no matches for {pattern}");
    Ok(values)
}

fn commands(repo: &Repo, help: &str, inv: &mut Inventory) -> Result<()> {
    for flag in matches(r"(?m)^  -([a-z0-9-]+)", help)? {
        inv.add("cli.main", format!("--{flag}"));
    }
    let flags = Regex::new(
        r#"[fF]lags?\.(?:(?:String|Bool|Int|Func|Int64|Duration)\(\s*|(?:String|Bool)Var\([^,]+,\s*)"([a-z0-9-]+)""#,
    )?;
    for (file, command) in [
        ("ec2_native_main_route_repair", "ec2NativeMainRepairCommand"),
        ("github_app", "github-app serve"),
        ("entra_graph", "entra-graph serve"),
        ("entra_saml", "entra-saml"),
        ("local_sso", "localSSOCommand"),
        ("local_saml_setup", "localSAMLSetupCommand"),
        ("azure_entra_fixture", "entraFixtureCommand"),
    ] {
        let text = repo.read(&format!("cmd/simulator/{file}.go"))?;
        let mut name = command.to_owned();
        if command.ends_with("Command") {
            name = matches(&format!(r#"{command}\s*=\s*"([^"]+)""#), &text)?.remove(0);
        }
        if command == "ec2NativeMainRepairCommand" {
            name.push_str(" plan / apply");
        }
        inv.add("cli.command", &name);
        for flag in flags.captures_iter(&text) {
            inv.add("cli.sub", format!("{name} --{}", &flag[1]));
        }
    }
    // These four use loops over option names. The usage strings separate them.
    let register = repo.read("cmd/simulator/entra_graph_register.go")?;
    let usage = between(&register, "const graphRegisterUsage = ", "\n\n")?;
    inv.add("cli.command", "entra-graph register-application");
    for flag in matches(r"--([a-z0-9-]+)", usage)? {
        inv.add(
            "cli.sub",
            format!("entra-graph register-application --{flag}"),
        );
    }
    let saml = repo.read("cmd/simulator/entra_graph_saml.go")?;
    for line in between(&saml, "const directoryUsage = ", "\n\n")?.lines() {
        let name = between(line, "\"", " --")?;
        inv.add("cli.command", name);
        for flag in matches(r"--([a-z0-9-]+)", line)? {
            inv.add("cli.sub", format!("{name} --{flag}"));
        }
    }
    Ok(())
}

fn go_sources(repo: &Repo, snapshot: &Snapshot, inv: &mut Inventory) -> Result<()> {
    let paths = Regex::new(r#""(/_[a-zA-Z0-9._/{}-]+)"#)?;
    let headers = Regex::new(r#""(X-(?:Simulator|TenkaCloud)-[A-Za-z-]+)""#)?;
    let listeners = Regex::new(
        r"net\.Listen(?:TCP)?\(|, net\.Listen\)|guesttcp\.NewListener|func pipeServer|func newListener",
    )?;
    let created = Regex::new(r#"CREATE TABLE(?: IF NOT EXISTS)? [`"]?([a-zA-Z0-9_]+)"#)?;
    let embed = Regex::new(r"(?m)^//go:embed (.+)$")?;
    inv.items
        .insert("db.tables".into(), snapshot.tables.clone());
    inv.items
        .insert("db.triggers".into(), snapshot.triggers.clone());

    for file in repo.go_files() {
        let code = repo.read(file)?;
        for m in paths.captures_iter(&code) {
            let path = &m[1];
            if !matches!(path, "/__init__.py" | "/_simulator/") {
                inv.add(
                    if path.contains("/docs") {
                        "http.docs"
                    } else {
                        "http.control"
                    },
                    path,
                );
            }
        }
        for m in headers.captures_iter(&code) {
            inv.add("headers", &m[1]);
        }
        // The guest metadata listener is already part of the manual HTTP paths.
        if file != "internal/aws/ec2_metadata_service_unix.go" && listeners.is_match(&code) {
            inv.add("listeners", file);
        }
        for m in created.captures_iter(&code) {
            let name = &m[1];
            // Ignore fragments from prose and the browser's certificate database.
            if name.len() > 3
                && !matches!(name, "EXISTS" | "accepts" | "with" | "nssPublic")
                && !snapshot.tables.contains(name)
            {
                inv.add("db.optional", name);
            }
        }
        for directive in embed.captures_iter(&code) {
            for pattern in directive[1].split_whitespace() {
                inv.add("embed", format!("{file} {pattern}"));
            }
        }
    }
    let server = repo.read("internal/server/server.go")?;
    for worker in matches(r"([a-zA-Z]+(?:\.[a-zA-Z]+)?)\(healthContext", &server)? {
        inv.add("workers", worker);
    }
    Ok(())
}

fn files(repo: &Repo, inv: &mut Inventory) {
    for file in &repo.files {
        let path = file.as_str();
        let (dir, name) = path.rsplit_once('/').unwrap_or(("", path));
        let (top, rest) = path.split_once('/').unwrap_or((path, ""));
        if path.ends_with(".go") && top != "test" {
            inv.add("go.packages", dir);
        }
        if path.ends_with("_test.go") {
            inv.add("test.go", dir);
        }
        if top != "docs"
            && !dir.is_empty()
            && name.ends_with(".md")
            && (name.starts_with("README") || name.starts_with("SESSION-IMAGE"))
        {
            inv.add("docs.root", path);
        }
        match top {
            "README.md" | "README.ja.md" | "SECURITY.md" | "AGENTS.md" | "CLAUDE.md"
            | "LICENSE" => inv.add("docs.root", path),
            "docs" => inv.add("docs", path),
            ".github" => inv.add("workflows", name),
            "scripts" => inv.add("scripts", path),
            "third_party" => inv.add("third_party", rest),
            "test" => match rest.strip_prefix("e2e/") {
                Some(relative) => inv.add("test.e2e", relative),
                None => inv.add("test.other", path),
            },
            "formal" => match name.strip_suffix(".tla") {
                Some(model) => inv.add("formal", model),
                None if !name.ends_with(".cfg") => inv.add("formal.other", rest),
                _ => {}
            },
            "tools" => {
                inv.add(
                    "tools",
                    format!("tools/{}", rest.split('/').next().unwrap()),
                );
                if dir == "tools/console/src"
                    && let Some((stem, ext)) = name.rsplit_once('.')
                    && (ext.starts_with("js") || ext == "mjs")
                {
                    inv.add("ui.modules", stem);
                }
            }
            "internal" if dir == "internal/server/apidocs" && name.ends_with(".html") => {
                inv.add(
                    "ref.pages",
                    if name == "index.html" {
                        "index.html (/_simulator/docs/)"
                    } else {
                        name
                    },
                );
            }
            _ => {}
        }
    }
    for entry in [
        "native/apple",
        "guest/ssm-relay",
        "examples/cloudformation-rest-lambda.json",
        "verification.json",
        "reports",
    ] {
        if repo
            .files
            .iter()
            .any(|p| p == entry || p.starts_with(&format!("{entry}/")))
        {
            inv.add("tools", entry);
        }
    }
}

pub fn collect(repo: &Repo, snapshot: &Snapshot, inv: &mut Inventory) -> Result<()> {
    commands(repo, &snapshot.help, inv)?;
    go_sources(repo, snapshot, inv)?;
    files(repo, inv);

    let navigation = repo.read("tools/console/src/console-navigation.mjs")?;
    let services = between(
        &navigation,
        "export const SERVICES = Object.freeze([",
        "\n]);",
    )?;
    inv.add("ui.screens", "home");
    for line in services.lines().filter(|l| !l.trim().is_empty()) {
        inv.add("ui.screens", between(line, "id: '", "'")?);
    }
    for target in matches(r"(?m)^([a-zA-Z0-9_-]+):", &repo.read("Makefile")?)? {
        inv.add("make", target);
    }
    // Only the named migration additions are outside the Go inventory.
    for (category, name) in [
        ("workflows", "rust.yml"),
        ("make", "rust-check"),
        ("make", "rust-build"),
        ("make", "rust-lint"),
        ("make", "rust-test"),
        ("docs", "docs/design/0012-rust-rewrite.md"),
    ] {
        if inv
            .items
            .get_mut(category)
            .is_some_and(|items| items.remove(name))
        {
            println!("excluded {category} {name}");
        }
    }
    let modules = repo.read("go.mod")?;
    for module in matches(r"(?m)^\t(\S+) v", between(&modules, "require (", ")")?)? {
        inv.add("deps", module);
    }
    let release = repo.read("scripts/build-release.py")?;
    let targets = between(&release, "TARGETS = ", "\n")?;
    for m in Regex::new(r"\('(\w+)', '(\w+)'\)")?.captures_iter(targets) {
        inv.add(
            "release",
            format!("tenkacloud-simulator_{}_{}", &m[1], &m[2]),
        );
    }
    for artifact in ["SHA256SUMS", "BUILDINFO.json"] {
        ensure!(
            release.contains(artifact),
            "missing release artifact {artifact}"
        );
        inv.add("release", artifact);
    }
    for protocol in [
        "MongoDB (OP_MSG)",
        "Redis (RESP2 and RESP3)",
        "CQL native protocol (versions 3 and 4)",
        "NFS version 3",
        "SFTP version 3",
        "MQTT over WebSocket",
    ] {
        inv.add("ports", protocol);
    }
    Ok(())
}
