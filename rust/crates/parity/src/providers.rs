use anyhow::{Context, Result};
use regex::Regex;
use serde_json::{Map, Value};

use crate::Inventory;
use crate::simulator::Snapshot;
use crate::source::{Repo, between, matches};

mod sakura;

fn object(value: &Value) -> Result<&Map<String, Value>> {
    value.as_object().context("expected a JSON object")
}

fn array(value: &Value) -> Result<&[Value]> {
    value
        .as_array()
        .map(Vec::as_slice)
        .context("expected a JSON array")
}

fn string(value: &Value) -> Result<&str> {
    value.as_str().context("expected a JSON string")
}

fn operations(inv: &mut Inventory, category: &str, service: &str, names: &Value) -> Result<()> {
    for name in array(names)? {
        inv.add(category, format!("{service}:{}", string(name)?));
    }
    Ok(())
}

fn aws_catalog(catalog: &str, inv: &mut Inventory) -> Result<()> {
    let row = Regex::new(r"^\| .+? \(`([^`]+)`\) \| .*? \| \S+ \| (\d+) / \d+ \| (.*?) \| ")?;
    for line in catalog
        .lines()
        .filter(|line| line.starts_with("| ") && line.contains("(`"))
    {
        let fields = row.captures(line).context("unexpected AWS service row")?;
        let service = &fields[1];
        inv.add("aws.catalog.services", service);
        let names: Vec<_> = fields[3]
            .split(", ")
            .filter(|name| !name.is_empty())
            .collect();
        // Still compare the names when a deletion left a stale printed count.
        if names.len() != fields[2].parse::<usize>()? {
            inv.problems.push(format!(
                "{service}: expected {} operations, found {}",
                &fields[2],
                names.len()
            ));
        }
        for op in names {
            inv.add("aws.catalog.ops", format!("{service}:{op}"));
        }
    }
    Ok(())
}

fn aws(repo: &Repo, snapshot: &Snapshot, inv: &mut Inventory) -> Result<()> {
    aws_catalog(&repo.read("docs/aws-catalog-services.md")?, inv)?;
    let services = &snapshot.capabilities["services"];
    for (service, value) in object(services)? {
        if service != "catalog"
            && let Some(names) = value.get("operations")
        {
            operations(inv, "aws.native.ops", service, names)?;
        }
    }
    // STS is absent from capabilities. SSM advertises these only with a VM.
    for action in matches(
        r#"action != "([A-Za-z]+)""#,
        &repo.read("internal/aws/sts.go")?,
    )? {
        inv.add("aws.native.ops", format!("sts:{action}"));
    }
    let ssm = repo.read("internal/server/ssm_runtime_capabilities.go")?;
    for group in matches(r"operations = \[\]string\{([^}]+)\}", &ssm)? {
        for action in matches(r#""([A-Za-z]+)""#, &group)? {
            inv.add("aws.native.ops", format!("ssm:{action}"));
        }
    }
    for resource in array(&services["cloudformation"]["resourceTypes"])? {
        inv.add("cfn.native", string(resource)?);
    }
    let routing = repo.read("docs/aws-service-routing.md")?;
    for section in matches(r"(?m)^#{2,4} (.+)$", &routing)? {
        inv.add("routing.sections", section);
    }
    let gaps = between(&routing, "## Fill gaps in emulator stacks", "```cedar")?;
    for name in matches(r"`((?:AWS|Custom)::[A-Za-z0-9:]+)`", gaps)? {
        inv.add("cfn.fill", name);
    }
    for line in snapshot.delegation.lines() {
        let fields: Vec<_> = line.split_whitespace().collect();
        if let ["provision", name, "tenka", ..] = fields.as_slice() {
            inv.add("cfn.fill", *name);
        }
    }
    Ok(())
}

