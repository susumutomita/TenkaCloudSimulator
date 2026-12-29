//! Bind the ARM model JSON to the Go provider declarations. Only the catalog
//! index needs counts; documents are rendered on demand from the embedded model.
use serde_json::Value;
use std::{collections::BTreeMap, env, fs, path::Path};

fn declarations(source: &str, providers: &mut BTreeMap<String, (String, Vec<String>)>) {
    for block in source.split("= &Provider{").skip(1) {
        let (fields, rest) = block.split_once("Bounds: []string{").expect("ARM bounds");
        let field = |name: &str| -> String {
            let (_, tail) = fields.split_once(name).expect("ARM provider field");
            serde_json::Deserializer::from_str(tail)
                .into_iter::<String>()
                .next()
                .unwrap()
                .unwrap()
        };
        let name = if fields.contains("Model: ") {
            field("Model: ")
        } else {
            field("Namespace: ")
        };
        let title = field("Title: ");
        let bounds = rest
            .split_once("\n\t},")
            .expect("closed bounds")
            .0
            .lines()
            .filter(|line| !line.trim().is_empty())
            .map(|line| {
                serde_json::from_str::<String>(line.trim().trim_end_matches(','))
                    .expect("literal ARM bound")
            })
            .collect::<Vec<_>>();
        assert!(!bounds.is_empty());
        assert!(providers.insert(name, (title, bounds)).is_none());
    }
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    clippy::disallowed_macros,
    reason = "build-time ARM provider declarations and model selection"
)]
pub fn generate() {
    let root = Path::new("../../../internal/azure/arm");
    println!("cargo:rerun-if-changed={}", root.display());
    let mut providers = BTreeMap::new();
    let mut sources = Vec::new();
    for file in fs::read_dir(root).unwrap() {
        let path = file.unwrap().path();
        let name = path.file_name().unwrap().to_str().unwrap();
        if name == "deployments.go"
            || (name.starts_with("providers_")
                && name.ends_with(".go")
                && !name.ends_with("_test.go"))
        {
            sources.push(name.to_owned());
            declarations(&fs::read_to_string(path).unwrap(), &mut providers);
        }
    }
    let selection: Value =
        serde_json::from_slice(&fs::read(root.join("selection.json")).unwrap()).unwrap();
    assert_eq!(
        providers.len(),
        selection["providers"].as_object().unwrap().len()
    );
    let mut files = vec![String::from("index.json")];
    let mut code = String::from("const PROVIDERS: &[Provider] = &[\n");
    let mut bounds_code =
        String::from("fn model_bounds(name:&str) -> &'static [&'static str] { match name {\n");
    for (name, (title, bounds)) in providers {
        bounds_code.push_str(&format!("{name:?} => &{bounds:?},\n"));
        let bounds = bounds.join(" ");
        assert!(name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'.'));
        let file = format!("{name}.json");
        let model: Value =
            serde_json::from_slice(&fs::read(root.join("models").join(&file)).unwrap()).unwrap();
        let namespace = model["namespace"].as_str().unwrap();
        let version = model["apiVersion"].as_str().unwrap();
        let operations = model["operations"].as_object().unwrap();
        let reviewed = &selection["providers"][&name];
        assert_eq!(reviewed["apiVersion"], version);
        let ids = reviewed["operations"].as_array().unwrap();
        assert_eq!(ids.len(), operations.len());
        assert!(
            ids.iter()
                .all(|id| operations.contains_key(id.as_str().unwrap()))
        );
        let operations = operations.len();
        let official = model["routes"].as_object().unwrap().len();
        code.push_str(&format!(r#"Provider {{
            name: {name:?}, title: {title:?}, bounds: {bounds:?}, namespace: {namespace:?},
            version: {version:?}, operations: {operations}, official: {official},
            model: include_str!(concat!(env!("CARGO_MANIFEST_DIR"), "/../../../internal/azure/arm/models/{file}")),
        }},
"#));
        files.push(file);
    }
    files.sort();
    code.push_str(&format!(
        "];\npub(crate) const FILES: &[&str] = &{files:?};\n"
    ));
    sources.sort();
    code.push_str("#[cfg(test)] const PROVIDER_SOURCES: &[&str] = &[\n");
    for name in sources {
        code.push_str(&format!(r#"include_str!(concat!(env!("CARGO_MANIFEST_DIR"), "/../../../internal/azure/arm/{name}")),
"#));
    }
    code.push_str("];\n");
    code.push_str(&bounds_code);
    code.push_str("_=>unreachable!(), }}\n");
    fs::write(
        Path::new(&env::var_os("OUT_DIR").unwrap()).join("azure.rs"),
        code,
    )
    .unwrap();
}
