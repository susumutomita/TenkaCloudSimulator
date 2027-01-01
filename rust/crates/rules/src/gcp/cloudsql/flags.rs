//! The database flags that the simulator accepts, a part of the documented ones
//! of 2026-12-22.
use super::reference::{Engine, MYSQL, POSTGRES, Version};

#[derive(Clone, Copy)]
pub enum Kind {
    Boolean,
    Integer(i64, i64),
    Float(f64),
    Text(&'static str),
    Repeated(&'static str),
}

impl Kind {
    pub fn name(self) -> &'static str {
        match self {
            Self::Boolean => "BOOLEAN",
            Self::Integer(..) => "INTEGER",
            Self::Float(_) => "FLOAT",
            Self::Text(_) => "STRING",
            Self::Repeated(_) => "REPEATED_STRING",
        }
    }
}

pub struct Flag {
    pub name: &'static str,
    pub versions: &'static [Version],
    pub kind: Kind,
    pub restart: bool,
}

impl Flag {
    pub fn is_for(&self, version: &Version) -> bool {
        self.versions.iter().any(|v| v.name == version.name)
    }

    pub fn accepts(&self, value: &str) -> bool {
        let known = |list: &str, one: &str| list.split(' ').any(|known| known == one);
        match self.kind {
            Kind::Boolean => matches!(value, "on" | "off"),
            Kind::Integer(least, most) => value
                .parse::<i64>()
                .is_ok_and(|n| (least..=most).contains(&n)),
            Kind::Float(most) => value
                .parse::<f64>()
                .is_ok_and(|n| (0.0..=most).contains(&n)),
            Kind::Text(list) => known(list, value),
            Kind::Repeated(list) => value.split(',').map(str::trim).all(|one| {
                // pgAudit takes a class away.
                let class = one.strip_prefix('-').unwrap_or(one);
                let postgres = self.versions[0].engine == Engine::Postgres;
                known(list, if postgres { class } else { one })
            }),
        }
    }
}

pub fn all() -> impl Iterator<Item = Flag> {
    FLAGS
        .iter()
        .map(|&(name, versions, since, kind, restart)| Flag {
            name,
            versions: &versions[since..],
            kind,
            restart,
        })
}

use Kind::{Boolean, Float, Integer, Repeated, Text};
type Definition = (&'static str, &'static [Version], usize, Kind, bool);
const LEVELS: &str = "debug5 debug4 debug3 debug2 debug1 info notice warning error log fatal panic";
// The third column indexes the first supported release of the engine.
const FLAGS: &[Definition] = &[
    ("autovacuum", POSTGRES, 0, Boolean, false),
    ("cloudsql.enable_pg_cron", POSTGRES, 1, Boolean, true),
    ("cloudsql.enable_pgaudit", POSTGRES, 0, Boolean, true),
    ("cloudsql.iam_authentication", POSTGRES, 0, Boolean, false),
    ("cloudsql.logical_decoding", POSTGRES, 0, Boolean, true),
    (
        "deadlock_timeout",
        POSTGRES,
        0,
        Integer(1, 2_147_483_647),
        false,
    ),
    (
        "idle_in_transaction_session_timeout",
        POSTGRES,
        0,
        Integer(0, 2_147_483_647),
        false,
    ),
    (
        "lock_timeout",
        POSTGRES,
        0,
        Integer(0, 2_147_483_647),
        false,
    ),
    ("log_checkpoints", POSTGRES, 0, Boolean, false),
    ("log_connections", POSTGRES, 0, Boolean, false),
    ("log_disconnections", POSTGRES, 0, Boolean, false),
    ("log_duration", POSTGRES, 0, Boolean, false),
    (
        "log_error_verbosity",
        POSTGRES,
        0,
        Text("terse default verbose"),
        false,
    ),
    ("log_hostname", POSTGRES, 0, Boolean, false),
    ("log_lock_waits", POSTGRES, 0, Boolean, false),
    (
        "log_min_duration_statement",
        POSTGRES,
        0,
        Integer(-1, 2_147_483_647),
        false,
    ),
    ("log_min_error_statement", POSTGRES, 0, Text(LEVELS), false),
    ("log_min_messages", POSTGRES, 0, Text(LEVELS), false),
    (
        "log_statement",
        POSTGRES,
        0,
        Text("none ddl mod all"),
        false,
    ),
    (
        "log_temp_files",
        POSTGRES,
        0,
        Integer(-1, 2_147_483_647),
        false,
    ),
    (
        "maintenance_work_mem",
        POSTGRES,
        0,
        Integer(1024, 2_147_483_647),
        false,
    ),
    (
        "password_encryption",
        POSTGRES,
        0,
        Text("md5 scram-sha-256"),
        false,
    ),
    (
        "pgaudit.log",
        POSTGRES,
        0,
        Repeated("read write function role ddl misc misc_set all none"),
        false,
    ),
    ("track_io_timing", POSTGRES, 0, Boolean, false),
    ("work_mem", POSTGRES, 0, Integer(64, 2_147_483_647), false),
    ("character_set_server", MYSQL, 0, Text("utf8 utf8mb4"), true),
    ("cloudsql_iam_authentication", MYSQL, 1, Boolean, false),
    ("connect_timeout", MYSQL, 0, Integer(2, 31536000), false),
    (
        "default_password_lifetime",
        MYSQL,
        2,
        Integer(0, 65535),
        false,
    ),
    ("event_scheduler", MYSQL, 0, Boolean, false),
    ("general_log", MYSQL, 0, Boolean, false),
    (
        "innodb_lock_wait_timeout",
        MYSQL,
        0,
        Integer(1, 1 << 30),
        false,
    ),
    ("innodb_print_all_deadlocks", MYSQL, 0, Boolean, false),
    ("interactive_timeout", MYSQL, 0, Integer(1, 31536000), false),
    ("local_infile", MYSQL, 0, Boolean, false),
    ("log_bin_trust_function_creators", MYSQL, 0, Boolean, false),
    ("log_output", MYSQL, 0, Repeated("FILE TABLE NONE"), false),
    ("log_queries_not_using_indexes", MYSQL, 0, Boolean, false),
    ("long_query_time", MYSQL, 0, Float(30_000_000.0), false),
    (
        "max_allowed_packet",
        MYSQL,
        0,
        Integer(16384, 1 << 30),
        false,
    ),
    ("max_connections", MYSQL, 0, Integer(1, 100000), false),
    (
        "password_history",
        MYSQL,
        2,
        Integer(0, (1 << 32) - 1),
        false,
    ),
    ("password_require_current", MYSQL, 2, Boolean, false),
    ("read_only", MYSQL, 0, Boolean, false),
    ("skip_show_database", MYSQL, 0, Boolean, true),
    ("slow_query_log", MYSQL, 0, Boolean, false),
    (
        "transaction_isolation",
        MYSQL,
        0,
        Text("READ-UNCOMMITTED READ-COMMITTED REPEATABLE-READ SERIALIZABLE"),
        true,
    ),
    ("wait_timeout", MYSQL, 0, Integer(1, 31536000), false),
];
