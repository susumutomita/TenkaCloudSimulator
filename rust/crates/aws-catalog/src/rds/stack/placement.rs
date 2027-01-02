use super::*;
use serde_json::value::RawValue;
use std::collections::BTreeMap;

#[derive(Default, Clone, Debug, PartialEq, Eq, serde::Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Placement {
    #[serde(rename = "StackID")]
    pub stack_id: String,
    #[serde(rename = "SubnetID")]
    pub subnet_id: String,
    pub address: String,
    pub endpoint: String,
    pub port: i64,
}

fn mismatch(field: &str, value: &Raw, want: &str) -> anyhow::Error {
    let kind = match value {
        Raw::Array(_) => "array",
        Raw::Object(_) => "object",
        Raw::Number(_) => "number",
        Raw::Bool(_) => "bool",
        _ => "string",
    };
    anyhow!(
        "json: cannot unmarshal {kind} into Go struct field StackDBPlacement.{field} of type {want}"
    )
}

impl Placement {
    pub(super) fn raw(&self) -> Result<Raw> {
        Ok(Raw::Object(crate::raw::json_object(&serde_json::to_vec(
            self,
        )?)?))
    }

    // json.Marshal writes fields of the initial Go struct in declaration
    // order. Subsequent updates use a map read from SQLite, hence sorted keys.
    pub(super) fn initial(&self, document: &str) -> Result<String> {
        let ordered = serde_json::to_string(self)?;
        let mut fields: BTreeMap<String, &RawValue> = serde_json::from_str(document)?;
        fields.insert(MEMBER.into(), serde_json::from_str(&ordered)?);
        let out = object(fields)?;
        ensure!(
            out.len() == document.len(),
            "RDS placement metadata size changed"
        );
        Ok(out)
    }

    pub(super) fn read(value: Option<&Raw>) -> Result<Self> {
        let mut result = Self::default();
        let Some(value) = value else {
            return Ok(result);
        };
        let Raw::Object(map) = value else {
            if *value == Raw::Null {
                return Ok(result);
            }
            let kind = match value {
                Raw::Bool(_) => "bool",
                Raw::Array(_) => "array",
                Raw::Number(_) => "number",
                _ => "string",
            };
            bail!("json: cannot unmarshal {kind} into Go value of type catalog.StackDBPlacement");
        };
        for (key, value) in map {
            if *value == Raw::Null {
                continue;
            }
            let (field, out) = match key.to_ascii_lowercase().as_str() {
                "stackid" => ("StackID", &mut result.stack_id),
                "subnetid" => ("SubnetID", &mut result.subnet_id),
                "address" => ("Address", &mut result.address),
                "endpoint" => ("Endpoint", &mut result.endpoint),
                "port" => {
                    let Raw::Number(n) = value else {
                        return Err(mismatch("Port", value, "int"));
                    };
                    result.port=n.parse().map_err(|_|anyhow!("json: cannot unmarshal number {n} into Go struct field StackDBPlacement.Port of type int"))?;
                    continue;
                }
                _ => continue,
            };
            let Raw::String(text) = value else {
                return Err(mismatch(field, value, "string"));
            };
            out.clone_from(text);
        }
        Ok(result)
    }
}

// Compact nested JSON without reordering its fields, changing number tokens,
// or removing any whitespace inside strings. Mirror encoding/json HTML escaping.
fn object(fields: BTreeMap<String, &RawValue>) -> Result<String> {
    let mut result = String::new();
    let (mut quoted, mut escaped) = (false, false);
    for ch in serde_json::to_string(&fields)?.chars() {
        if escaped {
            escaped = false;
            result.push(ch);
            continue;
        }
        match ch {
            '"' => quoted = !quoted,
            '\\' if quoted => escaped = true,
            ' ' | '\t' | '\r' | '\n' if !quoted => continue,
            '<' | '>' | '&' | '\u{2028}' | '\u{2029}' => {
                result.push_str(&format!("\\u{:04x}", ch as u32));
                continue;
            }
            _ => {}
        }
        result.push(ch);
    }
    Ok(result)
}

/// Strip private placement information from a Config recording.
pub fn without_stack_member(document: &str) -> Result<String> {
    if !document.contains(r#""SimulatorStack""#) {
        return Ok(document.into());
    }
    let mut fields: BTreeMap<String, &RawValue> = serde_json::from_str(document)?;
    fields.remove(MEMBER);
    object(fields)
}
