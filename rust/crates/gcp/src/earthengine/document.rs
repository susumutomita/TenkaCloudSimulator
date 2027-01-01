//! What a stored asset holds beside its pixels, and the texts about it.
use super::geotiff::Sample;
use crate::{
    PROJECT,
    front::{Result, wrong},
    message::{self, Fields},
    moment, rest, text,
};
use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::{Map, Value as Json, json};

const MOST_BYTES: usize = 64 << 10;
const MOST_PROPERTIES: usize = 100;

/// Reads a message of the API. An empty body is not a message here.
pub fn decode(body: &[u8], name: &str, fields: Fields) -> Result<Map<String, Json>> {
    let body = std::str::from_utf8(body).map_or(body, |text| text.trim().as_bytes());
    if body.is_empty() {
        return Err(wrong(format!(
            "The request body must be one JSON object, the {name}."
        )));
    }
    let why = "the simulator serves a part of the API and does not read this member.";
    Ok(message::decode(body, name, why, fields)?)
}

/// Where the 64 bytes of a caller's text end that a message repeats, and how
/// many of them are a part of a letter.
fn cut(text: &str) -> (&str, usize) {
    let most = text.len().min(64);
    let end = text.floor_char_boundary(most);
    (&text[..end], most - end)
}

pub fn clip(text: &str) -> String {
    let (text, part) = cut(text);
    format!("{text}{}", "\u{fffd}".repeat(part))
}

/// The same in double quotes.
pub fn quote(text: &str) -> String {
    let (head, part) = cut(text);
    let mut out = text::quote(head);
    out.pop();
    for byte in &text.as_bytes()[head.len()..head.len() + part] {
        out.push_str(&format!("\\x{byte:02x}"));
    }
    out.push('"');
    out
}

/// 1 to 100 letters, digits, hyphens and underscores.
pub fn is_name(text: &str) -> bool {
    (1..=100).contains(&text.len())
        && text
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
}

pub fn is_path(path: &str) -> bool {
    path.len() <= 500 && path.split('/').all(is_name)
}

/// The name of an asset, which the root folder has with an empty path.
pub fn asset_name(path: &str) -> String {
    format!("projects/{PROJECT}/assets/{path}")
}

/// A pixel grid without rotation. A pixel (u, v) of it lies at
/// (translate_x + u * scale_x, translate_y + v * scale_y) of the system.
#[derive(Serialize, Deserialize, Clone, PartialEq)]
#[serde(rename_all = "PascalCase")]
pub struct Grid {
    #[serde(rename = "CRS")]
    pub crs: String,
    pub width: usize,
    pub height: usize,
    pub scale_x: f64,
    pub scale_y: f64,
    pub translate_x: f64,
    pub translate_y: f64,
}

impl Grid {
    pub fn cells(&self) -> usize {
        self.width * self.height
    }

    fn describe(&self) -> Json {
        json!({
            "crsCode": self.crs,
            "dimensions": {"width": self.width, "height": self.height},
            "affineTransform": {
                "scaleX": self.scale_x, "shearX": 0, "translateX": self.translate_x,
                "shearY": 0, "scaleY": self.scale_y, "translateY": self.translate_y,
            },
        })
    }
}

impl std::fmt::Display for Grid {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "{} with the transform [{}, 0, {}, 0, {}, {}]",
            self.crs, self.scale_x, self.translate_x, self.scale_y, self.translate_y
        )
    }
}

/// A value that marks missing data. Protobuf JSON writes NaN as a text.
#[derive(Clone)]
pub struct Missing(pub f64);

impl Serialize for Missing {
    fn serialize<S: Serializer>(&self, s: S) -> std::result::Result<S::Ok, S::Error> {
        if self.0.is_nan() {
            s.serialize_str("NaN")
        } else {
            s.serialize_f64(self.0)
        }
    }
}

impl<'de> Deserialize<'de> for Missing {
    fn deserialize<D: Deserializer<'de>>(d: D) -> std::result::Result<Self, D::Error> {
        match Json::deserialize(d)? {
            Json::String(text) if text == "NaN" => Ok(Self(f64::NAN)),
            value => value
                .as_f64()
                .map(Self)
                .ok_or_else(|| serde::de::Error::custom("neither a number nor NaN")),
        }
    }
}

#[derive(Serialize, Deserialize, Clone)]
pub struct StoredBand {
    pub id: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub missing: Vec<Missing>,
}

#[derive(Serialize, Deserialize, Default)]
#[serde(default)]
pub struct Document {
    #[serde(rename = "startTime", skip_serializing_if = "String::is_empty")]
    pub start: String,
    #[serde(rename = "endTime", skip_serializing_if = "String::is_empty")]
    pub end: String,
    /// Texts and numbers.
    #[serde(skip_serializing_if = "Map::is_empty")]
    pub properties: Map<String, Json>,
    /// Of an image, like the members below.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub grid: Option<Grid>,
    #[serde(rename = "type", skip_serializing_if = "String::is_empty")]
    pub kind: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub bands: Vec<StoredBand>,
}

