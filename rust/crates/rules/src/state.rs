//! State admission in the order used by initializeSchema. The adapter reads
//! the next fact and applies the result inside the original transaction.
use alloc::{format, string::String};

pub enum Location {
    Memory,
    File,
}

pub fn location(path: &[u8]) -> Result<Location, &'static str> {
    if path.starts_with(b"file:") {
        Err("--state accepts a file path, not a SQLite URI")
    } else if path.is_empty() || path == b":memory:" {
        Ok(Location::Memory)
    } else {
        Ok(Location::File)
    }
}

pub fn check_view(view: Option<&str>) -> Result<(), String> {
    if let Some(name) = view {
        return Err(format!(
            "the state file has the view {name:?}, which is not from the simulator"
        ));
    }
    Ok(())
}

pub enum Schema {
    CheckEmpty,
    Existing,
}

const CURRENT: i64 = 1;

pub fn schema(version: i64) -> Result<Schema, String> {
    match version {
        0 => Ok(Schema::CheckEmpty),
        CURRENT => Ok(Schema::Existing),
        _ => Err(format!("unsupported simulator schema version {version}")),
    }
}

pub fn initial_version(user_tables: i64) -> Result<i64, &'static str> {
    if user_tables != 0 {
        return Err("state file is not an empty or versioned simulator database");
    }
    Ok(CURRENT)
}
