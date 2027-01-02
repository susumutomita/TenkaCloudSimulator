//! Bounded index mappings keyed by the synthetic domain's creation sequence.
use super::*;
use crate::mutation;
use rusqlite::{OptionalExtension, params};
use std::collections::BTreeMap;

pub(crate) const HOOKS: &[Attachment] = &[
    ("opensearch.CreateIndex.handle", Hook::Handle(index)),
    ("opensearch.GetIndex.handle", Hook::Handle(index)),
    ("opensearch.UpdateIndex.handle", Hook::Handle(index)),
];

#[derive(Default, serde::Serialize, serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct Mapping {
    fields: BTreeMap<String, String>,
    #[serde(default)]
    strict: bool,
}

fn invalid(msg: impl Into<String>) -> crate::references::Error {
    Failure::from(crate::raw::Fault::invalid(msg)).into()
}

fn field_name(name: &str) -> bool {
    name.len() <= 64
        && name
            .as_bytes()
            .first()
            .is_some_and(u8::is_ascii_alphanumeric)
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

impl Mapping {
    fn merge(&mut self, schema: Option<&Raw>) -> Result<()> {
        let Some(Raw::Object(schema)) = schema else {
            return Err(invalid("IndexSchema must be an object."));
        };
        if schema.keys().any(|k| k != "mappings") {
            return Err(invalid("Only mappings is supported in IndexSchema."));
        }
        let Some(mappings) = schema.get("mappings") else {
            return Ok(());
        };
        let Raw::Object(m) = mappings else {
            return Err(invalid("mappings must be an object."));
        };
        if m.keys().any(|k| k != "properties" && k != "dynamic") {
            return Err(invalid(
                "Only properties and dynamic are supported in mappings.",
            ));
        }
        if m.contains_key("dynamic") {
            if text(m, "dynamic") != "strict" {
                return Err(invalid("mappings.dynamic must be strict."));
            }
            self.strict = true;
        }
        let Some(props) = m.get("properties") else {
            return Ok(());
        };
        let Raw::Object(props) = props else {
            return Err(invalid("mappings.properties must be an object."));
        };
        for (name, field) in props {
            let Raw::Object(def) = field else {
                return Err(invalid(format!(
                    "Field {name} must be an object with a type."
                )));
            };
            let kind = text(def, "type");
            if !field_name(name) || def.len() != 1 || !matches!(kind, "text" | "keyword") {
                return Err(invalid(format!(
                    "Unsupported field {name}. Only top-level text and keyword fields are supported."
                )));
            }
            if let Some(prev) = self.fields.get(name)
                && prev != kind
            {
                return Err(invalid(format!(
                    "Field {name} is mapped as {prev}; the type of a mapped field cannot be changed."
                )));
            }
            self.fields.insert(name.clone(), kind.to_owned());
            if self.fields.len() > 16 {
                return Err(invalid("An index maps at most 16 fields in the simulator."));
            }
        }
        Ok(())
    }
    fn schema(&self) -> Value {
        let properties: BTreeMap<_, _> = self
            .fields
            .iter()
            .map(|(n, t)| (n, json!({"type":t})))
            .collect();
        let mut mappings = json!({"properties":properties});
        if self.strict {
            mappings["dynamic"] = json!("strict")
        }
        json!({"IndexSchema":{"mappings":mappings}})
    }
}

fn index(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let name = text(q.input, "IndexName");
    if name.is_empty()
        || name.len() > 255
        || matches!(name, "." | "..")
        || name.starts_with(['_', '-'])
        || name
            .chars()
            .any(|c| c.is_control() || c.is_ascii_uppercase() || r#" ,:"+/*\|?#><"#.contains(c))
    {
        return Err(invalid("Invalid IndexName."));
    }
    let domain = text(q.input, "DomainName");
    let region = &q.call.region;
    let arn = attach::arn(q, "domain", domain)?;
    q.auth.authorize(&arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let (seq, doc): (i64, String) = tx.query_row(
        "SELECT seq,document FROM aws_catalog_resources
         WHERE service='opensearch' AND region=? AND kind='domain' AND parent='' AND name=? AND arn=?",
        params![region,domain,arn],
        |r| Ok((r.get(0)?,r.get(1)?)),
    ).optional()?.ok_or_else(|| attach::fault("notfound","ResourceNotFoundException",format!("The domain {domain} does not exist.")))?;
    let doc = crate::raw::json_object(doc.as_bytes())
        .map_err(|_| store::Error::Invalid("invalid domain document"))?;
    const VERSIONS: &[&str] = &[
        "3.9", "3.7", "3.5", "3.3", "3.1", "2.19", "2.17", "2.15", "2.13", "2.11", "2.9", "2.7",
        "2.5", "2.3", "1.3", "1.2", "1.1", "1.0",
    ];
    if doc.contains_key("EngineVersion")
        && !text(&doc, "EngineVersion")
            .strip_prefix("OpenSearch_")
            .is_some_and(|v| VERSIONS.contains(&v))
    {
        return Err(invalid("The domain engine version is not supported."));
    }
    let stored: Option<String> = tx
        .query_row(
            "SELECT mappings FROM aws_opensearch_indexes
         WHERE region=? AND domain_seq=? AND name=?",
            params![region, seq, name],
            |r| r.get(0),
        )
        .optional()?;
    let create = q.call.name == "CreateIndex";
    let mut mapping = if create {
        if stored.is_some() {
            return Err(attach::fault(
                "conflict",
                "ResourceAlreadyExistsException",
                format!("The index {name} already exists in domain {domain}."),
            )
            .into());
        }
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_opensearch_indexes WHERE region=? AND domain_seq=?",
            params![region, seq],
            |r| r.get(0),
        )?;
        if count >= 16 {
            return Err(invalid(
                "A domain or collection holds at most 16 indexes in the simulator.",
            ));
        }
        Mapping::default()
    } else {
        let stored = stored.ok_or_else(|| {
            attach::fault(
                "notfound",
                "ResourceNotFoundException",
                format!("The index {name} does not exist in domain {domain}."),
            )
        })?;
        serde_json::from_str::<Mapping>(&stored)
            .ok()
            .filter(|m| {
                m.fields.len() <= 16
                    && m.fields
                        .iter()
                        .all(|(n, t)| field_name(n) && matches!(t.as_str(), "text" | "keyword"))
            })
            .ok_or(store::Error::Invalid("invalid stored index mapping"))?
    };
    let reply = if q.call.name == "GetIndex" {
        mapping.schema()
    } else {
        mapping.merge(q.input.get("IndexSchema"))?;
        let encoded = serde_json::to_string(&mapping).map_err(|_| attach::internal())?;
        tx.execute(
            "INSERT INTO aws_opensearch_indexes(region,domain_seq,name,mappings) VALUES(?,?,?,?)
             ON CONFLICT(region,domain_seq,name) DO UPDATE SET mappings=excluded.mappings",
            params![region, seq, name, encoded],
        )?;
        json!({"Status":if create{"CREATED"}else{"UPDATED"}})
    };
    let result = attach::reply(q, &reply)?;
    mutation::commit(q.call.request, tx)?;
    Ok(result)
}
