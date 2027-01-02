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
    serde_json::from_str(&format!("[{values}]")).expect("literal GCP declaration list")
}

// Only fields used in describe.go are needed. Ignore callback expressions
// and derive CRUD expansion from the reviewed discovery method set.
fn collection(literal: &str) -> Value {
    let mut result = json!({"ID":quoted(literal,""),"Bindings":{}});
    for field in [
        "Schema",
        "Parent",
        "Implicit",
        "IDParam",
        "IDField",
        "Permission",
        "Limit",
        "FullName",
        "ShortName",
        "Zonal",
        "Global",
        "Regional",
        "Needs",
        "Relax",
        "Mutable",
        "Unsupported",
    ] {
        let label = format!("{field}:");
        let Some(value) = literal.match_indices(&label).find_map(|(i, _)| {
            literal[..i]
                .ends_with(char::is_whitespace)
                .then(|| literal[i + label.len()..].trim_start())
        }) else {
            continue;
        };
        result[field] = if let Some(rest) = value.strip_prefix("[]string{") {
            strings(rest, "")
        } else {
            serde_json::Deserializer::from_str(value)
                .into_iter::<Value>()
                .next()
                .unwrap()
                .unwrap()
        };
    }
    assert!(
        result["Schema"].is_string() && result["Permission"].is_string(),
        "{literal}"
    );
    result
}

// Network Security uses netopsSecurityCollection instead of composite literals.
fn security_collections(source: &str, block: &str) -> Vec<Value> {
    // Inline the named rule declaration before reading the calls in order.
    let rules = source
        .split_once("rules := ")
        .unwrap()
        .1
        .split_once(")\n")
        .unwrap()
        .0;
    let block = block.replace("rules,", &format!("{rules}),"));
    let mut collections = Vec::new();
    for line in block.split_inclusive("),") {
        let Some((_, call)) = line.split_once("netopsSecurityCollection(") else {
            continue;
        };
        let args = call.split_once(')').unwrap().0;
        let mut parts = args.splitn(5, ',').map(str::trim);
        let id = quoted(parts.next().unwrap(), "");
        let schema = quoted(parts.next().unwrap(), "");
        let param = quoted(parts.next().unwrap(), "");
        parts.next().unwrap();
        let mutable: Value = serde_json::from_str(&format!("[{}]", parts.next().unwrap())).unwrap();
        let mut c = json!({"ID":id,"Schema":schema,"IDParam":param,"Limit":50,"Mutable":mutable,
            "Permission":format!("networksecurity.{id}"),"Zonal":line.contains("zonal("),"Bindings":{}});
        if id == "rules" {
            let assignment = source
                .split_once("rules.Parent, rules.Permission, rules.IDPattern = ")
                .unwrap()
                .1;
            c["Parent"] = json!(quoted(assignment, ""));
            c["Permission"] = json!(quoted(assignment, ", "));
        }
        collections.push(c);
    }
    collections
}

fn collections(source: &str, spec: &str) -> Vec<Value> {
    let block = spec.split_once("Collections: []*Collection{").unwrap().1;
    if block.contains("netopsSecurityCollection(") {
        return security_collections(source, block);
    }
    let (entries, bindings) = block.split_once("Bindings:").unwrap();
    let mut entries = entries.to_owned();
    if entries.contains("strings.Join(gitConnectionProviders") {
        let values = strings(source, "var gitConnectionProviders = []string{");
        let joined = values
            .as_array()
            .unwrap()
            .iter()
            .map(|v| v.as_str().unwrap())
            .collect::<Vec<_>>()
            .join("|");
        entries = entries.replace(
            r#"strings.Join(gitConnectionProviders, "|")"#,
            &format!("{joined:?}"),
        );
    }
    for (name, part) in [("computeProbes", "Values"), ("spokeLinks", "Keys")] {
        let expression = format!(r#"strings.Join(slices.Sorted(maps.{part}({name})), "|")"#);
        if entries.contains(&expression) {
            let data = source
                .split_once(&format!("var {name} = map[string]string{{"))
                .unwrap()
                .1
                .split_once('}')
                .unwrap()
                .0;
            let pairs: BTreeMap<String, String> =
                serde_json::from_str(&format!("{{{}}}", data.trim().trim_end_matches(',')))
                    .unwrap();
            let mut names: Vec<_> = if part == "Keys" {
                pairs.into_keys().collect()
            } else {
                pairs.into_values().collect()
            };
            names.sort();
            entries = entries.replace(&expression, &format!("{:?}", names.join("|")));
        }
    }
    let mut list: Vec<_> = entries.split("{ID: ").skip(1).map(collection).collect();
    if bindings.contains("storageBindings(") {
        return list;
    }
    for line in bindings
        .lines()
        .filter(|s| s.contains("{Method: ") && s.contains("Collection: "))
    {
        let id = quoted(line, "Collection: ");
        let expr = line.split_once("Method: ").unwrap().1;
        let method = if expr.starts_with('"') {
            quoted(expr, "")
        } else {
            let (constant, suffix) = expr.split_once(" + ").unwrap();
            let line = source
                .lines()
                .find(|s| s.trim_start().starts_with(constant) && s.contains(" = "))
                .unwrap();
            quoted(line, " = ") + &quoted(suffix, "")
        };
        let mut kind = line
            .split_once("Kind: ")
            .unwrap()
            .1
            .split(',')
            .next()
            .unwrap()
            .to_ascii_lowercase();
        if kind == "set" {
            kind = method.rsplit('.').next().unwrap().to_owned()
        }
        let c = list.iter_mut().find(|c| c["ID"] == id).unwrap();
        c["Bindings"][kind] = json!(method);
    }
    list
}

fn metadata(declaration: &str, source: &str) -> Value {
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
    let unavailable = if spec.contains("Unavailable:") {
        strings(spec, "Unavailable: []string{")
    } else {
        json!([])
    };
    json!({"title":title,"bounds":notes.join(" "),"unsupported":unsupported,"reads":reads,"views":views,
        "notes":notes,"issues":strings(spec,"Issues: []int{"),"scope":quoted(spec,"Scope: "),
        "unavailable":unavailable,"collections":collections(source,spec)})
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
                apis.insert(key.to_owned(), metadata(api, &source))
                    .is_none(),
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
        let mut api = apis
            .remove(&key)
            .unwrap_or_else(|| panic!("missing GCP declaration {key}"));
        let item = json!({"model":key,"title":api["title"],"methods":model["methods"].as_object().unwrap().len(),"official":model["routes"].as_object().unwrap().len()});
        api["official"] = item["official"].clone();
        for c in api["collections"].as_array_mut().unwrap() {
            if c["Bindings"].as_object().unwrap().is_empty() {
                for id in model["methods"].as_object().unwrap().keys() {
                    let (prefix, verb) = id.rsplit_once('.').unwrap();
                    if prefix.rsplit('.').next().unwrap() == c["ID"]
                        && matches!(verb, "create" | "get" | "list" | "patch" | "delete")
                    {
                        c["Bindings"][verb] = json!(id);
                    }
                }
            }
        }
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
