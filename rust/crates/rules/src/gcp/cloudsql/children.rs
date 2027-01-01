//! What an instance holds: databases, users and backup runs.
use super::reference::{Engine, Version};
use super::{Error, MOST_CHILDREN, MOST_TEXT, Unicode, choose, error, int64, invalid};
use alloc::{format, string::String};
use serde::{Deserialize, Serialize};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Collection {
    Databases,
    Users,
    BackupRuns,
}

impl Collection {
    pub fn named(name: &str) -> Option<Self> {
        [Self::Databases, Self::Users, Self::BackupRuns]
            .into_iter()
            .find(|c| c.name() == name)
    }
    pub fn name(self) -> &'static str {
        match self {
            Self::Databases => "databases",
            Self::Users => "users",
            Self::BackupRuns => "backupRuns",
        }
    }
    /// The type of a list of them.
    pub fn list(self) -> &'static str {
        match self {
            Self::Databases => "sql#databasesList",
            Self::Users => "sql#usersList",
            Self::BackupRuns => "sql#backupRunsList",
        }
    }
    /// The type of the operation that creates one.
    pub fn creates(self) -> &'static str {
        match self {
            Self::Databases => "CREATE_DATABASE",
            Self::Users => "CREATE_USER",
            Self::BackupRuns => "BACKUP_VOLUME",
        }
    }
    pub fn deletes(self) -> &'static str {
        match self {
            Self::Databases => "DELETE_DATABASE",
            Self::Users => "DELETE_USER",
            Self::BackupRuns => "DELETE_BACKUP",
        }
    }
    /// stored counts those of the instance.
    pub fn room(self, stored: i64) -> Result<(), Error> {
        if stored < MOST_CHILDREN {
            return Ok(());
        }
        Err(error(
            429,
            "quotaExceeded",
            format!(
                "The simulator stores at most 100 {} of an instance. Delete one first.",
                self.name()
            ),
        ))
    }
    pub fn taken(self) -> Error {
        error(
            409,
            "alreadyExists",
            format!(
                "The instance already has one of the {} with this name.",
                self.name()
            ),
        )
    }
    pub fn missing(self) -> Error {
        error(
            404,
            "notFound",
            format!(
                "The instance has none of the {} with this name.",
                self.name()
            ),
        )
    }
}

/// The instance of the path.
pub struct Parent<'a> {
    pub project: &'a str,
    pub name: &'a str,
    pub version: &'a Version,
}

impl Parent<'_> {
    /// A request can name the project and the instance again, but no others.
    fn names(&self, project: &str, instance: &str) -> Result<(), Error> {
        if !project.is_empty() && project != self.project
            || !instance.is_empty() && instance != self.name
        {
            return Err(invalid(
                "The project and the instance of the request body must be those of the path.",
            ));
        }
        Ok(())
    }
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default)]
pub struct Database {
    pub name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    charset: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    collation: String,
    #[serde(skip_serializing)]
    project: String,
    #[serde(skip_serializing)]
    instance: String,
}

/// The databases that a MySQL server creates itself.
const MYSQL_OWN: [&str; 4] = ["mysql", "information_schema", "performance_schema", "sys"];

fn is_word(text: &str, most: usize, underscore: bool) -> bool {
    (1..=most).contains(&text.len())
        && text
            .bytes()
            .all(|b| matches!(b, b'a'..=b'z' | b'0'..=b'9') || underscore && b == b'_')
}

