use super::*;
use base64::engine::general_purpose::STANDARD;
use serde::{
    Deserialize, Serialize,
    de::{MapAccess, Visitor},
};
use serde_json::{Number, value::RawValue};
use std::fmt;
use time::{OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};

#[derive(Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub(super) struct Property {
    pub(super) t: String,
    pub(super) v: String,
}
pub(super) type Props = BTreeMap<String, Property>;
pub(super) struct Entity {
    pub partition: String,
    pub row: String,
    pub tick: i64,
    pub props: Props,
}

// Read decimal tokens before serde_json can round them through its default
// float parser. Keep integer tokens on the Int32 inference path.
fn scalar(raw: &RawValue) -> Option<Value> {
    let text = raw.get();
    match text.as_bytes()[0] {
        b'[' | b'{' => None,
        b'-' | b'0'..=b'9' if text.contains(['.', 'e', 'E']) => {
            Number::from_f64(text.parse().ok()?).map(Value::Number)
        }
        _ => serde_json::from_str(text).ok(),
    }
}

struct Properties;
impl<'de> Visitor<'de> for Properties {
    type Value = BTreeMap<String, Value>;
    fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("flat Table properties")
    }
    fn visit_map<M: MapAccess<'de>>(self, mut m: M) -> std::result::Result<Self::Value, M::Error> {
        let mut result = BTreeMap::new();
        while let Some((name, raw)) = m.next_entry::<String, &RawValue>()? {
            let v = scalar(raw).ok_or_else(|| serde::de::Error::custom("invalid scalar"))?;
            if result.len() > 515 {
                return Err(serde::de::Error::custom("count"));
            }
            if result.insert(name, v).is_some() {
                return Err(serde::de::Error::custom("duplicate"));
            }
        }
        Ok(result)
    }
}
const BODY: Error = input("The body must be one JSON object with simple values.");
pub(super) fn object(body: &[u8]) -> Result<BTreeMap<String, Value>> {
    use serde::Deserializer;
    let mut d = serde_json::Deserializer::from_slice(body);
    let props = (&mut d).deserialize_map(Properties).map_err(|e| {
        match e.to_string().split_whitespace().next() {
            Some("duplicate") => refuse(400, "DuplicatePropertiesSpecified"),
            Some("count") => refuse(400, "TooManyProperties"),
            _ => BODY,
        }
    })?;
    d.end().map_err(|_| BODY)?;
    Ok(props)
}
pub(super) fn check_keys(partition: &str, row: &str) -> Result<()> {
    check_key(partition)?;
    check_key(row)
}
fn check_key(s: &str) -> Result<()> {
    match key(s) {
        Ok(()) => Ok(()),
        Err(BadKey::Long) => Err(refuse(400, "PropertyValueTooLarge")),
        Err(BadKey::Character) => Err(because(
            400,
            "OutOfRangeInput",
            "A key holds a character that is not allowed.",
        )),
    }
}
pub(super) fn valid_name(name: &str) -> Result<()> {
    static NAME: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^[\p{L}\p{Nl}_][\p{L}\p{Nl}\p{Nd}\p{Mn}\p{Mc}\p{Pc}\p{Cf}]*$").unwrap()
    });
    if name.encode_utf16().count() > 255 {
        return Err(refuse(400, "PropertyNameTooLong"));
    }
    if !NAME.is_match(name) {
        return Err(refuse(400, "PropertyNameInvalid"));
    }
    Ok(())
}
fn instant(d: OffsetDateTime) -> String {
    let d = d.to_offset(UtcOffset::UTC);
    format!(
        "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}.{:07}Z",
        d.year(),
        u8::from(d.month()),
        d.day(),
        d.hour(),
        d.minute(),
        d.second(),
        d.nanosecond() / 100
    )
}
fn trim_time(s: &str) -> String {
    format!(
        "{}Z",
        s.trim_end_matches('Z')
            .trim_end_matches('0')
            .trim_end_matches('.')
    )
}
impl Property {
    pub(super) fn parse(value: &Value, annotation: &str) -> Result<Self> {
        let natural = match value {
            Value::Bool(_) => "Edm.Boolean",
            Value::String(_) => "Edm.String",
            Value::Number(n) if n.is_f64() => "Edm.Double",
            Value::Number(_) => "Edm.Int32",
            _ => return Err(INVALID),
        };
        let kind = if annotation.is_empty() {
            natural
        } else {
            annotation
        };
        if kind != natural
            && !(natural == "Edm.Int32" && kind == "Edm.Double")
            && !(natural == "Edm.String" && !matches!(kind, "Edm.Boolean" | "Edm.Int32"))
        {
            return Err(INVALID);
        }
        let mut v = value
            .as_str()
            .map(str::to_owned)
            .unwrap_or_else(|| value.to_string());
        let large = refuse(400, "PropertyValueTooLarge");
        match kind {
            "Edm.Boolean" => {}
            "Edm.String" => {
                if v.encode_utf16().count() > 32768 {
                    return Err(large);
                }
            }
            "Edm.Int32" => {
                v = v.parse::<i32>().map_err(|_| INVALID)?.to_string();
            }
            "Edm.Int64" => {
                if v.starts_with('+') {
                    return Err(INVALID);
                }
                v = v.parse::<i64>().map_err(|_| INVALID)?.to_string();
            }
            "Edm.Binary" => {
                if v.len() > 87384 {
                    return Err(large);
                }
                let bytes = STANDARD.decode(&v).map_err(|_| INVALID)?;
                if bytes.len() > 65536 {
                    return Err(large);
                }
                v = STANDARD.encode(bytes);
            }
            "Edm.Guid" => {
                static GUID: LazyLock<Regex> = LazyLock::new(|| {
                    Regex::new("^[a-fA-F0-9]{8}(-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}$").unwrap()
                });
                if !GUID.is_match(&v) {
                    return Err(INVALID);
                }
                v.make_ascii_lowercase();
            }
            "Edm.DateTime" => {
                if v.len() == 10 {
                    v.push_str("T00:00:00Z");
                } else if matches!(v.as_bytes().get(16), Some(b'Z' | b'+' | b'-'))
                    && v.is_char_boundary(16)
                {
                    v.insert_str(16, ":00");
                } else if v.len() >= 19 && !v.get(19..).ok_or(INVALID)?.contains(['Z', '+', '-']) {
                    v.push('Z');
                }
                let d = OffsetDateTime::parse(&v, &Rfc3339)
                    .map_err(|_| INVALID)?
                    .to_offset(UtcOffset::UTC);
                if d.year() < 1601 {
                    return Err(refuse(400, "OutOfRangeInput"));
                }
                v = instant(d);
            }
            "Edm.Double" => {
                if !matches!(v.as_str(), "NaN" | "Infinity" | "-Infinity") {
                    // Annotated doubles may arrive as strings. Validate their
                    // JSON syntax independently of the binary64 conversion.
                    if value.is_string() {
                        serde_json::from_str::<&RawValue>(&v).map_err(|_| INVALID)?;
                    }
                    let n = v.parse::<f64>().map_err(|_| INVALID)?;
                    if !n.is_finite() {
                        return Err(INVALID);
                    }
                    v = if n == 0.0 {
                        "0.0".into()
                    } else if !(1e-6..1e21).contains(&n.abs()) {
                        let s = format!("{n:e}");
                        let (a, b) = s.split_once('e').ok_or(INVALID)?;
                        format!(
                            "{a}{}e{:+03}",
                            if a.contains('.') { "" } else { ".0" },
                            b.parse::<i32>().map_err(|_| INVALID)?
                        )
                    } else {
                        let s = n.to_string();
                        if s.contains('.') { s } else { s + ".0" }
                    };
                }
            }
            _ => return Err(INVALID),
        }
        Ok(Self { t: kind.into(), v })
    }
    fn wire(&self) -> Result<(Value, bool)> {
        Ok(match self.t.as_str() {
            "Edm.Boolean" | "Edm.Int32" => {
                (serde_json::from_str(&self.v).map_err(|_| INTERNAL)?, false)
            }
            "Edm.Double" if !matches!(self.v.as_str(), "NaN" | "Infinity" | "-Infinity") => {
                let n = self.v.parse::<f64>().map_err(|_| INTERNAL)?;
                (Value::Number(Number::from_f64(n).ok_or(INTERNAL)?), false)
            }
            "Edm.DateTime" => (json!(trim_time(&self.v)), true),
            "Edm.String" => (json!(self.v), false),
            "Edm.Guid" | "Edm.Binary" | "Edm.Int64" | "Edm.Double" => (json!(self.v), true),
            _ => return Err(INTERNAL),
        })
    }
    fn size(&self) -> usize {
        match self.t.as_str() {
            "Edm.String" => 2 * self.v.encode_utf16().count(),
            "Edm.Boolean" => 1,
            "Edm.Int32" => 4,
            "Edm.Binary" => self.v.len() / 4 * 3,
            "Edm.Guid" => 16,
            _ => 8,
        }
    }
}
impl Entity {
    pub fn parse(body: &[u8], keys: Option<(&str, &str)>) -> Result<Self> {
        let given = object(body)?;
        let mut props = Props::new();
        for (k, v) in &given {
            if k.ends_with("@odata.type") {
                if !v.is_string() {
                    return Err(BODY);
                }
                continue;
            }
            if k.starts_with("odata.") || k == "Timestamp" || v.is_null() {
                continue;
            }
            valid_name(k)?;
            let kind = given
                .get(&format!("{k}@odata.type"))
                .and_then(Value::as_str)
                .unwrap_or("");
            props.insert(k.clone(), Property::parse(v, kind)?);
        }
        let mut take = |k: &str, address: Option<&str>| -> Result<String> {
            let s = match props.remove(k) {
                Some(p) if p.t == "Edm.String" && address.is_none_or(|a| a == p.v) => p.v,
                Some(_) => {
                    return Err(input(
                        "The keys must be texts, and the same in the address and in the body.",
                    ));
                }
                None => address
                    .ok_or(refuse(400, "PropertiesNeedValue"))?
                    .to_owned(),
            };
            check_key(&s)?;
            Ok(s)
        };
        Ok(Self {
            partition: take("PartitionKey", keys.map(|p| p.0))?,
            row: take("RowKey", keys.map(|p| p.1))?,
            tick: 0,
            props,
        })
    }
    pub fn read(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        let raw = row.get::<_, String>(3)?;
        let props = serde_json::from_str(&raw).map_err(|e| {
            rusqlite::Error::FromSqlConversionFailure(3, rusqlite::types::Type::Text, Box::new(e))
        })?;
        Ok(Self {
            partition: row.get(0)?,
            row: row.get(1)?,
            tick: row.get(2)?,
            props,
        })
    }
    pub fn time(&self) -> Result<String> {
        Ok(trim_time(&instant(
            OffsetDateTime::from_unix_timestamp_nanos(i128::from(self.tick) * 100)
                .map_err(|_| INTERNAL)?,
        )))
    }
    pub fn tag(&self) -> Result<String> {
        Ok(format!(
            "W/\"datetime'{}'\"",
            self.time()?.replace(':', "%3A")
        ))
    }
    pub fn save(&mut self, tx: &Transaction<'_>, host: &dyn Host, id: i64) -> Result<()> {
        if self.props.len() > 252 {
            return Err(refuse(400, "TooManyProperties"));
        }
        let units = |s: &str| 2 * s.encode_utf16().count();
        if units(&self.partition)
            + units(&self.row)
            + self
                .props
                .iter()
                .map(|(k, v)| units(k) + v.size())
                .sum::<usize>()
            > 1 << 20
        {
            return Err(refuse(400, "EntityTooLarge"));
        }
        let raw = encoded(&self.props)?;
        let size = self.partition.len() + self.row.len() + raw.len();
        let now = i64::try_from(host.unix_nanos() / 100).map_err(|_| INTERNAL)?;
        self.tick=tx.query_row("UPDATE azure_table_scope SET tick=max(tick+1,?) WHERE singleton=1 AND tick<9223372036854775807 RETURNING tick",[now],|r|r.get(0))?;
        one(tx.execute("INSERT INTO azure_table_entities VALUES(?,?,?,?,?,?) ON CONFLICT(table_id,partition_key,row_key) DO UPDATE SET tick=excluded.tick,size=excluded.size,properties=excluded.properties",params![id,self.partition,self.row,self.tick,size as i64,raw])?)?;
        if tx.query_row(
            "SELECT count(*)>10000 OR sum(size)>67108864 FROM azure_table_entities",
            [],
            |r| r.get::<_, bool>(0),
        )? {
            return Err(QUOTA);
        }
        Ok(())
    }
    pub fn describe(&self, fields: &[&str], metadata: bool) -> Result<Value> {
        let mut doc = json!({});
        let names = if fields.is_empty() {
            ["PartitionKey", "RowKey", "Timestamp"]
                .into_iter()
                .chain(self.props.keys().map(String::as_str))
                .collect::<Vec<_>>()
        } else {
            fields.to_vec()
        };
        for name in names {
            doc[name] = match name {
                "PartitionKey" => json!(self.partition),
                "RowKey" => json!(self.row),
                "Timestamp" => json!(self.time()?),
                _ => {
                    if let Some(p) = self.props.get(name) {
                        let (v, typed) = p.wire()?;
                        if typed && metadata {
                            doc[format!("{name}@odata.type")] = json!(p.t);
                        }
                        v
                    } else {
                        Value::Null
                    }
                }
            };
        }
        Ok(doc)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn doubles_keep_their_bits_in_storage_and_on_the_wire() {
        let entity = Entity::parse(
            br#"{"PartitionKey":"p","RowKey":"r","Reading":0.24324324324324326,
                 "Quoted":"2.4324324324324326e-1","Quoted@odata.type":"Edm.Double",
                 "Count":9,"Whole":9.0}"#,
            None,
        )
        .unwrap();
        let expected = 9.0_f64 / 37.0;
        for name in ["Reading", "Quoted"] {
            let property = &entity.props[name];
            assert_eq!(property.v, "0.24324324324324326");
            let (wire, typed) = property.wire().unwrap();
            assert!(!typed);
            assert_eq!(wire.as_f64().unwrap().to_bits(), expected.to_bits());
        }
        assert_eq!(entity.props["Count"].t, "Edm.Int32");
        assert_eq!(entity.props["Whole"].t, "Edm.Double");
    }
}
