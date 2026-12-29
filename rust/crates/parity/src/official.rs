//! S0-5 compares names, not behavior. The routing unit is a catalog resource,
//! including one group per service for operations without a Resource.
mod checkout;

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, ensure};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use serde_json::{Value, json};

use checkout::{Checkout, normalize};

const SERVICE: &str = "(service)";

fn read<T: DeserializeOwned>(path: &Path) -> Result<T> {
    let bytes = fs::read(path).with_context(|| path.display().to_string())?;
    serde_json::from_slice(&bytes).with_context(|| path.display().to_string())
}

#[derive(Default, Serialize)]
struct Counts {
    official_implemented: usize,
    official_unimplemented: usize,
    both: usize,
    missing_in_official: usize,
    unknown_to_official: usize,
    complete: usize,
    partial: usize,
    none: usize,
}

#[derive(Deserialize)]
struct Inventory {
    #[serde(rename = "aws.catalog.ops")]
    catalog: Vec<String>,
    #[serde(rename = "aws.native.ops")]
    native: Vec<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Catalog {
    model: String,
    ops: Vec<Operation>,
    #[serde(default)]
    resources: Vec<Resource>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Operation {
    name: String,
    resource: Option<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Resource {
    kind: String,
    parent: Option<String>,
    parent_service: Option<String>,
    also_parent: Option<String>,
    #[serde(default)]
    refs: BTreeMap<String, String>,
    #[serde(default, rename = "RefIDs")]
    ref_ids: BTreeMap<String, String>,
}

#[derive(Ord, PartialOrd, PartialEq, Eq, Clone, Deserialize, Serialize)]
struct Key {
    service: String,
    resource: String,
}

impl Key {
    fn new(service: &str, resource: &str) -> Self {
        Self {
            service: service.into(),
            resource: resource.into(),
        }
    }
}

#[derive(PartialEq, Eq, Clone, Copy, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
enum Owner {
    Official,
    Tenka,
    #[serde(rename = "未定")]
    Undecided,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Decision {
    service: String,
    resource: String,
    owner: Owner,
    reason: String,
}

type Decisions = BTreeMap<Key, (Owner, String)>;

fn decisions(path: &Path) -> Result<Decisions> {
    let mut map = Decisions::new();
    for d in read::<Vec<Decision>>(path)? {
        let key = Key::new(&d.service, &d.resource);
        ensure!(
            d.owner != Owner::Undecided && !d.reason.trim().is_empty(),
            "expected owner and reason for {}:{}",
            d.service,
            d.resource
        );
        ensure!(
            map.insert(key, (d.owner, d.reason)).is_none(),
            "duplicate decision for {}:{}",
            d.service,
            d.resource
        );
    }
    Ok(map)
}

// Native signing names with a different SDK spelling.
// Catalog services always use metadata.serviceId from the pinned Go models.
fn native_sdk(service: &str) -> &str {
    match service {
        "apigateway" => "API Gateway",
        "autoscaling-plans" => "Auto Scaling Plans",
        "bedrock-runtime" => "Bedrock Runtime",
        "cognito-idp" => "Cognito Identity Provider",
        "connect-decisions" => "ConnectDecisions",
        "connect-health-appointments" => "ConnectHealth",
        "elasticloadbalancing" => "Elastic Load Balancing v2",
        "logs" => "CloudWatch Logs",
        "secretsmanager" => "Secrets Manager",
        _ => service,
    }
}

#[derive(Default)]
struct Overlap {
    both: BTreeSet<String>,
    missing_in_official: Vec<String>,
    unknown_to_official: Vec<String>,
}

fn overlap(checkout: &Checkout, sdk: &str, names: BTreeSet<&str>, counts: &mut Counts) -> Overlap {
    let service = checkout.services.get(&normalize(sdk));
    let mut row = Overlap::default();
    for name in names {
        match service.and_then(|ops| ops.get(name)) {
            Some(true) => {
                row.both.insert(name.into());
            }
            Some(false) => row.missing_in_official.push(name.into()),
            None => row.unknown_to_official.push(name.into()),
        }
    }
    counts.both += row.both.len();
    counts.missing_in_official += row.missing_in_official.len();
    counts.unknown_to_official += row.unknown_to_official.len();
    row
}

#[derive(Serialize, Deserialize)]
struct Assignment {
    #[serde(flatten)]
    key: Key,
    owner: Owner,
    reason: String,
    official: Vec<String>,
    lacking: Vec<String>,
}

type Assignments = BTreeMap<Key, Assignment>;
type References = BTreeMap<(Key, Key), BTreeSet<String>>;

fn collect_references(refs: &mut References, service: &str, resources: Vec<Resource>) {
    for r in resources {
        let mut link = |target: &str, kind: &str, via: String| {
            let pair = (Key::new(service, &r.kind), Key::new(target, kind));
            refs.entry(pair).or_default().insert(via);
        };
        if let Some(parent) = &r.parent {
            link(
                r.parent_service.as_deref().unwrap_or(service),
                parent,
                "Parent".into(),
            );
        }
        if let Some(parent) = &r.also_parent {
            link(service, parent, "AlsoParent".into());
        }
        for (field, members) in [("Refs", r.refs), ("RefIDs", r.ref_ids)] {
            for (member, kind) in members {
                link(service, &kind, format!("{field}.{member}"));
            }
        }
    }
}

fn crossings(refs: References, rows: &Assignments) -> Result<(Vec<Value>, Vec<Value>)> {
    // A kind without a directly bound operation (e.g. eks.cluster) is
    // handled by the service-wide group. Keep the actual kind in the report.
    let resolve = |key: &Key| {
        rows.get(key)
            .or_else(|| rows.get(&Key::new(&key.service, SERVICE)))
            .with_context(|| format!("missing group for {}:{}", key.service, key.resource))
    };
    let mut split = vec![];
    let mut pending = vec![];
    for ((from, to), via) in refs {
        let a = resolve(&from)?;
        let b = resolve(&to)?;
        if a.key == b.key {
            continue;
        }
        let pair = json!({
            "from": from, "from_group": a.key.resource, "from_owner": a.owner,
            "to": to, "to_group": b.key.resource, "to_owner": b.owner, "via": via
        });
        if a.owner == Owner::Undecided || b.owner == Owner::Undecided {
            pending.push(pair);
        } else if a.owner != b.owner {
            split.push(pair);
        }
    }
    Ok((split, pending))
}

fn assign(
    catalog: Catalog,
    both: &BTreeSet<String>,
    decisions: &mut Decisions,
    counts: &mut Counts,
    rows: &mut Assignments,
    refs: &mut References,
) {
    let mut groups = BTreeMap::<String, Vec<String>>::new();
    for op in catalog.ops {
        groups
            .entry(op.resource.unwrap_or_else(|| SERVICE.into()))
            .or_default()
            .push(op.name);
    }
    for (resource, mut names) in groups {
        let key = Key::new(&catalog.model, &resource);
        names.sort();
        let (official, lacking): (Vec<_>, Vec<_>) =
            names.into_iter().partition(|n| both.contains(n));
        let decision = decisions.remove(&key);
        let (owner, reason) = if lacking.is_empty() {
            counts.complete += 1;
            (Owner::Official, "公式が全操作を実装".into())
        } else if official.is_empty() {
            counts.none += 1;
            (Owner::Tenka, "公式の実装がない".into())
        } else {
            counts.partial += 1;
            decision.unwrap_or_else(|| (Owner::Undecided, "公式が一部だけ実装、判断待ち".into()))
        };
        rows.insert(
            key.clone(),
            Assignment {
                key,
                owner,
                reason,
                official,
                lacking,
            },
        );
    }
    collect_references(refs, &catalog.model, catalog.resources);
}

fn diff(previous: &Path, rows: &Assignments) -> Result<()> {
    #[derive(Deserialize)]
    struct Previous {
        resources: Vec<Assignment>,
    }
    let mut before = BTreeMap::new();
    for row in read::<Previous>(previous)?.resources {
        ensure!(
            before.insert(row.key, row.owner).is_none(),
            "duplicate group in previous table"
        );
    }
    ensure!(
        before.keys().eq(rows.keys()),
        "compare official versions with the same catalog"
    );
    let mut changes = vec![];
    for (key, row) in rows {
        if before[key] != row.owner {
            changes.push(json!({"service": key.service, "resource": key.resource,
                "before": before[key], "after": row.owner}));
        }
    }
    println!("{}", serde_json::to_string_pretty(&changes)?);
    Ok(())
}

fn load_catalog(repo: &Path, service: &str, names: &BTreeSet<&str>) -> Result<(String, Catalog)> {
    let model: Value = read(&repo.join(format!("internal/aws/catalog/models/{service}.json")))?;
    let sdk = model["metadata"]["serviceId"]
        .as_str()
        .with_context(|| format!("{service}: missing serviceId"))?;
    let cat: Catalog = read(&repo.join(format!("rust/generated/catalog/{service}.json")))?;
    let ops = cat
        .ops
        .iter()
        .map(|o| o.name.as_str())
        .collect::<BTreeSet<_>>();
    ensure!(
        cat.model == service && cat.ops.len() == names.len() && &ops == names,
        "{service}: catalog and inventory disagree"
    );
    Ok((sdk.to_owned(), cat))
}

pub(crate) fn run(
    root: &Path,
    repo: &Path,
    out: Option<PathBuf>,
    previous: Option<&Path>,
) -> Result<()> {
    let mut counts = Counts::default();
    let checkout = Checkout::read(root, &mut counts)?;
    let inventory: Inventory = read(&repo.join("rust/parity/inventory.json"))?;
    let mut decisions = decisions(&repo.join("rust/parity/official-decisions.json"))?;
    let mut operations = vec![];
    let mut rows = Assignments::new();
    let mut refs = References::new();
    let mut catalog_names = BTreeSet::new();
    for (kind, items) in [
        ("aws.catalog.ops", inventory.catalog),
        ("aws.native.ops", inventory.native),
    ] {
        let mut services = BTreeMap::<&str, BTreeSet<&str>>::new();
        for item in &items {
            let (service, op) = item
                .split_once(':')
                .context("invalid inventory operation")?;
            ensure!(
                services.entry(service).or_default().insert(op),
                "duplicate {item}"
            );
        }
        for (service, names) in services {
            let (sdk, catalog) = if kind == "aws.catalog.ops" {
                let (sdk, cat) = load_catalog(repo, service, &names)?;
                catalog_names.insert(format!("{service}.json"));
                (sdk, Some(cat))
            } else {
                (native_sdk(service).to_owned(), None)
            };
            let matches = overlap(&checkout, &sdk, names, &mut counts);
            if let Some(cat) = catalog {
                assign(
                    cat,
                    &matches.both,
                    &mut decisions,
                    &mut counts,
                    &mut rows,
                    &mut refs,
                );
            }
            operations.push(json!({
                "kind": kind, "service": service, "sdk_id": sdk,
                "both": matches.both, "missing_in_official": matches.missing_in_official,
                "unknown_to_official": matches.unknown_to_official
            }));
        }
    }
    for entry in fs::read_dir(repo.join("rust/generated/catalog"))? {
        let name = entry?.file_name();
        if name.to_string_lossy().ends_with(".json") {
            ensure!(
                catalog_names.contains(name.to_str().context("invalid catalog file")?),
                "unexpected catalog {name:?}"
            );
        }
    }
    if let Some(key) = decisions.keys().next() {
        anyhow::bail!("unknown decision {}:{}", key.service, key.resource);
    }
    if let Some(path) = previous {
        return diff(path, &rows);
    }
    let (cross, pending) = crossings(refs, &rows)?;
    let report = json!({
        "official_commit": checkout.commit, "official_dirty": checkout.dirty,
        "counts": counts, "operations": operations,
        "resources": rows.into_values().collect::<Vec<_>>(),
        "cross_references": cross, "pending_references": pending
    });
    let path = out.unwrap_or_else(|| repo.join("rust/generated/official-ownership.json"));
    fs::write(
        &path,
        format!("{}\n", serde_json::to_string_pretty(&report)?),
    )?;
    println!(
        "{}: {}, split {}, pending {}",
        path.display(),
        serde_json::to_string(&counts)?,
        cross.len(),
        pending.len()
    );
    Ok(())
}