impl Database {
    pub fn accept(mut self, of: &Parent<'_>, unicode: Unicode) -> Result<Self, Error> {
        of.names(&self.project, &self.instance)?;
        let postgres = of.version.engine == Engine::Postgres;
        let (own, charset, collation) = match (of.version.engine, of.version.name) {
            (Engine::Postgres, _) => (
                ["postgres", "template0", "template1", "cloudsqladmin"],
                "UTF8",
                "en_US.UTF8",
            ),
            (_, "MYSQL_5_6" | "MYSQL_5_7") => (MYSQL_OWN, "utf8", "utf8_general_ci"),
            _ => (MYSQL_OWN, "utf8mb4", "utf8mb4_0900_ai_ci"),
        };
        if self.name.bytes().all(|b| b == b'.')
            || self.name.chars().count() > 64
            || !self.name.chars().all(unicode.is_printable)
        {
            return Err(invalid(
                "database.name must have 1 to 64 printable characters and not only dots.",
            ));
        }
        // One character for each, also where the lowercase form has two.
        let lower: String = self
            .name
            .chars()
            .filter_map(|c| c.to_lowercase().next())
            .collect();
        if own.contains(&lower.as_str()) {
            return Err(invalid(format!(
                "The database server creates the database {} itself.",
                self.name
            )));
        }
        let absent_or = |given: &str, fits: bool| given.is_empty() || fits;
        if self.charset.is_empty() && self.collation.is_empty() {
            (self.charset, self.collation) = (charset.into(), collation.into());
        } else if postgres {
            if !absent_or(&self.charset, self.charset == charset)
                || !absent_or(&self.collation, self.collation == collation)
            {
                return Err(invalid(
                    "The API cannot set another character set or collation than UTF8 and en_US.UTF8 for PostgreSQL.",
                ));
            }
        } else if !absent_or(&self.charset, is_word(&self.charset, 32, false))
            || !absent_or(&self.collation, is_word(&self.collation, 64, true))
            || !self.charset.is_empty()
                && !self.collation.is_empty()
                && !format!("{}_", self.collation).starts_with(&format!("{}_", self.charset))
        {
            return Err(invalid(
                "database.collation must be a collation of database.charset.",
            ));
        }
        Ok(self)
    }
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default)]
pub struct User {
    pub name: String,
    pub host: String,
    #[serde(rename = "type")]
    kind: String,
    #[serde(skip_serializing)]
    project: String,
    #[serde(skip_serializing)]
    instance: String,
}

/// No other user of an instance has it, because a host has no @.
pub fn user_key(name: &str, host: &str) -> String {
    format!("{name}@{host}")
}

impl User {
    pub fn accept(mut self, of: &Parent<'_>, unicode: Unicode) -> Result<Self, Error> {
        of.names(&self.project, &self.instance)?;
        let mysql = of.version.engine == Engine::Mysql;
        let (own, longest) = if mysql {
            ("root", 32)
        } else {
            ("postgres", 63)
        };
        if !(1..=longest).contains(&self.name.len()) || !self.name.chars().all(unicode.is_printable)
        {
            return Err(invalid(format!(
                "user.name must have 1 to {longest} printable characters."
            )));
        }
        // Without regard to case the long s is an s.
        if self.name.replace('\u{17f}', "s").eq_ignore_ascii_case(own)
            || self.name.starts_with("cloudsql")
        {
            return Err(invalid(format!(
                "The database server creates the user {} itself.",
                self.name
            )));
        }
        if mysql
            && (!(1..=255).contains(&self.host.len())
                || !self.host.bytes().all(|b| b.is_ascii_graphic() && b != b'@'))
        {
            return Err(invalid(
                "A MySQL user needs a host: an IP address, an address range, a host name or %.",
            ));
        }
        if !mysql && !self.host.is_empty() {
            return Err(invalid("A PostgreSQL user has no host."));
        }
        choose("user.type", &mut self.kind, &["BUILT_IN"])?;
        Ok(self)
    }
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct BackupRun {
    #[serde(with = "int64")]
    pub id: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    description: String,
    enqueued_time: String,
    database_version: String,
    #[serde(skip_serializing)]
    instance: String,
}

impl BackupRun {
    /// Its ID is the time in milliseconds, and always above last, the highest
    /// one of the instance.
    pub fn accept(
        self,
        of: &Parent<'_>,
        millis: i64,
        last: i64,
        time: String,
    ) -> Result<Self, Error> {
        of.names("", &self.instance)?;
        if self.description.len() > MOST_TEXT {
            return Err(invalid(
                "backupRun.description has at most 1024 bytes in the simulator.",
            ));
        }
        Ok(Self {
            id: millis.max(last + 1),
            enqueued_time: time,
            database_version: of.version.name.into(),
            ..self
        })
    }
}
