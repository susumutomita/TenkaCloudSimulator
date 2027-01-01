//! Native CloudFormation documents. Struct field order and omission follow
//! the SQLite representation written by Go's encoding/json.
use super::{Error, Result, escape};
use rusqlite::{Connection, Transaction, params};
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_rules::cfn::events as rules;

type Strings = BTreeMap<String, String>;

fn nullable<'de, T: Deserialize<'de> + Default, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<T, D::Error> {
    Ok(Option::<T>::deserialize(d)?.unwrap_or_default())
}

fn resources<S: Serializer>(values: &[Resource], s: S) -> std::result::Result<S::Ok, S::Error> {
    // Go starts with a nil slice, including when conditions skip every resource.
    if values.is_empty() {
        s.serialize_none()
    } else {
        values.serialize(s)
    }
}

// Go encodes the generation marker as a struct in declaration order.
fn native<S: Serializer>(marker: &Option<Value>, s: S) -> std::result::Result<S::Ok, S::Error> {
    use serde::ser::SerializeMap;
    let Some(m) = marker else {
        return s.serialize_none();
    };
    let mut map = s.serialize_map(None)?;
    for name in [
        "Generation",
        "RoleName",
        "RoleID",
        "MetadataHash",
        "StateHash",
    ] {
        let text = m[name].as_str().unwrap_or_default();
        if name == "Generation" || !text.is_empty() {
            map.serialize_entry(name, text)?;
        }
    }
    map.end()
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Resource {
    #[serde(rename = "LogicalID")]
    pub logical_id: String,
    #[serde(rename = "Type")]
    pub kind: String,
    #[serde(rename = "PhysicalID")]
    pub physical_id: String,
    pub properties: Value,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub retain: bool,
    #[serde(
        serialize_with = "native",
        rename = "NativeIAM",
        skip_serializing_if = "Option::is_none"
    )]
    pub native_iam: Option<Value>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub state_hash: String,
    #[serde(
        skip_serializing_if = "BTreeMap::is_empty",
        deserialize_with = "nullable"
    )]
    pub state_parts: Strings,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub custom: Option<Custom>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub launch: String,
}

#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Record {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub status: String,
    pub client_token: String,
    pub request_hash: String,
    #[serde(deserialize_with = "nullable")]
    pub tags: Strings,
    pub name: String,
    #[serde(rename = "ID")]
    pub id: String,
    pub region: String,
    pub created: String,
    #[serde(deserialize_with = "nullable")]
    pub outputs: Strings,
    #[serde(serialize_with = "resources", deserialize_with = "nullable")]
    pub resources: Vec<Resource>,
    #[serde(deserialize_with = "nullable")]
    pub parameters: Strings,
    #[serde(
        skip_serializing_if = "BTreeMap::is_empty",
        deserialize_with = "nullable"
    )]
    pub resolved_parameters: Strings,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub template: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub status_reason: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deferred: Option<Deferred>,
}

#[cfg(any(feature = "stack-ecr", feature = "stack-rds"))]
impl Record {
    /// The name of a resource whose declaration gives none, for a service that takes
    /// only lower case and no two hyphens in a row.
    pub fn generated_name(&self, key: &str) -> String {
        let unique = crate::shared::sdk::digest_text(format!("{}\0{key}", self.id).as_bytes());
        let mut name = format!(
            "{}-{}-{}",
            self.name.chars().take(24).collect::<String>(),
            key.chars().take(24).collect::<String>(),
            &unique[..12]
        )
        .to_ascii_lowercase();
        while name.contains("--") {
            name = name.replace("--", "-");
        }
        name
    }
}

pub(super) fn internal() -> Error {
    Error(
        "InternalFailure",
        "Simulator stack operation failed.".into(),
    )
}

pub(super) fn insert(tx: &Transaction<'_>, record: &Record) -> Result<()> {
    let count: i64 = tx
        .query_row("SELECT count(*) FROM aws_cfn_stacks", [], |r| r.get(0))
        .map_err(|_| internal())?;
    if count >= rules::STACK_LIMIT {
        return Err(Error(
            "LimitExceededException",
            "Simulator stack limit reached.".into(),
        ));
    }
    let document = crate::shared::wire::encode(record);
    rules::size(document.len()).map_err(Error::validation)?;
    tx.execute(
        "INSERT INTO aws_cfn_stacks VALUES(?,?,?,?)",
        params![record.region, record.name, record.id, document],
    )
    .map_err(|e| {
        if e.sqlite_error_code() == Some(rusqlite::ErrorCode::ConstraintViolation) {
            Error("AlreadyExistsException", "Stack already exists.".into())
        } else {
            internal()
        }
    })?;
    Ok(())
}