/// A normalized time of an asset and its nanoseconds. It is empty when absent.
fn time(name: &str, text: &mut String) -> Result<Option<i128>> {
    if text.is_empty() {
        return Ok(None);
    }
    let at = moment::parse(text)
        .filter(|at| moment::in_years(*at))
        .ok_or_else(|| wrong(format!("{name} must be an RFC 3339 time.")))?;
    *text = moment::shortest(at);
    Ok(Some(at))
}

impl Document {
    /// The text to store, after the checks and without deleted properties.
    pub fn settle(&mut self) -> Result<String> {
        let start = time("startTime", &mut self.start)?;
        let end = time("endTime", &mut self.end)?;
        // Without a start, every end since the year 1 is after it.
        if let (Some(start), Some(end)) = (start, end)
            && end < start
        {
            return Err(wrong("endTime is before startTime."));
        }
        self.properties.retain(|_, value| !value.is_null());
        let text = rest::go_json(self)?;
        if self.properties.len() > MOST_PROPERTIES || text.len() > MOST_BYTES {
            return Err(wrong(format!(
                "An asset has at most {MOST_PROPERTIES} properties and {MOST_BYTES} bytes of metadata."
            )));
        }
        Ok(text)
    }

    /// The bytes of the pixels, None when this is not a whole image.
    pub fn pixel_bytes(&self) -> Option<usize> {
        let grid = self.grid.as_ref().filter(|grid| grid.cells() > 0)?;
        let size = Sample::named(&self.kind)?.size;
        (!self.bands.is_empty()).then(|| grid.cells() * self.bands.len() * size)
    }

    /// The bands as the API shows them.
    pub fn describe_bands(&self) -> Option<Json> {
        let (sample, grid) = (Sample::named(&self.kind)?, self.grid.as_ref()?);
        let bands = self.bands.iter().map(|band| {
            let mut out = json!({
                "id": band.id, "dataType": sample.pixel.describe(), "grid": grid.describe(),
            });
            if !band.missing.is_empty() {
                out["missingData"] = json!({"values": band.missing});
            }
            out
        });
        Some(bands.collect())
    }
}

/// What is wrong with the JSON of properties. A null deletes one.
pub fn check_properties(raw: &str) -> std::result::Result<(), String> {
    read_properties(raw).map(|_| ())
}

pub fn read_properties(raw: &str) -> std::result::Result<Map<String, Json>, String> {
    let Some(super::value::Value::Map(given)) = super::value::parse(raw) else {
        return Err("properties must be an object without repeated keys.".into());
    };
    let mut out = Map::new();
    for (key, value) in given.iter() {
        use super::value::Value;
        let value = match value {
            Value::Null => Json::Null,
            Value::Text(text) => text.as_ref().into(),
            Value::Number(n) => (*n).into(),
            _ => {
                return Err(format!(
                    "The property {} must be a text or a number.",
                    quote(key)
                ));
            }
        };
        if key.is_empty()
            || key.len() > 100
            || matches!(key.as_str(), "system:time_start" | "system:time_end")
        {
            return Err("A property name has 1 to 100 bytes. The times of an asset are its startTime and endTime.".into());
        }
        out.insert(key.clone(), value);
    }
    Ok(out)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_stored_document_has_the_bytes_of_the_go_version() {
        let mut document = Document {
            start: "2026-01-01T09:00:00.50+09:00".into(),
            properties: read_properties(r#"{"b":1e21,"a":"<é","c":5,"d":null}"#).unwrap(),
            grid: Some(Grid {
                crs: "EPSG:4326".into(),
                width: 2,
                height: 1,
                scale_x: 0.1,
                scale_y: -1e-7,
                translate_x: 5.0,
                translate_y: 0.0,
            }),
            kind: "UINT8".into(),
            bands: vec![StoredBand {
                id: "b1".into(),
                missing: vec![Missing(f64::NAN), Missing(0.0)],
            }],
            ..Default::default()
        };
        let text = document.settle().unwrap();
        assert_eq!(
            text,
            r#"{"startTime":"2026-01-01T00:00:00.5Z","properties":{"a":"\u003cé","b":1e+21,"c":5},"grid":{"CRS":"EPSG:4326","Width":2,"Height":1,"ScaleX":0.1,"ScaleY":-1e-7,"TranslateX":5,"TranslateY":0},"type":"UINT8","bands":[{"id":"b1","missing":["NaN",0]}]}"#
        );
        let again: Document = serde_json::from_str(&text).unwrap();
        assert_eq!(again.pixel_bytes(), Some(2));
        let long = format!("{}é\n", "a".repeat(63));
        assert_eq!(quote(&long), format!("\"{}\\xc3\"", "a".repeat(63)));
        assert_eq!(clip(&long), format!("{}\u{fffd}", "a".repeat(63)));
    }
}
