//! Keep number tokens intact. Parsing JSON via f64 or even a reserialized
//! decimal loses distinctions such as 1, 1.0, 1E0, 1e+00 and -0.
use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Debug;

use anyhow::Result;
use serde_json::value::RawValue;

const AZURE_ENTITY: &str = "/_simulator/docs/azure-data/azure-table.json/paths/~1{table}(PartitionKey='{partitionKey}',RowKey='{rowKey}')/";

// internal/azure/internal/dataplane.Reference appends a two-entry Go map
// here. Canonicalize only this pair, keeping every member and numeric token.
fn order_headers(path: &str, values: &mut [&RawValue]) -> Result<()> {
    if matches!(
        path.strip_prefix(AZURE_ENTITY),
        Some("put/parameters" | "patch/parameters" | "delete/parameters")
    ) && let [_, _, _, first, second] = values
    {
        let a: serde_json::Value = serde_json::from_str(first.get())?;
        let b: serde_json::Value = serde_json::from_str(second.get())?;
        if a["in"] == "header"
            && a["name"] == "x-ms-version"
            && b["in"] == "header"
            && b["name"] == "If-Match"
        {
            std::mem::swap(first, second);
            println!("ignored order of x-ms-version and If-Match at {path}/[3,4]");
        }
    }
    Ok(())
}

#[derive(Default)]
pub struct Diff {
    pub count: usize,
}

impl Diff {
    pub fn check<T: Debug + PartialEq>(&mut self, path: &str, left: T, right: T) {
        if left != right {
            self.report(path, left, right);
        }
    }

    fn report(&mut self, path: &str, left: impl Debug, right: impl Debug) {
        self.count += 1;
        println!("{path}\n  left  = {left:?}\n  right = {right:?}");
    }

    pub fn text(&mut self, path: &str, left: &str, right: &str) {
        if left == right {
            return;
        }
        // Keep line terminators, including a missing final newline.
        let mut a = left.split_inclusive('\n');
        let mut b = right.split_inclusive('\n');
        for line in 1.. {
            let (a, b) = (a.next(), b.next());
            if a != b {
                self.report(&format!("{path} line {line}"), a, b);
                break;
            }
        }
    }

    pub fn json(&mut self, path: &str, left: &[u8], right: &[u8]) -> Result<()> {
        if left != right {
            self.value(
                path,
                serde_json::from_slice(left)?,
                serde_json::from_slice(right)?,
            )?;
        }
        Ok(())
    }

    fn value(&mut self, path: &str, left: &RawValue, right: &RawValue) -> Result<()> {
        let (a, b) = (left.get(), right.get());
        if a == b {
            return Ok(());
        }
        match (a.as_bytes()[0], b.as_bytes()[0]) {
            (b'{', b'{') => {
                let a: BTreeMap<String, &RawValue> = serde_json::from_str(a)?;
                let b: BTreeMap<String, &RawValue> = serde_json::from_str(b)?;
                for key in a.keys().chain(b.keys()).collect::<BTreeSet<_>>() {
                    let part = key.replace('~', "~0").replace('/', "~1");
                    self.member(&format!("{path}/{part}"), a.get(key), b.get(key))?;
                }
            }
            (b'[', b'[') => {
                let mut a: Vec<&RawValue> = serde_json::from_str(a)?;
                let mut b: Vec<&RawValue> = serde_json::from_str(b)?;
                order_headers(path, &mut a)?;
                order_headers(path, &mut b)?;
                for i in 0..a.len().max(b.len()) {
                    self.member(&format!("{path}/{i}"), a.get(i), b.get(i))?;
                }
            }
            (b'"', b'"') => self.check(
                path,
                serde_json::from_str::<String>(a)?,
                serde_json::from_str::<String>(b)?,
            ),
            _ => self.check(path, a, b),
        }
        Ok(())
    }

    fn member(
        &mut self,
        path: &str,
        left: Option<&&RawValue>,
        right: Option<&&RawValue>,
    ) -> Result<()> {
        match (left, right) {
            (Some(a), Some(b)) => self.value(path, a, b)?,
            _ => self.report(path, left.map(|v| v.get()), right.map(|v| v.get())),
        }
        Ok(())
    }
}

#[test]
fn json_values_preserve_lexemes_and_array_positions() -> Result<()> {
    let mut diff = Diff::default();
    diff.json(
        "doc",
        br#"{"a":"\u0061","b":[1,2]}"#,
        br#"{ "b": [1, 2], "a":"a" }"#,
    )?;
    assert_eq!(diff.count, 0);
    diff.json(
        "doc",
        br#"{"x":[1,1E0,-0,2,3],"missing":null}"#,
        br#"{"x":[1.0,1e+00,0,3,2]}"#,
    )?;
    assert_eq!(diff.count, 6);
    Ok(())
}

#[test]
fn only_the_volatile_header_order_is_ignored() -> Result<()> {
    let path = format!("{AZURE_ENTITY}patch/parameters");
    let a = br#"[1,2,3,{"in":"header","name":"x-ms-version","value":1},{"in":"header","name":"If-Match"}]"#;
    let b = br#"[1,2,3,{"in":"header","name":"If-Match"},{"in":"header","name":"x-ms-version","value":1}]"#;
    let mut diff = Diff::default();
    diff.json(&path, a, b)?;
    assert_eq!(diff.count, 0);
    diff.json(&path, a, br#"[1,2,3,{"in":"header","name":"If-Match"},{"in":"header","name":"x-ms-version","value":1.0}]"#)?;
    assert_eq!(diff.count, 1);
    diff.json("other", a, b)?;
    assert!(diff.count > 1);
    Ok(())
}
