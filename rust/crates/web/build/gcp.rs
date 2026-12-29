//! Bind the reviewed API declarations to their pinned discovery subsets.
//! engine.go rejects discrepancies between bound and embedded methods in
//! both directions, so model.methods already gives the exact method set.
use serde_json::{Value, json};
use std::{
    collections::{BTreeMap, BTreeSet},
    env, fs,
    path::Path,
};

const CATALOG: &str = "../../../internal/gcp/catalog";

fn quoted(line: &str, field: &str) -> String {
    let value = line
        .split_once(field)
        .unwrap_or_else(|| panic!("missing {field} in {line}"))
        .1;
    serde_json::Deserializer::from_str(value)
        .into_iter::<String>()
        .next()
        .unwrap()
        .unwrap()
}

fn strings(line: &str, field: &str) -> Value {
    let values = line.split_once(field).unwrap().1.split_once('}').unwrap().0;
    serde_json::from_str(&format!("[{values}]")).unwrap()
}

// Extract only the declaration fields which affect openapi.go. No Go
// expressions are evaluated. Reject changes to the literal layout.
fn metadata(declaration: &str) -> Value {
    let title = quoted(declaration, "Title: ");
    let (spec, bounds) = declaration
        .split_once("Bounds: []string{")
        .expect("GCP bounds");
    let mut notes = Vec::new();
    for line in bounds.trim_start().lines().map(str::trim) {
        if line == "}," {
            break;
        }
        let note: String =
            serde_json::from_str(line.strip_suffix(',').unwrap()).expect("GCP bound");
        notes.push(note);
    }
    assert!(!notes.is_empty());
    let mut unsupported = json!({});
    let mut full = BTreeSet::new();
    for collection in spec.split("{ID: ").skip(1) {
        if collection.contains("Unsupported:") {
            let schema = quoted(collection, "Schema: ");
            unsupported[schema] = strings(collection, "Unsupported: []string{");
        }
        if collection.contains("FullViewFields:") {
            let id = quoted(collection, "");
            full.insert(id);
        }
    }
    let mut reads = json!({});
    let mut views = json!({});
    for line in spec.lines().filter(|line| line.contains("{Method: ")) {
        if line.contains("Read: ") {
            reads[quoted(line, "Method: ")] = json!(true);
        }
        if !full.is_empty()
            && line.contains("Collection: ")
            && full.contains(&quoted(line, "Collection: "))
        {
            views[quoted(line, "Method: ")] = json!(true);
        }
    }
    json!({"title":title,"bounds":notes.join(" "),"unsupported":unsupported,"reads":reads,"views":views})
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "build-time metadata for embedded GCP discovery documents"
)]
pub fn generate() {
    println!("cargo::rerun-if-changed={CATALOG}");
    let root = Path::new(CATALOG);
    let out = std::path::PathBuf::from(env::var_os("OUT_DIR").unwrap());
    let out = out.join("gcp");
    fs::create_dir_all(&out).unwrap();
    let mut apis = BTreeMap::new();
    for file in fs::read_dir(root).unwrap() {
        let path = file.unwrap().path();
        if path.extension().is_none_or(|x| x != "go")
            || path.to_string_lossy().ends_with("_test.go")
        {
            continue;
        }
        let source = fs::read_to_string(path).unwrap();
        for api in source
            .split("Key: \"")
            .skip(1)
            .filter(|s| s.lines().next().unwrap().contains("Title: "))
        {
            let key = api.split_once('"').unwrap().0;
            assert!(
                apis.insert(key.to_owned(), metadata(api)).is_none(),
                "duplicate GCP API {key}"
            );
        }
    }

    let mut index = BTreeMap::new();
    let mut files = BTreeSet::from(["index.json".to_owned()]);
    for entry in fs::read_dir(root.join("models")).unwrap() {
        let path = entry.unwrap().path();
        if path.extension().is_none_or(|x| x != "json") {
            continue;
        }
        let mut model: Value = serde_json::from_slice(&fs::read(path).unwrap()).unwrap();
        let name = model["name"].as_str().unwrap().to_owned();
        let key = format!("{name}.{}", model["version"].as_str().unwrap());
        let api = apis
            .remove(&key)
            .unwrap_or_else(|| panic!("missing GCP declaration {key}"));
        let item = json!({"model":key,"title":api["title"],"methods":model["methods"].as_object().unwrap().len(),"official":model["routes"].as_object().unwrap().len()});
        assert!(index.insert(name, item).is_none());
        model.as_object_mut().unwrap().remove("routes");
        model["api"] = api;
        let file = format!("{key}.json");
        fs::write(out.join(&file), model.to_string()).unwrap();
        files.insert(file);
    }
    assert!(apis.is_empty() && !index.is_empty(), "unmatched GCP models");
    fs::write(
        out.join("index.json"),
        json!(index.into_values().collect::<Vec<_>>()).to_string(),
    )
    .unwrap();
    let files: Vec<_> = files.into_iter().collect();
    let mut code = format!(
        "pub(crate) const FILES: &[&str]=&{files:?};\nfn model(file:&str)->Option<&'static str>{{ match file {{\n"
    );
    for file in files {
        code.push_str(&format!(
            "{file:?}=>Some(include_str!(concat!(env!(\"OUT_DIR\"),\"/gcp/{file}\"))),\n"
        ));
    }
    code.push_str("_=>None,}}");
    fs::write(out.join("gcp_models.rs"), code).unwrap();
}