pub(super) fn load(db: &Connection, region: &str, name: &str) -> Result<Vec<Record>> {
    let sql = "SELECT document FROM aws_cfn_stacks WHERE region=? AND (?='' OR name=? OR id=?) ORDER BY name";
    let mut stmt = db.prepare(sql).map_err(|_| internal())?;
    let rows = stmt
        .query_map([region, name, name, name], |r| r.get::<_, String>(0))
        .map_err(|_| internal())?;
    let mut records = Vec::new();
    for row in rows {
        records.push(serde_json::from_str(&row.map_err(|_| internal())?).map_err(|_| internal())?);
    }
    if !name.is_empty() && records.is_empty() {
        return Err(Error::validation("Stack does not exist."));
    }
    Ok(records)
}

pub(super) fn template(
    db: &Connection,
    region: &str,
    name: &str,
    stage: &str,
    mut authorize: impl FnMut(&str) -> Result<()>,
) -> Result<String> {
    rules::template(name, stage).map_err(Error::validation)?;
    let records = load(db, region, name)?;
    let record = &records[0];
    authorize(&record.id)?;
    if record.template.is_empty() {
        return Err(Error::validation(
            "The version that created this stack did not save its template.",
        ));
    }
    Ok(format!(
        "<TemplateBody>{}</TemplateBody><StagesAvailable><member>Original</member><member>Processed</member></StagesAvailable>",
        escape(&record.template)
    ))
}

pub(super) fn describe(
    db: &Connection,
    region: &str,
    name: &str,
    mut authorize: impl FnMut(&str) -> Result<()>,
) -> Result<String> {
    if name.is_empty() {
        authorize("*")?;
    }
    let records = load(db, region, name)?;
    let mut out = String::from("<Stacks>");
    for record in records {
        authorize(&record.id)?;
        out.push_str(&format!("<member><StackId>{}</StackId><StackName>{}</StackName><CreationTime>{}</CreationTime><StackStatus>{}</StackStatus>",
            escape(&record.id),escape(&record.name),record.created,escape(rules::status(&record.status))));
        if !record.status_reason.is_empty() {
            out.push_str(&format!(
                "<StackStatusReason>{}</StackStatusReason>",
                escape(&record.status_reason)
            ));
        }
        out.push_str("<Outputs>");
        for (k, v) in record.outputs {
            out.push_str(&format!(
                "<member><OutputKey>{}</OutputKey><OutputValue>{}</OutputValue></member>",
                escape(&k),
                escape(&v)
            ));
        }
        out.push_str("</Outputs><Tags>");
        for (k, v) in record.tags {
            out.push_str(&format!(
                "<member><Key>{}</Key><Value>{}</Value></member>",
                escape(&k),
                escape(&v)
            ));
        }
        out.push_str("</Tags><Parameters>");
        for (k, v) in record.resolved_parameters {
            let saved = record.parameters.get(&k).map_or("", String::as_str);
            out.push_str(&format!("<member><ParameterKey>{}</ParameterKey><ParameterValue>{}</ParameterValue><ResolvedValue>{}</ResolvedValue></member>",escape(&k),escape(saved),escape(&v)));
        }
        out.push_str("</Parameters></member>");
    }
    out.push_str("</Stacks>");
    Ok(out)
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Custom {
    pub declared: Value,
    pub function: String,
    pub timeout: u64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub state: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub request: Option<Pending>,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub attributes: Strings,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub no_echo: bool,
}
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub(crate) struct Pending {
    #[serde(rename = "StackID")]
    pub stack_id: String,
    #[serde(rename = "RequestID")]
    pub request_id: String,
    #[serde(rename = "InvocationID")]
    pub invocation_id: String,
}
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Deferred {
    pub known: Strings,
    pub outputs: BTreeMap<String, Value>,
    pub left: usize,
}
