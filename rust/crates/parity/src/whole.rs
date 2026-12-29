//! Black-box checks. Run both servers even for two identical binary paths.
//! Request one pair of documents at a time, including generated references.
use std::collections::{BTreeMap, BTreeSet};
use std::path::Path;
use std::sync::LazyLock;

use anyhow::{Context, Result, ensure};
use regex::Regex;
use serde::Deserialize;
use sha2::{Digest, Sha256};
use ureq::http::{Response, header};

use crate::{
    Items,
    diff::Diff,
    schema::Schema,
    simulator::{Client, DELEGATION, Simulator},
};

fn cli(left: &Simulator, right: &Simulator, inventory: &Items, diff: &mut Diff) -> Result<()> {
    let mut commands = vec![
        vec!["--help"],
        DELEGATION.to_vec(),
        vec!["--print-aws-catalog-services"],
    ];
    for name in &inventory["cli.command"] {
        if name == "repair-ec2-native-main-route plan / apply" {
            for action in ["plan", "apply"] {
                commands.push(vec!["repair-ec2-native-main-route", action, "--help"]);
            }
        } else {
            let mut command: Vec<_> = name.split_ascii_whitespace().collect();
            command.push("--help");
            commands.push(command);
        }
    }
    for parent in ["entra-graph", "github-app"] {
        commands.push(vec![parent, "--help"]);
    }
    for args in commands {
        let name = args.join(" ");
        let a = left
            .capture(&args)
            .with_context(|| format!("left {name}"))?;
        let b = right
            .capture(&args)
            .with_context(|| format!("right {name}"))?;
        diff.check(&format!("{name} exit"), a.status, b.status);
        for (stream, x, y) in [
            ("stdout", a.stdout, b.stdout),
            ("stderr", a.stderr, b.stderr),
        ] {
            diff.text(
                &format!("{name} {stream}"),
                std::str::from_utf8(&x)?,
                std::str::from_utf8(&y)?,
            );
        }
    }
    Ok(())
}

fn database(label: &str, left: &Schema, right: &Schema, diff: &mut Diff) {
    for (key, value) in &left.pragmas {
        diff.check(&format!("{label} PRAGMA {key}"), value, &right.pragmas[key]);
    }
    fn by_name(schema: &Schema) -> BTreeMap<(&str, &str), &crate::schema::Object> {
        schema
            .objects
            .iter()
            .map(|o| ((o.kind.as_str(), o.name.as_str()), o))
            .collect()
    }
    let a = by_name(left);
    let b = by_name(right);
    for key in a.keys().chain(b.keys()).collect::<BTreeSet<_>>() {
        let path = format!("{label} sqlite_master {} {}", key.0, key.1);
        match (a.get(key), b.get(key)) {
            (Some(x), Some(y)) => {
                diff.check(&format!("{path} tbl_name"), &x.table, &y.table);
                match (&x.sql, &y.sql) {
                    (Some(l), Some(r)) => diff.text(&format!("{path} sql"), l, r),
                    _ => diff.check(&format!("{path} sql"), &x.sql, &y.sql),
                }
            }
            (x, y) => diff.check(&path, x, y),
        }
    }
}

type Reply = Response<Vec<u8>>;

fn get(client: &Client, path: &str) -> Result<Reply> {
    let (mut parts, mut body) = client.get(path)?.into_parts();
    parts.headers.remove(header::DATE);
    let bytes = body.with_config().limit(128 * 1024 * 1024).read_to_vec()?;
    Ok(Response::from_parts(parts, bytes))
}

