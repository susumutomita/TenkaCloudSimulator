//! The layers that add what the Node.js and Python runtimes of the emulator lack.
use super::{
    error::{Error, Result},
    template::Template,
    types::*,
    value::{Fields, FieldsMut, is_computed, is_null, object, string, words},
    zip::Writer,
};
use std::collections::BTreeSet;
use tenka_sim_rules::cfn::{Object, Value};

/// A static file of the Go version.
macro_rules! asset {
    ($name:literal) => {
        include_bytes!(concat!("../../../../../internal/aws/provision/", $name))
    };
}
pub(super) use asset;

/// The layer that `compat_layers` names for Node.js.
pub const NODE_LAYER: &str = "tenka-node-compat";
/// The Node.js layer for functions that send selected requests through Tenka. It takes
/// the place of `NODE_LAYER`.
pub const EGRESS_LAYER: &str = "tenka-node-egress";
const PYTHON_LAYER: &str = "tenka-python-compat";

const NODE_PRELOAD: &str = "--require=/opt/nodejs/tenka-compat.cjs";
const NODE_OPTIONS: &str = "NODE_OPTIONS";
const PYTHON_PACKAGE: &str = "tenka_python";
const MAX_LAYERS: usize = 5;

const LOAD_PARTS: &str = "require(\"./tenka-stream.cjs\");\nrequire(\"./tenka-web-streams.cjs\");\nrequire(\"./tenka-fetch.cjs\");\n";
const LOAD_EGRESS: &str = "require(\"./tenka-egress.cjs\");\n";

/// The module node:stream/web for a runtime that looks for it among the files of a
/// layer. The emulator reads a layer with the rules of require, also for an import, and
/// finds no names in the file then. An ES module here would only break require.
const WEB_MODULE: &str = "const {ReadableStream, ReadableStreamDefaultReader, ReadableStreamDefaultController, CountQueuingStrategy, ByteLengthQueuingStrategy} = globalThis;\nmodule.exports = {ReadableStream, ReadableStreamDefaultReader, ReadableStreamDefaultController, CountQueuingStrategy, ByteLengthQueuingStrategy};\n";
const CONSUMERS_MODULE: &str = "module.exports = require(\"../../tenka-stream.cjs\").consumers;\n";
const STREAM_PACKAGE: &str = r#"{"exports":{"./web":"./web.cjs","./consumers":"./consumers.cjs"}}"#;

fn add(archive: &mut Writer, path: &str, content: &[u8]) -> Result {
    archive
        .create(path.as_bytes(), content)
        .map_err(Error::Text)
}

/// Adds the files of both Node.js layers. The first one loads the others, and ends with
/// the text of `more`.
fn add_node_files(archive: &mut Writer, more: &str) -> Result {
    let loader = [
        asset!("node_compat.cjs"),
        LOAD_PARTS.as_bytes(),
        more.as_bytes(),
    ]
    .concat();
    let files: [(&str, &[u8]); 5] = [
        ("compat", &loader),
        ("crypto", asset!("node_crypto.cjs")),
        ("stream", asset!("node_stream.cjs")),
        ("web-streams", asset!("node_web_streams.cjs")),
        ("fetch", asset!("node_fetch.cjs")),
    ];
    for (name, content) in files {
        add(archive, &format!("nodejs/tenka-{name}.cjs"), content)?;
    }
    // The runtime has neither stream/web nor stream/consumers and looks for them, under
    // both names of stream, among the packages of the layers. Node.js never does.
    for name in ["node:stream", "stream"] {
        for (file, content) in [
            ("package.json", STREAM_PACKAGE),
            ("web.cjs", WEB_MODULE),
            ("consumers.cjs", CONSUMERS_MODULE),
        ] {
            let path = format!("nodejs/node_modules/{name}/{file}");
            add(archive, &path, content.as_bytes())?;
        }
    }
    Ok(())
}

