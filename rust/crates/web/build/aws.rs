//! Pair each exported service definition with the exact SDK model used by Go.
use std::{env, fmt::Write, fs, path::Path};
#[allow(
    clippy::disallowed_macros,
    clippy::disallowed_methods,
    reason = "build-time catalog input files"
)]
pub fn generate() {
    let models = Path::new("../../../internal/aws/catalog/models");
    let specs = Path::new("../../generated/catalog");
    println!("cargo:rerun-if-changed={}", models.display());
    println!("cargo:rerun-if-changed={}", specs.display());
    let mut names = fs::read_dir(specs)
        .unwrap()
        .map(|entry| entry.unwrap().file_name().into_string().unwrap())
        .filter(|n| n.ends_with(".json"))
        .collect::<Vec<_>>();
    names.sort();
    let mut code =
        String::from("fn data(file:&str)->Option<(&'static [u8], &'static [u8])>{match file {\n");
    let mut index = vec![];
    for name in &names {
        let spec: serde_json::Value =
            serde_json::from_slice(&fs::read(specs.join(name)).unwrap()).unwrap();
        let model: serde_json::Value =
            serde_json::from_slice(&fs::read(models.join(name)).unwrap()).unwrap();
        assert_eq!(name, &format!("{}.json", spec["Model"].as_str().unwrap()));
        index.push(serde_json::json!({"model":spec["Model"],"title":spec["Title"],"operations":spec["Ops"].as_array().unwrap().len(),"official":model["routes"].as_object().map(|m|m.len()).or_else(||model["routes"].as_array().map(Vec::len)).unwrap(),"protocol":if model["metadata"]["protocol"]=="ec2"{"query"}else{model["metadata"]["protocol"].as_str().unwrap()}}));
        writeln!(&mut code, "{name:?}=>Some((include_bytes!(concat!(env!(\"CARGO_MANIFEST_DIR\"),\"/../../generated/catalog/{name}\")),include_bytes!(concat!(env!(\"CARGO_MANIFEST_DIR\"),\"/../../../internal/aws/catalog/models/{name}\")))),").unwrap();
    }
    code.push_str("_=>None}}\n");
    // Go sorts by model identifier, not by the filename including .json.
    index.sort_by(|a, b| a["model"].as_str().cmp(&b["model"].as_str()));
    let source = "../../../internal/aws/catalog/openapi.go";
    println!("cargo:rerun-if-changed={source}");
    code.push_str("const DESCRIPTIONS: &[(&str,&str,&str)] = &[\n");
    let source = fs::read_to_string(source).unwrap();
    let section = source
        .split_once("if b.spec.Model == \"application-autoscaling\"")
        .unwrap()
        .1
        .split_once("targetHeader :=")
        .unwrap()
        .0;
    let mut model = "application-autoscaling";
    for line in section.lines().map(str::trim) {
        if let Some(expr) = line
            .strip_prefix("if b.spec.Model == ")
            .and_then(|l| l.strip_suffix(" {"))
        {
            model = match expr {
                "wsiModel" => "workspaces-instances",
                "gaModel" => "globalaccelerator",
                "coModel" => "compute-optimizer",
                "pcModel" => "payment-cryptography",
                "fraudService" => "frauddetector",
                _ => expr.trim_matches('"'),
            };
        }
        if let Some((status, message)) = line
            .strip_prefix("responses[\"")
            .and_then(|l| l.split_once("\"] = map[string]any{\"description\": "))
        {
            let desc: String = serde_json::from_str(message.strip_suffix('}').unwrap()).unwrap();
            writeln!(&mut code, "({model:?},{status:?},{desc:?}),").unwrap();
        }
    }
    code.push_str("];\n");
    names.push("index.json".into());
    names.sort();
    writeln!(&mut code, "pub(super) const FILES:&[&str]=&{names:?};").unwrap();
    let out = env::var_os("OUT_DIR").unwrap();
    descriptor_fields(Path::new(&out));
    fs::write(
        Path::new(&out).join("aws_index.json"),
        serde_json::to_vec(&index).unwrap(),
    )
    .unwrap();
    fs::write(Path::new(&out).join("aws.rs"), code).unwrap();
}

// The Go wire contract uses declaration order for structs and lexical order
// for maps. Keep the field names, nested types and omitempty tags together.
#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "build-time descriptor field metadata"
)]
fn descriptor_fields(out: &Path) {
    let mut code = String::from(
        "fn fields(kind:&str)->&'static [(&'static str,&'static str,bool)] { match kind {\n",
    );
    for (file, types) in [
        (
            "describe.go",
            &[
                "Descriptor",
                "ResourceDescriptor",
                "OpDescriptor",
                "MemberDescriptor",
                "InputShape",
                "InputMember",
                "XMLShape",
                "XMLMember",
            ][..],
        ),
        ("model.go", &["Source"][..]),
    ] {
        let file = format!("../../../internal/aws/catalog/{file}");
        println!("cargo:rerun-if-changed={file}");
        let source = fs::read_to_string(file).unwrap();
        for kind in types {
            let field_list = source
                .split_once(&format!("type {kind} struct {{"))
                .unwrap()
                .1
                .split_once("\n}")
                .unwrap()
                .0;
            writeln!(code, "{kind:?} => &[").unwrap();
            for line in field_list
                .lines()
                .map(str::trim)
                .filter(|l| !l.is_empty() && !l.starts_with("//"))
            {
                let (decl, tag) = line.split_once("`json:\"").expect("descriptor JSON tag");
                let tag = tag.strip_suffix("\"`").unwrap();
                let key = tag.split(',').next().unwrap();
                let ty = decl.split_whitespace().nth(1).unwrap();
                writeln!(code, "({key:?},{ty:?},{}),", tag.ends_with(",omitempty")).unwrap();
            }
            code.push_str("],\n");
        }
    }
    code.push_str("_=> &[] }}\n");
    fs::write(out.join("aws_fields.rs"), code).unwrap();
}
