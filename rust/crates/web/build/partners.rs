//! Extract routes, published limits and identifiers from the two providers.
//! Only their declaration syntax is accepted. Emit escaped Rust literals so
//! the reference needs neither filesystem access nor a Go binary at runtime.
use std::{env, fmt::Write, fs, path::PathBuf};

fn block<'a>(source: &'a str, marker: &str) -> &'a str {
    source
        .split_once(marker)
        .expect("partner declaration")
        .1
        .split_once("\n}")
        .expect("end of declaration")
        .0
        .trim()
}

fn quoted(expr: &str) -> &str {
    let value = expr
        .trim()
        .strip_prefix('"')
        .and_then(|s| s.strip_suffix('"'))
        .expect("quoted Go literal");
    assert!(
        !value.contains(['"', '\\']),
        "unexpected escape in partner literal"
    );
    value
}

fn assignment<'a>(source: &'a str, field: &str) -> &'a str {
    source
        .lines()
        .filter_map(|line| line.split_once('='))
        .find_map(|(name, value)| (name.trim() == field).then_some(value.trim()))
        .expect("partner declaration")
}

fn constant<'a>(source: &'a str, field: &str) -> &'a str {
    quoted(assignment(source, field))
}

fn string_list<'a>(source: &'a str, field: &str) -> Vec<&'a str> {
    assignment(source, field)
        .strip_prefix("[]string{")
        .and_then(|s| s.strip_suffix('}'))
        .expect("Go string slice")
        .split(',')
        .map(quoted)
        .collect()
}

fn rosa(code: &mut String, source: &str, store: &str) {
    for (field, name) in [
        ("Path", "CLUSTERS"),
        ("account", "ACCOUNT"),
        ("namePattern", "NAME_PATTERN"),
        ("idPattern", "ID_PATTERN"),
    ] {
        writeln!(code, "const {name}:&str={:?};", constant(source, field)).unwrap();
    }
    writeln!(
        code,
        "const ROSA_BOUNDS:&str={:?};",
        constant(store, "const Bounds")
    )
    .unwrap();
    writeln!(
        code,
        "const REGIONS:&[&str]=&{:?};",
        string_list(source, "regions")
    )
    .unwrap();
    let path = constant(source, "Path");
    code.push_str("const ROSA_OPS:&[(&str,&str,&str,u16)]=&[\n");
    for row in block(source, "var operations = []operation{").lines() {
        let fields: Vec<_> = row
            .trim()
            .strip_prefix('{')
            .and_then(|s| s.strip_suffix("},"))
            .expect("ROSA operation")
            .split(", ")
            .collect();
        let [method, route, name, status] = fields.as_slice() else {
            panic!("ROSA operation fields")
        };
        let suffix = match *route {
            "Path" => "",
            expr => quoted(expr.strip_prefix("Path + ").expect("ROSA parameter path")),
        };
        let op = (
            quoted(method).to_ascii_lowercase(),
            format!("{path}{suffix}"),
            quoted(name),
            status.parse::<u16>().unwrap(),
        );
        writeln!(code, "{op:?},").unwrap();
    }
    code.push_str("];\n");
}

fn vmware(code: &mut String, source: &str) {
    let org = constant(source, "orgPath");
    let suffix = assignment(source, "sddcPath")
        .strip_prefix("orgPath + ")
        .expect("SDDC path");
    let sddc = format!("{org}{}", quoted(suffix));
    let bounds = block(source, "var Bounds = []string{")
        .lines()
        .map(|s| quoted(s.trim().strip_suffix(',').unwrap()))
        .collect::<Vec<_>>()
        .join("\n\n");
    writeln!(code, "const VMWARE_BOUNDS:&str={bounds:?};").unwrap();
    for (field, name) in [
        ("var hostTypes", "HOST_TYPES"),
        ("var licences", "LICENCES"),
    ] {
        writeln!(
            code,
            "const {name}:&[&str]=&{:?};",
            string_list(source, field)
        )
        .unwrap();
    }
    code.push_str("const VMWARE_OPS:&[(&str,&str,&str)]=&[\n");
    let routes = block(source, "var operations = []operation{");
    assert_eq!(
        routes.matches("{Name: ").count(),
        routes.matches("handle: ").count(),
        "unexpected VMware operation layout"
    );
    for row in routes
        .strip_prefix("{Name: ")
        .expect("first VMware operation")
        .split("{Name: ")
    {
        let (name, row) = row
            .split_once(", Method: http.Method")
            .expect("VMware method");
        let (method, row) = row.split_once(", Path: ").expect("VMware path");
        let (route, _) = row.split_once(',').expect("VMware operation");
        let path: String = route
            .split(" + ")
            .map(|part| match part {
                "orgPath" => org,
                "sddcPath" => &sddc,
                literal => quoted(literal),
            })
            .collect();
        let op = (method.to_ascii_lowercase(), path, quoted(name));
        writeln!(code, "{op:?},").unwrap();
    }
    code.push_str("];\n");
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "build-time partner route and reference metadata"
)]
pub fn generate() {
    let read = |name: &str| {
        let path = format!("../../../internal/{name}");
        println!("cargo::rerun-if-changed={path}");
        fs::read_to_string(path).unwrap()
    };
    let mut code = String::new();
    rosa(&mut code, &read("rosa/provider.go"), &read("rosa/store.go"));
    vmware(&mut code, &read("vmwarecloud/spec.go"));
    let output = PathBuf::from(env::var_os("OUT_DIR").unwrap());
    fs::write(output.join("partner_operations.rs"), code).unwrap();
}
