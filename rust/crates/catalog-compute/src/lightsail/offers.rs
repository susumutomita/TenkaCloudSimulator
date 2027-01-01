//! The blueprints and bundles are the records that the AWS CLI reference
//! shows in its examples. Every one is active, for LINUX_UNIX and without a
//! minimum power, so each blueprint fits each bundle.
use tenka_sim_aws_catalog::{
    attach::{Operator, fault, text},
    dispatch::Fields,
    raw::Raw,
    value::Failure,
};

fn string(text: &str) -> Raw {
    Raw::String(text.into())
}
fn number(text: &str) -> Raw {
    Raw::Number(text.into())
}
fn record<const N: usize>(members: [(&str, Raw); N]) -> Fields {
    members.map(|(name, value)| (name.into(), value)).into()
}

fn blueprint([id, name, group, version, product]: [&str; 5]) -> Fields {
    let url = format!("https://aws.amazon.com/marketplace/pp/{product}");
    record([
        ("blueprintId", string(id)),
        ("name", string(name)),
        ("group", string(group)),
        ("type", string("app")),
        ("isActive", Raw::Bool(true)),
        ("minPower", number("0")),
        ("version", string(version)),
        ("versionCode", string("1")),
        ("licenseUrl", string(&format!("{url}#pdp-usage"))),
        ("productUrl", string(&url)),
        ("platform", string("LINUX_UNIX")),
    ])
}

/// The size, name, price, disk, power, memory and transfer of a bundle.
fn bundle([size, name, price, disk, power, memory, transfer]: [&str; 7]) -> Fields {
    record([
        ("bundleId", string(&format!("{size}_3_0"))),
        ("name", string(name)),
        ("instanceType", string(size)),
        ("price", number(price)),
        ("cpuCount", number("2")),
        ("diskSizeInGb", number(disk)),
        ("isActive", Raw::Bool(true)),
        ("power", number(power)),
        ("ramSizeInGb", number(memory)),
        ("transferPerMonthInGb", number(transfer)),
        ("supportedPlatforms", Raw::Array(vec![string("LINUX_UNIX")])),
    ])
}

pub(super) fn blueprints(_: &Operator) -> Result<Vec<Fields>, Failure> {
    Ok([
        [
            "wordpress",
            "WordPress",
            "wordpress",
            "6.5.3-0",
            "B00NN8Y43U",
        ],
        [
            "lamp_8_bitnami",
            "LAMP (PHP 8)",
            "lamp_8",
            "8.2.18-4",
            "prodview-6g3gzfcih6dvu",
        ],
        ["nodejs", "Node.js", "node", "18.20.2-0", "B00NNZUAKO"],
    ]
    .map(blueprint)
    .into())
}

pub(super) fn bundles(_: &Operator) -> Result<Vec<Fields>, Failure> {
    Ok([
        ["nano", "Nano", "5", "20", "298", "0.5", "1024"],
        ["micro", "Micro", "7", "40", "500", "1", "2048"],
        ["small", "Small", "12", "60", "1000", "2", "3072"],
    ]
    .map(bundle)
    .into())
}

/// The record that a creation names.
pub(super) fn named(records: Vec<Fields>, member: &str, id: &str) -> Result<Fields, Failure> {
    records
        .into_iter()
        .find(|record| text(record, member) == id)
        .ok_or_else(|| {
            let message = format!("The {member} {id} does not exist.");
            fault("notfound", "NotFoundException", message)
        })
}