// Only the exact 24-byte per-response nonce used in BOTH locations is
// volatile. Leave a missing, malformed or inconsistent pair visible.
fn normalize_editor_nonce(reply: &mut Reply) -> Result<bool> {
    static META: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r#"<meta name="editor-style-nonce" content="([A-Za-z0-9+/]{32})">"#).unwrap()
    });
    let page = std::str::from_utf8(reply.body())?;
    let Some(nonce) = META.captures(page).and_then(|c| c.get(1)) else {
        return Ok(false);
    };
    let Some(csp) = reply.headers().get(header::CONTENT_SECURITY_POLICY) else {
        return Ok(false);
    };
    let policy = csp.to_str()?;
    let token = format!("'nonce-{}'", nonce.as_str());
    if !policy.contains(&token) {
        return Ok(false);
    }
    let policy = policy.replacen(&token, "'nonce-<nonce>'", 1);
    let mut page = page.to_owned();
    page.replace_range(nonce.range(), "<nonce>");
    *reply.body_mut() = page.into_bytes();
    *reply
        .headers_mut()
        .get_mut(header::CONTENT_SECURITY_POLICY)
        .unwrap() = policy.parse()?;
    Ok(true)
}

fn response(path: &str, a: &Reply, b: &Reply, diff: &mut Diff) -> Result<()> {
    diff.check(
        &format!("GET {path} status"),
        a.status().as_u16(),
        b.status().as_u16(),
    );
    for name in a
        .headers()
        .keys()
        .chain(b.headers().keys())
        .map(|key| key.as_str())
        .collect::<BTreeSet<_>>()
    {
        let values = |reply: &Reply| {
            reply
                .headers()
                .get_all(name)
                .iter()
                .cloned()
                .collect::<Vec<_>>()
        };
        diff.check(&format!("GET {path} header {name}"), values(a), values(b));
    }
    let (x, y) = (a.body(), b.body());
    if !a.status().is_success() || !b.status().is_success() {
        diff.check(&format!("GET {path} body SHA-256"), digest(x), digest(y));
    } else if path.starts_with("/_simulator/v1/") || path.ends_with(".json") {
        diff.json(path, x, y)?;
    } else if path.ends_with(".html") || path.ends_with('/') || path == "/_simulator/login" {
        diff.text(path, std::str::from_utf8(x)?, std::str::from_utf8(y)?);
    } else {
        diff.check(&format!("GET {path} SHA-256"), digest(x), digest(y));
    }
    Ok(())
}

fn digest(bytes: &[u8]) -> String {
    format!("{:x}", Sha256::digest(bytes))
}

fn paths(inventory: &Items) -> BTreeSet<String> {
    let mut paths = inventory["http.docs"].clone();
    for page in &inventory["ref.pages"] {
        if !page.starts_with("index.html ") {
            paths.insert(format!("/_simulator/docs/{page}"));
        }
    }
    for path in include_str!(concat!(env!("OUT_DIR"), "/paths")).lines() {
        paths.insert(
            if path == "/_simulator/landing/" {
                "/_simulator/"
            } else {
                path
            }
            .to_owned(),
        );
    }
    for path in [
        "v1/capabilities",
        "v1/catalog/aws",
        "v1/catalog/azure",
        "v1/catalog/gcp",
        "login",
    ] {
        paths.insert(format!("/_simulator/{path}"));
    }
    for folder in [
        "catalog",
        "gcp-catalog",
        "azure-catalog",
        "azure-data",
        "vmware-cloud",
        "rosa",
    ] {
        paths.insert(format!("/_simulator/docs/{folder}/index.json"));
    }
    paths
}

fn references(folder: &str, reply: &Reply, paths: &mut BTreeSet<String>) -> Result<()> {
    #[derive(Deserialize)]
    struct Entry {
        model: String,
    }
    if reply.status().is_success() {
        for Entry { model } in serde_json::from_slice::<Vec<Entry>>(reply.body())? {
            ensure!(
                !model.is_empty()
                    && model
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b)),
                "invalid model {model:?}"
            );
            paths.insert(format!("{folder}/{model}.json"));
        }
    }
    Ok(())
}

