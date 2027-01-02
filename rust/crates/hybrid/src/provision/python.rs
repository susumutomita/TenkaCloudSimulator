//! Lets a layer with pydantic run in an interpreter that loads no native modules.
use super::{
    error::{Error, Result},
    layers::asset,
    zip::{Archive, Entry, Writer},
};
use regex::bytes::{Regex, RegexBuilder};
use std::{
    borrow::Cow,
    collections::{BTreeMap, HashMap},
    sync::LazyLock,
};

const TYPING_LIMIT: u64 = 1 << 20;

/// The emulator runs Python functions in an interpreter that cannot load native
/// modules. pydantic needs one, and Powertools for AWS needs pydantic to validate
/// requests.
static PYDANTIC_CORE: &[u8] = asset!("pydantic_core.py");

/// A name or a file can have bytes that are not UTF-8.
fn pattern(text: &str) -> Regex {
    RegexBuilder::new(text).unicode(false).build().unwrap()
}

macro_rules! patterns {
    ($($name:ident = $text:literal;)*) => {
        $(static $name: LazyLock<Regex> = LazyLock::new(|| pattern($text));)*
    };
}

patterns! {
    // Every environment of a function holds its own copy of the layers.
    NATIVE_MODULE = r"\.so(\.[0-9]+)*$";
    NATIVE_PYDANTIC = r"^((?:.*/)?)pydantic_core/_pydantic_core\.(?:[^/]*\.)?so$";
    PYDANTIC_RELEASE = r"^((?:.*/)?)pydantic_core-([^/]*)\.dist-info/";
    TYPING_EXTENSIONS = r"^(?:.*/)?typing_extensions\.py$";
    // The emulator tells the version of the runtime, but its typing module is that of a
    // later one. Its type variables have defaults and are read-only.
    TYPING_DEFAULTS =
        r#"(?m)^_PEP_696_IMPLEMENTED = sys\.version_info >= \(3, 13, 0, "beta"\)$"#;
    PYDANTIC_OWN = r#"(?m)^__version__ = "(.*)"$"#;
}

/// The version of the module in Python.
static PYDANTIC_VERSION: LazyLock<String> = LazyLock::new(|| {
    let found = PYDANTIC_OWN.captures(PYDANTIC_CORE);
    found.map_or_else(String::new, |found| {
        String::from_utf8_lossy(&found[1]).into_owned()
    })
});

/// The versions that the module can stand in for. 2.50.4 has two other results: each
/// TzInfo(0) is a new object, and a complex number in text passes
/// validate_python(strict=True). The other changes after it are about garbage
/// collection.
fn pydantic_versions() -> [&'static str; 2] {
    ["2.50.4", &PYDANTIC_VERSION]
}

