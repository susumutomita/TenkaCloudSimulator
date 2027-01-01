//! What the Azure Key Vault and App Configuration data planes share: their
//! resource in the catalog, request bodies, and JSON in both directions.
use rusqlite::{Transaction, params};
use std::io::{self, Read};
use tenka_sim_rules::{
    azure::{SUBSCRIPTION, dataplane::Authorized},
    policy::lower,
};
#[cfg(feature = "dataplane")]
use {
    serde_json::Value,
    tenka_sim_rules::azure::dataplane::Network,
    tenka_sim_wire::{google_azure_json::Protocol, local::local_unicode},
};

/// The fields that an operation takes, for `object`.
#[cfg(feature = "dataplane")]
pub use tenka_sim_wire::google_azure_json::Shape;

/// The key and the document of the catalog resource that has the name. The type
/// must have one name space for all resource groups. Ask in the transaction of
/// the request, so that nobody deletes the resource before the write.
pub fn named(
    tx: &Transaction<'_>,
    resource_type: &str,
    name: &str,
) -> rusqlite::Result<Option<(String, String)>> {
    // The end of a longer key is no name.
    if name.contains('/') {
        return Ok(None);
    }
    let end = format!("/{}", lower(name));
    let mut stmt = tx.prepare(
        "SELECT key,document FROM azure_arm_resources
         WHERE subscription=?1 AND type=?2 AND substr(key,-length(?3))=?3 LIMIT 2",
    )?;
    let mut rows = stmt.query(params![SUBSCRIPTION, lower(resource_type), end])?;
    let Some(row) = rows.next()? else {
        return Ok(None);
    };
    let found = (row.get(0)?, row.get(1)?);
    Ok(rows.next()?.is_none().then_some(found))
}

/// Whether the settings of a resource shut out every caller. All of them come
/// over the public endpoint. Other network settings, such as networkRuleSet,
/// are left to the service.
#[cfg(feature = "dataplane")]
pub fn network(access: &Authorized, document: &Value) -> Network {
    let text = |at| {
        document
            .pointer(at)
            .and_then(Value::as_str)
            .unwrap_or_default()
    };
    access.network(
        text("/properties/publicNetworkAccess"),
        text("/properties/networkAcls/defaultAction"),
    )
}

/// The only thing that a caller learns about a body that is not read.
#[cfg(feature = "dataplane")]
pub const BAD_OBJECT: &str = "the body must be one JSON object without unknown or repeated members";

/// Read exactly one JSON object with the fields. A name has no letter case, so
/// two spellings of one name are a repetition; only directly below the member
/// tags the letter case counts. The answer has the names as the fields spell
/// them, and null for a member that was null. The error holds no data.
#[cfg(feature = "dataplane")]
pub fn object(data: &[u8], fields: &[(&str, Shape<'_>)]) -> Result<Value, &'static str> {
    let data = local_unicode(data).ok_or(BAD_OBJECT)?;
    Protocol::Azure
        .object(&data, "body", fields)
        .map_err(|_| BAD_OBJECT)
}

/// JSON as it is stored and sent: sorted members, and no character that HTML
/// gives a meaning.
#[cfg(feature = "dataplane")]
pub fn encode(value: &Value) -> String {
    value
        .to_string()
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029")
}

/// Complete the object azureData of the capabilities, which every data plane
/// of the owner writes its own entry of.
#[cfg(feature = "dataplane")]
pub fn about(data: &mut Value) {
    data["reference"] = "/_simulator/docs/azure-data.html".into();
    data["authorization"] = "Local configured Azure owner only (--cloud-storage-owner); no key, signature, SAS, Entra token or role is checked".into();
}

#[derive(Debug)]
pub enum BodyError {
    TooLarge,
    Read(io::Error),
}

/// Check the declared length before the first read and stop at the first
/// excess byte even when Content-Length was absent or inaccurate.
pub fn read_body(
    access: &Authorized,
    declared: Option<u64>,
    input: impl Read,
    limit: usize,
) -> Result<Vec<u8>, BodyError> {
    access
        .body(declared, &[], limit)
        .map_err(|_| BodyError::TooLarge)?;
    let mut data = Vec::new();
    input
        .take((limit as u64).saturating_add(1))
        .read_to_end(&mut data)
        .map_err(BodyError::Read)?;
    access
        .body(declared, &data, limit)
        .map_err(|_| BodyError::TooLarge)?;
    Ok(data)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn stops_reading_at_bound() {
        let auth = tenka_sim_rules::azure::dataplane::authorize("owner", Some("owner")).unwrap();
        let mut input = &b"abcdef"[..];
        assert!(matches!(
            read_body(&auth, Some(6), &mut input, 2),
            Err(BodyError::TooLarge)
        ));
        assert_eq!(input, b"abcdef");
        assert!(matches!(
            read_body(&auth, None, &mut input, 2),
            Err(BodyError::TooLarge)
        ));
        assert_eq!(input, b"def");
        assert_eq!(read_body(&auth, None, input, 3).unwrap(), b"def");
    }

    #[test]
    fn finds_a_resource_by_its_whole_name_only() {
        let mut db = rusqlite::Connection::open_in_memory().unwrap();
        db.execute_batch("CREATE TABLE azure_arm_resources(subscription,type,key,document)")
            .unwrap();
        for (kind, key) in [
            ("a/b", "/rg/one"),
            ("a/b", "/rg/two"),
            ("a/b", "/other/two"),
            ("a/c", "/rg/three"),
        ] {
            db.execute(
                "INSERT INTO azure_arm_resources VALUES(?,?,?,'{}')",
                [SUBSCRIPTION, kind, key],
            )
            .unwrap();
        }
        let tx = db.transaction().unwrap();
        let find = |name| named(&tx, "A/B", name).unwrap().map(|(key, _)| key);
        assert_eq!(find("ONE").as_deref(), Some("/rg/one"));
        for name in ["", "ne", "rg/one", "two", "three"] {
            assert_eq!(find(name), None, "{name}");
        }
    }

    #[cfg(feature = "dataplane")]
    #[test]
    fn reads_one_object_strictly() {
        use serde_json::json;
        const FIELDS: &[(&str, Shape<'_>)] = &[
            ("value", Shape::Text),
            ("tags", Shape::Map(&Shape::Text)),
            ("more", Shape::Any),
        ];
        let read = |text: &str| object(text.as_bytes(), FIELDS);
        assert_eq!(
            read(r#" {"VALUE":"\ud800","tags":{"a":"1","A":null},"more":[{"x":1}]} "#),
            Ok(json!({"value":"\u{fffd}","tags":{"a":"1","A":null},"more":[{"x":1}]}))
        );
        for text in [
            "",
            "[]",
            "null",
            "{} {}",
            r#"{"value":1}"#,
            r#"{"value":"a","Value":"b"}"#,
            r#"{"tags":{"a":"1","a":"2"}}"#,
            r#"{"more":{"a":{"b":1,"B":2}}}"#,
            r#"{"other":1}"#,
        ] {
            assert_eq!(read(text), Err(BAD_OBJECT), "{text}");
        }
        assert_eq!(
            encode(&json!({"b":"<&>","a":"\u{2028}"})),
            "{\"a\":\"\\u2028\",\"b\":\"\\u003c\\u0026\\u003e\"}"
        );
    }
}
