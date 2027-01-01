//! Authorization precedes method disclosure, ID validation and payload checks.
use alloc::{format, string::String};

#[derive(Debug, PartialEq, Eq)]
pub struct Refusal<'a> {
    pub code: u16,
    pub status: &'static str,
    pub message: String,
    /// X-Simulator-GCP-Permission, only for a denied served method.
    pub permission: Option<&'a str>,
}

pub fn invalid(message: impl Into<String>) -> Refusal<'static> {
    Refusal {
        code: 400,
        status: "INVALID_ARGUMENT",
        message: message.into(),
        permission: None,
    }
}

/// The first characters of a text as Go's %q writes them.
pub fn quoted(text: &str, most: usize) -> String {
    quoted_bytes(text.as_bytes(), most)
}

/// The same of a text that may not be valid UTF-8.
pub fn quoted_bytes(text: &[u8], most: usize) -> String {
    let parts = text.utf8_chunks().flat_map(|chunk| {
        let invalid = chunk.invalid().iter().map(|b| Err(*b));
        chunk.valid().chars().map(Ok).chain(invalid)
    });
    let mut out = String::from("\"");
    for part in parts.take(most) {
        match part {
            Ok(c) => out.push_str(&escaped(c)),
            Err(byte) => out.push_str(&format!("\\x{byte:02x}")),
        }
    }
    out.push('"');
    out
}

fn escaped(c: char) -> String {
    let code = u32::from(c);
    match c {
        '"' => "\\\"".into(),
        '\\' => "\\\\".into(),
        '\x07' => "\\a".into(),
        '\x08' => "\\b".into(),
        '\x0c' => "\\f".into(),
        '\n' => "\\n".into(),
        '\r' => "\\r".into(),
        '\t' => "\\t".into(),
        '\x0b' => "\\v".into(),
        c if c.is_ascii_control() => format!("\\x{code:02x}"),
        // Behind another character only what has no picture is escaped.
        c if !c.is_ascii() && format!("a{c}").escape_debug().nth(1) == Some('\\') => {
            if code < 0x10000 {
                format!("\\u{code:04x}")
            } else {
                format!("\\U{code:08x}")
            }
        }
        c => c.into(),
    }
}

#[derive(Debug)]
pub struct Method<'a> {
    pub permission: &'a str,
    pub query: &'a [&'a str],
    pub body_limit: usize,
}

pub struct Project<'a> {
    pub service: &'a str,
    pub project: &'a str,
    pub owner: &'a str,
    pub locations: &'a [&'a str],
}

impl<'a> Project<'a> {
    pub fn authorize(
        &self,
        subject: Option<&str>,
        requested: &str,
        verb: &str,
        method: Option<&'a Method<'a>>,
        reason: Option<&str>,
    ) -> Result<&'a Method<'a>, Refusal<'a>> {
        if self.owner.is_empty()
            || self.project.is_empty()
            || subject != Some(self.owner)
            || (!requested.is_empty() && requested != self.project)
        {
            let permission = method.map(|m| m.permission);
            let message = "The local project owner is required.";
            return Err(Refusal {
                code: 403,
                status: "PERMISSION_DENIED",
                permission,
                message: match permission {
                    Some(name) => format!("Permission {name} denied on the project: {message}"),
                    None => message.into(),
                },
            });
        }
        method.ok_or_else(|| {
            let message = match reason {
                Some(text) if !text.is_empty() => text.into(),
                _ if matches!(verb, "getIamPolicy" | "setIamPolicy" | "testIamPermissions") =>
                    "The simulator does not evaluate Google IAM. The owner of the local project may do everything, and no one else anything.".into(),
                _ => format!("The simulator does not serve this {} method.", self.service),
            };
            Refusal {code:501, status:"UNIMPLEMENTED", message, permission:None}
        })
    }

    pub fn check_id(
        &self,
        collection: &str,
        id: &str,
        valid: impl FnOnce(&str, &str) -> bool,
    ) -> Result<(), Refusal<'static>> {
        if collection == "locations" {
            if !self.locations.contains(&id) {
                return Err(invalid(format!(
                    "The simulator serves {} only in {}.",
                    self.service,
                    self.locations.join(", ")
                )));
            }
        } else if !valid(collection, id) {
            return Err(invalid(format!(
                "The ID of the {} in the path is not valid.",
                collection.strip_suffix('s').unwrap_or(collection)
            )));
        }
        Ok(())
    }
}

impl Method<'_> {
    pub fn parameter(
        &self,
        name: &str,
        value: &str,
        repeated: bool,
    ) -> Result<(), Refusal<'static>> {
        let common = name == "prettyPrint"
            || matches!(name, "alt" | "$alt") && matches!(value, "json" | "json;enum-encoding=int");
        if !common && !self.query.contains(&name) {
            let short: String = name.chars().take(64).collect();
            return Err(invalid(format!(
                "Query parameter {short:?} is not supported by this method of the simulator."
            )));
        }
        if repeated {
            return Err(invalid(format!("Query parameter {name} must appear once.")));
        }
        Ok(())
    }

    /// is_json comes from the host's parsed media type, without parameters.
    pub fn body<'b>(&self, bytes: &'b [u8], is_json: bool) -> Result<&'b [u8], Refusal<'static>> {
        if bytes.len() > self.body_limit.max(1) {
            return Err(invalid(format!(
                "The request body is larger than the limit of this method, {} bytes, or could not be read.",
                self.body_limit
            )));
        }
        let bytes = match core::str::from_utf8(bytes) {
            Ok(text) => text.trim().as_bytes(),
            Err(_) => bytes.trim_ascii(),
        };
        if !bytes.is_empty() {
            if self.body_limit == 0 {
                return Err(invalid("The request body must be empty."));
            }
            if !is_json {
                return Err(invalid("The request body must be application/json."));
            }
        }
        Ok(bytes)
    }
}
pub mod mask;