fn gcp(repo: &Repo, snapshot: &Snapshot, inv: &mut Inventory) -> Result<()> {
    for api in array(&snapshot.gcp["apis"])? {
        operations(inv, "gcp.catalog", string(&api["name"])?, &api["methods"])?;
    }
    let cap = object(&snapshot.capabilities)?;
    let optional = object(&snapshot.optional)?;
    for (name, value) in cap
        .iter()
        .chain(optional.iter().filter(|(k, _)| !cap.contains_key(*k)))
    {
        inv.add("capability.keys", name);
        if name.starts_with("gcp") && name != "gcpCatalog" {
            for (key, methods) in object(value)? {
                if (key.to_ascii_lowercase().ends_with("methods") || key == "operations")
                    && methods.is_array()
                {
                    operations(inv, "gcp.dedicated", name, methods)?;
                }
            }
        }
    }
    operations(
        inv,
        "gcp.dedicated",
        "cloudStorage",
        &snapshot.capabilities["cloudStorage"]["gcp"]["operations"],
    )?;
    for (name, path) in [
        (
            "gcpLicenseManager",
            "gcp-license-manager/licensemanager.v1.json",
        ),
        (
            "gcpTelcoAutomation",
            "gcp-telco-automation/telcoautomation.v1.json",
        ),
    ] {
        let document: Value =
            serde_json::from_str(&repo.read(&format!("internal/server/apidocs/{path}"))?)?;
        for item in object(&document["paths"])?.values() {
            for (method, operation) in object(item)? {
                if matches!(method.as_str(), "get" | "post" | "put" | "patch" | "delete") {
                    inv.add(
                        "gcp.dedicated",
                        format!("{name}:{}", string(&operation["operationId"])?),
                    );
                }
            }
        }
    }
    for (name, package) in [
        ("gcpDataStudio", "datastudio"),
        ("gcpUniversalLedger", "universalledger"),
    ] {
        let handler = repo.read(&format!("internal/gcp/{package}/handler.go"))?;
        let methods = between(&handler, "var Methods = []string{", "}")?;
        for method in matches(r#""([a-zA-Z.]+)""#, methods)? {
            inv.add("gcp.dedicated", format!("{name}:{method}"));
        }
    }
    Ok(())
}

fn azure(repo: &Repo, snapshot: &Snapshot, inv: &mut Inventory) -> Result<()> {
    for provider in array(&snapshot.azure["providers"])? {
        operations(
            inv,
            "azure.arm",
            string(&provider["namespace"])?,
            &provider["operations"],
        )?;
    }
    let cap = &snapshot.capabilities;
    for (category, names) in [
        ("azure.queue", &cap["azureQueue"]["operations"]),
        ("azure.blob", &cap["cloudStorage"]["azure"]["operations"]),
    ] {
        for name in array(names)? {
            inv.add(category, string(name)?);
        }
    }
    for package in ["keyvault", "appconfig", "table"] {
        let handler = repo.read(&format!("internal/azure/{package}/handler.go"))?;
        let rows = between(&handler, "var operations = []operation{", "\n}")?;
        for id in matches(r#"ID: "?([A-Za-z_]+)"?"#, rows)? {
            let name = if id == "queryOne" {
                between(&handler, "const queryOne = \"", "\"")?
            } else {
                &id
            };
            inv.add("azure.data", format!("{package}:{name}"));
        }
    }
    Ok(())
}

pub fn collect(repo: &Repo, snapshot: &Snapshot, inv: &mut Inventory) -> Result<()> {
    aws(repo, snapshot, inv).context("AWS")?;
    gcp(repo, snapshot, inv).context("Google Cloud")?;
    azure(repo, snapshot, inv).context("Azure")?;
    sakura::collect(repo, inv).context("Sakura")?;

    let rosa = repo.read("internal/rosa/provider.go")?;
    inv.group(
        "other.ops",
        "ROSA",
        matches(r#"\{"[A-Z]+", Path[^,]*, "([A-Za-z]+)""#, &rosa)?,
    );
    let vmware = repo.read("internal/vmwarecloud/spec.go")?;
    let mut routes = matches(r#"\{Name: "([A-Za-z.]+)", Method:"#, &vmware)?;
    routes.push("POST /csp/gateway/am/api/auth/api-tokens/authorize".into());
    inv.group("other.ops", "VMware Cloud on AWS", routes);

    let claude = repo.read("internal/aws/claudeplatform_gateway.go")?;
    let route = Regex::new(r#"\{"([A-Z]+)", "([a-z/*]+)", \(\*claudeCall\)"#)?;
    inv.group(
        "other.ops",
        "Claude Platform on AWS",
        route
            .captures_iter(&claude)
            .map(|m| format!("{} /v1/{}", &m[1], m[2].replace('*', "{id}"))),
    );
    Ok(())
}

#[test]
fn missing_catalog_operation_is_visible_even_with_a_stale_count() -> Result<()> {
    let mut inventory = Inventory::default();
    aws_catalog(
        "| AWS Account Management (`account`) | #186 | rest-json | 2 / 14 | GetContactInformation | ... |",
        &mut inventory,
    )?;
    assert_eq!(inventory.problems.len(), 1);
    assert_eq!(
        inventory.items["aws.catalog.ops"]
            .iter()
            .collect::<Vec<_>>(),
        ["account:GetContactInformation"]
    );
    Ok(())
}
