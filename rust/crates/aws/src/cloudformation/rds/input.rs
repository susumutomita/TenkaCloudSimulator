//! Translate resolved stack properties before invoking the native RDS input reader.
use crate::cfn::{
    Error, Result,
    records::{Record, Resource},
    vpc,
};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::rds::stack::{self, Prepared};
use time::OffsetDateTime;

#[cfg(test)]
mod tests;

pub(crate) const INSTANCE: &str = "AWS::RDS::DBInstance";
pub(crate) const SUBNET_GROUP: &str = "AWS::RDS::DBSubnetGroup";

pub(crate) fn kind(k: &str) -> bool {
    matches!(k, INSTANCE | SUBNET_GROUP)
}
pub(crate) fn record_kind(k: &str) -> &'static str {
    if k == INSTANCE {
        "dbInstance"
    } else {
        "dbSubnetGroup"
    }
}

// Borrow private values from the stack. Neither the prepared RDS request nor
// the resource attributes contain a password.
#[derive(Default)]
pub(crate) struct Database<'a> {
    pub database: &'a str,
    pub username: &'a str,
    pub password: &'a str,
    pub port: u16,
}

fn name(s: &str, reserved: &[&str]) -> bool {
    s.len() <= 63
        && s.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        && s.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
        && !s.to_ascii_lowercase().starts_with("pg_")
        && !reserved.iter().any(|word| s.eq_ignore_ascii_case(word))
}
fn version(s: &str) -> bool {
    s == "15"
        || s.strip_prefix("15.").is_some_and(|minor| {
            (1..=3).contains(&minor.len()) && minor.bytes().all(|b| b.is_ascii_digit())
        })
}
fn password(s: &str) -> bool {
    (8..=128).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_graphic() && !matches!(b, b'"' | b'/' | b'@'))
}
fn scalar(value: &Value, key: &str) -> Result<String> {
    match value {
        Value::String(s) if !s.is_empty() => Ok(s.clone()),
        Value::Number(n) => Ok(n.to_string()),
        _ => Err(Error::validation(format!("invalid value of {key}"))),
    }
}

// Match Go's %q for unsupported property names, including control characters.
fn quoted(key: &str) -> String {
    use std::{fmt::Write, sync::LazyLock};
    static PRINTABLE: LazyLock<regex::Regex> =
        LazyLock::new(|| regex::Regex::new(r"[\pL\pM\pN\pP\pS]").unwrap());
    let mut out = String::from("\"");
    for ch in key.chars() {
        match ch {
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\x0c' => out.push_str("\\f"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\x0b' => out.push_str("\\v"),
            '\\' | '"' => {
                out.push('\\');
                out.push(ch);
            }
            c if c.is_ascii_control() => write!(out, "\\x{:02x}", c as u32).unwrap(),
            c if c.is_ascii() || PRINTABLE.is_match(c.encode_utf8(&mut [0; 4])) => out.push(c),
            c if c as u32 <= 0xffff => write!(out, "\\u{:04x}", c as u32).unwrap(),
            c => write!(out, "\\U{:08x}", c as u32).unwrap(),
        }
    }
    out.push('"');
    out
}

