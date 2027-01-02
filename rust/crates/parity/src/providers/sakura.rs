use anyhow::{Context, Result};
use regex::Regex;

use crate::Inventory;
use crate::source::{Repo, between, matches};

fn crud(name: &str) -> [String; 5] {
    [
        format!("GET /{name}"),
        format!("POST /{name}"),
        format!("GET /{name}/{{id}}"),
        format!("PUT /{name}/{{id}}"),
        format!("DELETE /{name}/{{id}}"),
    ]
}

fn iaas(repo: &Repo, inv: &mut Inventory) -> Result<()> {
    let mut disks = Vec::from(crud("disk"));
    disks.extend(crud("server"));
    for route in [
        "PUT /disk/{id}/to/server/{server}",
        "DELETE /disk/{id}/to/server",
        "GET /server/{id}/interface",
    ] {
        disks.push(route.into());
    }
    inv.group("other.ops", "Sakura IaaS disk / server", disks);

    let kinds = repo.read("internal/sakura/iaas/resource_kinds.go")?;
    let mut network = vec![
        "GET /switch/{id}/server".into(),
        "PUT /interface/{id}/to/switch/shared".into(),
    ];
    let kind = Regex::new(r#"(?m)^\t\t"([a-z]+)": \{one:.*?limit: \d+.*$"#)?;
    for row in kind.captures_iter(&kinds) {
        let name = &row[1];
        network.extend(crud(name));
        if let Some((_, rest)) = row[0].split_once("to: []string{") {
            for target in matches(r#""([a-z]+)""#, rest)? {
                network.push(format!("PUT /{name}/{{id}}/to/{target}/{{target}}"));
                network.push(format!("DELETE /{name}/{{id}}/to/{target}"));
            }
        }
    }
    inv.group("other.ops", "Sakura IaaS network", network);
    Ok(())
}

fn storage(repo: &Repo, inv: &mut Inventory) -> Result<()> {
    let manage = repo.read("internal/sakura/objectstorage/manage.go")?;
    let mut routes = matches(HTTP_ROUTE, &manage)?;
    for owner in ["account", "permissions/{id}"] {
        for (method, key) in [
            ("GET", ""),
            ("POST", ""),
            ("GET", "/{key}"),
            ("DELETE", "/{key}"),
        ] {
            routes.push(format!("{method} /{{site}}/v2/{owner}/keys{key}"));
        }
    }
    // Refusals are also part of the contract.
    routes.push("405 /{site}/v2/buckets/{name}/plan".into());
    let refused = manage
        .lines()
        .find(|line| line.contains("range []string{\"/fed/v1/buckets/{name}/replication\""))
        .context("missing unsupported bucket routes")?;
    for path in matches(r#""([^"]+)""#, refused)? {
        routes.push(format!("501 {path}"));
    }
    inv.group("other.ops", "Sakura Object Storage", routes);

    let s3 = repo.read("internal/sakura/objectstorage/s3.go")?;
    let rows = between(&s3, "var operations = []operation{", "\n}")?;
    let op = Regex::new(
        r#"^\t\{(object: true, )?method: "([A-Z]+)"(?:, sub: "([a-zA-Z-]+)")?.*?run: \(\*request\)\.(\w+)\}"#,
    )?;
    let mut routes = vec!["GET / listBuckets".into()];
    for line in rows.lines().filter(|line| line.starts_with("\t{")) {
        let item = op
            .captures(line)
            .with_context(|| format!("unknown S3 operation: {line}"))?;
        let key = if item.get(1).is_some() { "/{key}" } else { "" };
        let query = item
            .get(3)
            .map(|m| format!("?{}", m.as_str()))
            .unwrap_or_default();
        routes.push(format!("{} /{{bucket}}{key}{query} {}", &item[2], &item[4]));
    }
    inv.group(
        "other.ops",
        "Sakura Object Storage S3 (isk01, tky01)",
        routes,
    );
    Ok(())
}

const HTTP_ROUTE: &str = r#""((?:GET|POST|PUT|DELETE|PATCH) /[^"]+)""#;

pub fn collect(repo: &Repo, inv: &mut Inventory) -> Result<()> {
    iaas(repo, inv)?;
    storage(repo, inv)?;
    let mut app = String::new();
    for path in repo
        .go_files()
        .filter(|p| p.starts_with("internal/sakura/apprun/"))
    {
        app.push_str(&repo.read(path)?);
    }
    inv.group("other.ops", "Sakura AppRun", matches(HTTP_ROUTE, &app)?);
    Ok(())
}
