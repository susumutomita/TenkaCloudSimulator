//! Extract immutable IAM pins from the Go declaration. Only string literals,
//! named string constants, concatenation and integer versions are accepted.
//! A change to the declaration shape must fail the build, never omit a pin.
#[path = "build/capabilities.rs"]
mod capabilities;
use std::{collections::BTreeMap, env, fs, path::PathBuf};

fn literal(expr: &str) -> String {
    if let Some(raw) = expr.strip_prefix('`').and_then(|s| s.strip_suffix('`')) {
        return raw.to_owned();
    }
    serde_json::from_str(expr).expect("expected a quoted IAM constant")
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "build-time IAM policy export"
)]
fn main() {
    const SOURCE: &str = "../../../internal/aws/iam_builtin.go";
    println!("cargo::rerun-if-changed={SOURCE}");
    let source = fs::read_to_string(SOURCE).expect("read iam_builtin.go");
    let constants: BTreeMap<_, _> = source
        .lines()
        .filter_map(|line| line.strip_prefix("const "))
        .map(|decl| {
            let (name, value) = decl.split_once(" = ").expect("IAM constant declaration");
            (name, literal(value.split(" // ").next().unwrap()))
        })
        .collect();
    let (_, array) = source
        .split_once("var iamBuiltinPolicies = [...]iamBuiltinPolicy{")
        .expect("IAM policy pins");
    let (rows, _) = array.split_once("\n}").expect("end of IAM policy pins");
    let mut generated = String::from("&[\n");
    for line in rows.lines().map(str::trim).filter(|s| !s.is_empty()) {
        let fields = line
            .strip_prefix('{')
            .and_then(|s| s.strip_suffix("},"))
            .expect("IAM policy pin");
        let mut pin = BTreeMap::new();
        for pair in fields.split(", ") {
            let (field, expr) = pair.split_once(": ").expect("IAM pin field");
            assert!(pin.insert(field, expr).is_none(), "duplicate IAM pin field");
        }
        let string = |field: &str| -> String {
            pin[field]
                .split(" + ")
                .map(|part| {
                    if part.starts_with('"') {
                        literal(part)
                    } else {
                        constants[part].clone()
                    }
                })
                .collect()
        };
        assert_eq!(pin.len(), 10, "unexpected IAM pin layout");
        let version: i64 = pin["version"].parse().expect("IAM version number");
        assert!((1..i64::MAX).contains(&version));
        assert_eq!(string("key"), format!("/aws/{}", string("name")));
        assert_eq!(
            string("arn"),
            format!(
                "arn:aws:iam::aws:policy{}{}",
                string("path"),
                string("name")
            )
        );
        let _: serde_json::Value = serde_json::from_str(&string("document")).expect("IAM document");
        generated.push_str(&format!("Pin {{ version: {version},"));
        for name in [
            "key",
            "id",
            "path",
            "description",
            "created",
            "updated",
            "document",
        ] {
            generated.push_str(&format!("{name}: {:?},", string(name)));
        }
        generated.push_str("},\n");
    }
    assert!(generated.contains("Pin {"), "empty IAM policy pin list");
    generated.push(']');
    let out = PathBuf::from(env::var_os("OUT_DIR").unwrap());
    capabilities::export(&out);
    fs::write(out.join("iam_pins.rs"), generated).unwrap();
}