/// Replaces the native module of pydantic_core in a layer archive with one written in
/// Python, leaves out all other native modules, and lets typing_extensions use the type
/// variables that the emulator has in every runtime. Other archives come back unchanged.
/// A layer can hold a package directory for each version of Python.
pub fn portable_layer(archive: &[u8]) -> Result<Cow<'_, [u8]>> {
    let reader = Archive::new(archive).map_err(Error::Text)?;
    let mut releases: HashMap<Vec<u8>, Vec<Vec<u8>>> = HashMap::new();
    for file in &reader.files {
        if let Some(release) = PYDANTIC_RELEASE.captures(&file.name) {
            let known = releases.entry(release[1].into()).or_default();
            if !known.iter().any(|one| *one == release[2]) {
                known.push(release[2].into());
            }
        }
    }
    // The modules that take the place of a native one: their version, and whether they
    // are written.
    let mut modules: BTreeMap<Vec<u8>, (&str, bool)> = BTreeMap::new();
    let (mut changes, mut empty) = (false, true);
    for file in &reader.files {
        let native = NATIVE_MODULE.is_match(&file.name);
        changes |= native || TYPING_EXTENSIONS.is_match(&file.name);
        let Some(pydantic) = NATIVE_PYDANTIC.captures(&file.name) else {
            empty &= native;
            continue;
        };
        empty = false;
        // Another version can have other results, and pydantic refuses it.
        let found = releases.get(&pydantic[1]).map_or(&[][..], Vec::as_slice);
        let version = match found {
            [one] => pydantic_versions()
                .into_iter()
                .find(|version| version.as_bytes() == one),
            _ => None,
        };
        let Some(version) = version else {
            let found: Vec<_> = found.iter().map(|one| quote(one)).collect();
            return Err(Error::Text(format!(
                "the layer has the versions [{}] of pydantic_core in {}, but TenkaCloud Simulator can only replace the versions {}",
                found.join(" "),
                quote(&pydantic[1]),
                pydantic_versions().join(" and ")
            )));
        };
        modules.insert(pydantic_module(&file.name), (version, false));
    }
    if !changes || empty {
        return Ok(Cow::Borrowed(archive));
    }
    let mut writer = Writer::default();
    for file in &reader.files {
        // Builds for several platforms, or a module in Python, can share a directory.
        let name = pydantic_module(&file.name);
        let added = match modules.get_mut(&name) {
            Some((_, true)) => continue,
            // pydantic compares the version of the module with the one that it needs.
            Some((version, written)) => {
                *written = true;
                let own = format!("__version__ = \"{version}\"");
                let core = PYDANTIC_OWN.replace_all(PYDANTIC_CORE, own.as_bytes());
                writer.create(&name, &core)
            }
            None if NATIVE_MODULE.is_match(&name) => continue,
            None => match later_typing(&reader, file)? {
                Some(content) => writer.create(&name, &content),
                None => writer.copy(&reader, file),
            },
        };
        added.map_err(Error::Text)?;
    }
    Ok(Cow::Owned(writer.finish()))
}

/// typing_extensions with the type variables of the runtime, or none for every other
/// file.
fn later_typing(archive: &Archive, file: &Entry) -> Result<Option<Vec<u8>>> {
    if !TYPING_EXTENSIONS.is_match(&file.name) || file.uncompressed > TYPING_LIMIT {
        return Ok(None);
    }
    let content = archive.open(file).map_err(Error::Text)?;
    let own = &br#"$0 or hasattr(typing.TypeVar, "has_default")"#[..];
    Ok(match TYPING_DEFAULTS.replace_all(&content, own) {
        Cow::Owned(changed) if changed != content => Some(changed),
        _ => None,
    })
}

/// The name of the module in Python that takes the place of a native one, or the name
/// itself.
fn pydantic_module(name: &[u8]) -> Vec<u8> {
    let own = &b"${1}pydantic_core/_pydantic_core.py"[..];
    NATIVE_PYDANTIC.replace(name, own).into_owned()
}

/// How Go's `%q` shows a part of a name.
fn quote(text: &[u8]) -> String {
    static PRINTED: LazyLock<regex::Regex> =
        LazyLock::new(|| super::value::pattern(r"^[\pL\pM\pN\pP\pS ]$"));
    let mut output = String::from("\"");
    for part in text.utf8_chunks() {
        for char in part.valid().chars() {
            match char {
                '"' | '\\' => output.extend(['\\', char]),
                '\u{7}' => output.push_str("\\a"),
                '\u{8}' => output.push_str("\\b"),
                '\u{c}' => output.push_str("\\f"),
                '\n' => output.push_str("\\n"),
                '\r' => output.push_str("\\r"),
                '\t' => output.push_str("\\t"),
                '\u{b}' => output.push_str("\\v"),
                _ if PRINTED.is_match(char.encode_utf8(&mut [0; 4])) => output.push(char),
                '\0'..='\u{1f}' | '\u{7f}' => output.push_str(&format!("\\x{:02x}", char as u32)),
                '\0'..='\u{ffff}' => output.push_str(&format!("\\u{:04x}", char as u32)),
                _ => output.push_str(&format!("\\U{:08x}", char as u32)),
            }
        }
        for byte in part.invalid() {
            output.push_str(&format!("\\x{byte:02x}"));
        }
    }
    output.push('"');
    output
}