/// The archive of `EGRESS_LAYER` or of a layer that `compat_layers` names, or none for
/// another name. Its bytes depend only on this version of the simulator.
pub fn compat_layer(name: &str) -> Result<Option<Vec<u8>>> {
    let mut archive = Writer::default();
    match name {
        NODE_LAYER => add_node_files(&mut archive, "")?,
        EGRESS_LAYER => {
            add_node_files(&mut archive, LOAD_EGRESS)?;
            add(
                &mut archive,
                "nodejs/tenka-egress.cjs",
                asset!("node_egress.cjs"),
            )?;
        }
        PYTHON_LAYER => {
            // This pkgutil reads files of a function or a layer with get_data. The
            // package makes a threading.Timer wait, which the emulator runs at its
            // start.
            add(
                &mut archive,
                "python/pkgutil.py",
                asset!("python_pkgutil.py"),
            )?;
            let package = format!("python/{PYTHON_PACKAGE}/__init__.py");
            add(&mut archive, &package, asset!("python_runtime.py"))?;
        }
        _ => return Ok(None),
    }
    Ok(Some(archive.finish()))
}

/// Names the layer that a function's runtime needs, or "".
pub(super) fn needed_layer(properties: &Object) -> &'static str {
    let runtime = properties.at("Runtime").text();
    if runtime.starts_with("nodejs") {
        NODE_LAYER
    } else if runtime.starts_with("python") {
        PYTHON_LAYER
    } else {
        ""
    }
}

impl Template {
    /// Names the layers that the functions of the template need.
    pub fn compat_layers(&self, selected: &[&str]) -> Vec<String> {
        let mut found = BTreeSet::new();
        for (id, kind) in self.selected(selected) {
            let properties = self.resource(&id).at("Properties").fields();
            let name = needed_layer(properties);
            if kind == FUNCTION && !name.is_empty() && takes_compat(properties) {
                found.insert(name.to_owned());
            }
        }
        found.into_iter().collect()
    }
}

/// Refuses a function that has no room for a layer, or whose layers or environment a
/// template function computes.
fn takes_compat(properties: &Object) -> bool {
    match properties.at("Layers") {
        Value::Null => {}
        Value::Array(layers) if layers.len() < MAX_LAYERS => {}
        _ => return false,
    }
    let environment = properties.at("Environment");
    if needed_layer(properties) == PYTHON_LAYER || is_null(environment) {
        return true;
    }
    let is_plain = |value: &Value| value.object().is_some() && !is_computed(value);
    let variables = environment.at("Variables");
    is_plain(environment) && (is_null(variables) || is_plain(variables))
}

/// The object with this name, which is new if there is none.
fn section<'a>(members: &'a mut Object, name: &str) -> Option<&'a mut Object> {
    let value = members.entry(name.into()).or_insert(Value::Null);
    if is_null(value) {
        *value = object([]);
    }
    value.fields_mut()
}

/// Adds the layer, and for Node.js the option that loads its file. Python finds pkgutil
/// by name, because layers precede the standard library. The handler names the package
/// that is loaded before the module of the function.
pub(super) fn load_compat(properties: &mut Object, layer: &str) -> bool {
    if !takes_compat(properties) {
        return false;
    }
    match properties.at_mut("Layers") {
        Some(Value::Array(layers)) => layers.push(words(layer)),
        _ => {
            properties.insert("Layers".into(), Value::Array(vec![words(layer)]));
        }
    }
    if needed_layer(properties) == PYTHON_LAYER {
        let handler = string(properties.at("Handler")).filter(|handler| !handler.is_empty());
        if let Some(handler) = handler {
            let handler = words(format!("{PYTHON_PACKAGE}/{handler}"));
            properties.insert("Handler".into(), handler);
        }
        return true;
    }
    let variables = section(properties, "Environment")
        .and_then(|environment| section(environment, "Variables"));
    if let Some(variables) = variables {
        let options = match variables.at(NODE_OPTIONS) {
            Value::Null => words(NODE_PRELOAD),
            own => {
                let parts = Value::Array(vec![words(NODE_PRELOAD), own.clone()]);
                object([("Fn::Join", Value::Array(vec![words(" "), parts]))])
            }
        };
        variables.insert(NODE_OPTIONS.into(), options);
    }
    true
}