fn http(left: &Client, right: &Client, inventory: &Items, diff: &mut Diff) -> Result<()> {
    let mut paths = paths(inventory);
    let mut seen = BTreeSet::new();
    let mut successful = 0;
    println!("ignored on all responses: Date");
    while let Some(path) = paths.pop_first() {
        if !seen.insert(path.clone()) {
            continue;
        }
        let mut a = get(left, &path)?;
        let mut b = get(right, &path)?;
        if a.status().is_success() && b.status().is_success() {
            successful += 1;
        }
        if matches!(path.as_str(), "/_simulator/console/" | "/_simulator/login") {
            for (side, reply) in [("left", &mut a), ("right", &mut b)] {
                if normalize_editor_nonce(reply)? {
                    println!(
                        "ignored {side} {path}: editor-style-nonce and matching Content-Security-Policy nonce"
                    );
                }
            }
        }
        response(&path, &a, &b, diff).with_context(|| format!("GET {path}"))?;
        if let Some(folder) = path.strip_suffix("/index.json") {
            for reply in [&a, &b] {
                references(folder, reply, &mut paths).with_context(|| format!("GET {path}"))?;
            }
        }
    }
    println!(
        "{successful}/{} HTTP paths successful on both sides",
        seen.len()
    );
    Ok(())
}

pub fn compare(left: &Path, right: &Path) -> Result<Items> {
    let mut observed = Items::new();
    let inventory: Items = serde_json::from_str(include_str!("../../../parity/inventory.json"))?;
    let left = Simulator::new(left)?;
    let right = Simulator::new(right)?;
    let mut diff = Diff::default();
    // Separate state directories let the two optional-schema starts overlap
    // with the CLI and default HTTP checks, even for a single binary.
    std::thread::scope(|scope| -> Result<()> {
        let optional = scope.spawn(|| -> Result<_> {
            Ok((Schema::all_options(&left)?, Schema::all_options(&right)?))
        });
        cli(&left, &right, &inventory, &mut diff)?;
        let a = tempfile::tempdir()?;
        let b = tempfile::tempdir()?;
        left.with_server(a.path(), &[], |l| {
            right.with_server(b.path(), &[], |r| http(l, r, &inventory, &mut diff))
        })?;
        let default = Schema::read(a.path())?;
        database("default", &default, &Schema::read(b.path())?, &mut diff);
        let (a, b) = optional
            .join()
            .map_err(|_| anyhow::anyhow!("schema worker panicked"))??;
        database("all options", &a, &b, &mut diff);
        for object in default.objects.iter().chain(&a.objects) {
            let category = match object.kind.as_str() {
                "table" => "db.tables",
                "trigger" => "db.triggers",
                _ => continue,
            };
            observed
                .entry(category.into())
                .or_default()
                .insert(object.name.clone());
        }
        Ok(())
    })?;
    println!("{} differences", diff.count);
    ensure!(diff.count == 0, "whole comparison differs");
    Ok(observed)
}

#[test]
fn only_matching_nonce_pairs_are_removed() -> Result<()> {
    let value = "abcdefghijklmnopqrstuvwxyz012345";
    let mut reply = Response::builder()
        .header(
            header::CONTENT_SECURITY_POLICY,
            "style-src 'self' 'nonce-bad'",
        )
        .body(format!(r#"<meta name="editor-style-nonce" content="{value}">"#).into_bytes())?;
    assert!(!normalize_editor_nonce(&mut reply)?);
    *reply
        .headers_mut()
        .get_mut(header::CONTENT_SECURITY_POLICY)
        .unwrap() = format!("style-src 'self' 'nonce-{value}'").parse()?;
    assert!(normalize_editor_nonce(&mut reply)?);
    assert_eq!(
        reply.headers()[header::CONTENT_SECURITY_POLICY],
        "style-src 'self' 'nonce-<nonce>'"
    );
    assert_eq!(
        reply.body(),
        br#"<meta name="editor-style-nonce" content="<nonce>">"#
    );
    Ok(())
}