fn instance(p: &Value) -> Result<(Value, Database<'_>)> {
    let mut input = Value::Object(Default::default());
    let mut engine = Database {
        database: p["DBName"].as_str().unwrap_or_default(),
        username: p["MasterUsername"].as_str().unwrap_or_default(),
        password: p["MasterUserPassword"].as_str().unwrap_or_default(),
        port: 5432,
    };
    for (key, value) in p.as_object().into_iter().flatten() {
        let k = key.as_str();
        let boolean = match k {
            "Tags" | "VPCSecurityGroups" => {
                input[if k == "Tags" {
                    k
                } else {
                    "VpcSecurityGroupIds"
                }] = value.clone();
                continue;
            }
            "AutoMinorVersionUpgrade"
            | "CopyTagsToSnapshot"
            | "DeletionProtection"
            | "MultiAZ"
            | "PubliclyAccessible"
            | "StorageEncrypted" => true,
            "DBInstanceClass"
            | "DBInstanceIdentifier"
            | "DBName"
            | "DBSubnetGroupName"
            | "Engine"
            | "EngineVersion"
            | "MasterUsername"
            | "StorageType"
            | "AllocatedStorage"
            | "BackupRetentionPeriod"
            | "MaxAllocatedStorage"
            | "MasterUserPassword"
            | "Port" => false,
            _ => {
                return Err(Error::validation(format!(
                    "unsupported DB instance property {}",
                    quoted(k)
                )));
            }
        };
        if value.as_str().is_some_and(|v| v.contains("{{resolve:")) {
            return Err(Error::validation(format!(
                "{k}: dynamic references are not supported here; pass the value in a parameter with NoEcho"
            )));
        }
        if boolean {
            input[k] = Value::Bool(vpc::flag(p, k, false)?);
        } else if k == "MasterUserPassword" {
            if !value.is_number() && engine.password.is_empty() {
                return Err(Error::validation("invalid value of MasterUserPassword"));
            }
        } else {
            let text = scalar(value, k)?;
            match k {
                "Port" => (),
                // The catalog accepts both json.Number and decimal strings.
                // Leave malformed integers for its member-specific diagnostics.
                "AllocatedStorage" | "BackupRetentionPeriod" | "MaxAllocatedStorage" => {
                    input[k] = text
                        .parse::<i64>()
                        .map(Value::from)
                        .unwrap_or(Value::String(text));
                }
                _ => input[k] = Value::String(text),
            }
        }
    }
    if let Some(port) = p.get("Port") {
        engine.port = scalar(port, "Port")?
            .parse::<u16>()
            .ok()
            .filter(|n| *n >= 1150)
            .ok_or_else(|| Error::validation("Port must be from 1150 to 65535"))?;
    }
    let message = if input["Engine"] != "postgres" {
        "a DB instance of a stack supports only the engine postgres"
    } else if input["EngineVersion"].as_str().is_some_and(|s| !version(s)) {
        "a DB instance of a stack runs PostgreSQL 15: leave EngineVersion out, or set it to 15 or a minor version of it"
    } else if !name(
        engine.username,
        &[
            "admin",
            "none",
            "public",
            "rdsadmin",
            "rds_superuser",
            "user",
        ],
    ) {
        "MasterUsername must be 1 to 63 letters, digits or underscores, start with a letter and not be a reserved word"
    } else if !password(engine.password) {
        r#"MasterUserPassword must be 8 to 128 printable ASCII characters other than a space, /, " and @"#
    } else if !engine.database.is_empty()
        && !name(engine.database, &["rdsadmin", "template0", "template1"])
    {
        "DBName must be 1 to 63 letters, digits or underscores, start with a letter and not be a reserved word"
    } else if input["DBSubnetGroupName"].is_null() || input["VpcSecurityGroupIds"].is_null() {
        "a DB instance of a stack requires DBSubnetGroupName and VPCSecurityGroups: the simulator has no default VPC"
    } else if input["PubliclyAccessible"].as_bool() != Some(false) {
        "a DB instance of a stack requires PubliclyAccessible: false: only the instance of the same stack reaches it"
    } else if input["MultiAZ"].as_bool() == Some(true) {
        "a DB instance of a stack has no standby in another Availability Zone: leave MultiAZ out or set it to false"
    } else if input["DeletionProtection"].as_bool() == Some(true) {
        "a DB instance of a stack is deleted with the stack: leave DeletionProtection out or set it to false"
    } else {
        return Ok((input, engine));
    };
    Err(Error::validation(message))
}

fn suffix(s: &str) -> String {
    use std::fmt::Write;
    let mut out = String::with_capacity(12);
    for byte in Sha256::digest(s).iter().take(6) {
        write!(out, "{byte:02x}").unwrap();
    }
    out
}

fn generated(record: &Record, key: &str) -> String {
    let unique = suffix(&format!("{}\0{key}", record.id));
    let mut name = format!(
        "{}-{}-{unique}",
        record.name.chars().take(24).collect::<String>(),
        key.chars().take(24).collect::<String>()
    )
    .to_ascii_lowercase();
    while name.contains("--") {
        name = name.replace("--", "-");
    }
    name
}

