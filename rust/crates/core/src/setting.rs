//! A name that the operator chooses at the start, such as the owner of a
//! project. One process serves one team, so each request of it sees the same.
use rusqlite::types::{Assign, ToSql};
use std::{fmt, ops::Deref, sync::OnceLock};

pub struct Setting {
    default: &'static str,
    chosen: OnceLock<String>,
}

impl Setting {
    pub const fn new(default: &'static str) -> Self {
        Self {
            default,
            chosen: OnceLock::new(),
        }
    }
    /// Chooses the name before its first use. Later it can only stay.
    pub fn choose(&self, name: &str) -> Result<(), &'static str> {
        if self.chosen.get_or_init(|| name.into()) == name {
            Ok(())
        } else {
            Err("this process already serves another project or owner")
        }
    }
    pub fn get(&self) -> &str {
        self.chosen.get_or_init(|| self.default.into())
    }
}

impl Deref for Setting {
    type Target = str;
    fn deref(&self) -> &str {
        self.get()
    }
}
impl fmt::Display for Setting {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self)
    }
}
impl serde::Serialize for Setting {
    fn serialize<S: serde::Serializer>(&self, out: S) -> Result<S::Ok, S::Error> {
        out.serialize_str(self)
    }
}
impl ToSql for Setting {
    fn to_sql(&self, to: Assign) -> rusqlite::Result<()> {
        self.get().to_sql(to)
    }
}
impl PartialEq<Setting> for str {
    fn eq(&self, other: &Setting) -> bool {
        self == other.get()
    }
}
impl PartialEq<Setting> for &str {
    fn eq(&self, other: &Setting) -> bool {
        *self == other.get()
    }
}
impl PartialEq<Setting> for String {
    fn eq(&self, other: &Setting) -> bool {
        self == other.get()
    }
}