pub(crate) fn read<'a>(
    record: &Record,
    key: &str,
    k: &str,
    p: &'a Value,
) -> Result<(Prepared, Database<'a>)> {
    read_at(record, key, k, p, OffsetDateTime::UNIX_EPOCH)
}

pub(crate) fn read_at<'a>(
    record: &Record,
    key: &str,
    k: &str,
    p: &'a Value,
    now: OffsetDateTime,
) -> Result<(Prepared, Database<'a>)> {
    let (op, member, (mut input, engine)) = if k == INSTANCE {
        ("CreateDBInstance", "DBInstanceIdentifier", instance(p)?)
    } else {
        let mut group = Value::Object(Default::default());
        for (name, v) in p.as_object().into_iter().flatten() {
            if !matches!(
                name.as_str(),
                "DBSubnetGroupDescription" | "DBSubnetGroupName" | "SubnetIds" | "Tags"
            ) {
                return Err(Error::validation(format!(
                    "unsupported DB subnet group property {}",
                    quoted(name)
                )));
            }
            group[name.as_str()] = v.clone();
        }
        (
            "CreateDBSubnetGroup",
            "DBSubnetGroupName",
            (group, Database::default()),
        )
    };
    if input.get(member).is_none() {
        input[member] = Value::String(generated(record, key));
    }
    let prepared = stack::prepare(&record.region, "000000000000", op, &input, now)
        .map_err(|e| Error::validation(e.to_string()))?;
    Ok((prepared, engine))
}

pub(crate) fn endpoint(region: &str, stack_id: &str, name: &str) -> String {
    format!("{name}.{}.{region}.rds.simulator.invalid", suffix(stack_id))
}
pub(crate) fn compile(
    record: &Record,
    key: &str,
    k: &str,
    p: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    let (declared, engine) =
        read(record, key, k, p).map_err(|e| Error::validation(format!("{key}: {}", e.1)))?;
    let name = declared.name().to_string();
    if k == INSTANCE {
        attrs.insert(
            format!("{key}.Endpoint.Address"),
            endpoint(&record.region, &record.id, &name),
        );
        attrs.insert(format!("{key}.Endpoint.Port"), engine.port.to_string());
        attrs.insert(format!("{key}.DBInstanceArn"), declared.arn().to_string());
    }
    Ok(name)
}
pub(crate) fn database(record: &Record) -> Option<&Resource> {
    record.resources.iter().find(|r| r.kind == INSTANCE)
}
pub(crate) fn check(record: &Record) -> Result<()> {
    let Some(db) = database(record) else {
        return Ok(());
    };
    let Some(host) = record
        .resources
        .iter()
        .find(|r| r.kind == "AWS::EC2::Instance")
    else {
        return Err(Error::validation(format!(
            "{} needs an AWS::EC2::Instance in the same stack: in the simulator its virtual machine runs the database engine",
            db.logical_id
        )));
    };
    if record
        .resources
        .iter()
        .any(|r| r.kind == INSTANCE && r.logical_id != db.logical_id)
    {
        return Err(Error::validation(
            "only one AWS::RDS::DBInstance per stack is supported",
        ));
    }
    let vpc = |kind: &str, id: &str| {
        record
            .resources
            .iter()
            .find(|r| r.kind == kind && r.physical_id == id)
            .and_then(|r| r.properties["VpcId"].as_str())
            .unwrap_or_default()
    };
    let home = vpc(
        "AWS::EC2::Subnet",
        host.properties["SubnetId"].as_str().unwrap_or_default(),
    );
    let groups = db.properties["VPCSecurityGroups"]
        .as_array()
        .map(Vec::as_slice)
        .unwrap_or_default();
    let mut seen = BTreeSet::new();
    if home.is_empty()
        || !(1..=5).contains(&groups.len())
        || groups.iter().any(|id| {
            let id = id.as_str().unwrap_or_default();
            vpc("AWS::EC2::SecurityGroup", id) != home || !seen.insert(id)
        })
    {
        return Err(Error::validation(format!(
            "{} needs one to five different security groups of this stack in the VPC of its instance",
            db.logical_id
        )));
    }
    Ok(())
}
