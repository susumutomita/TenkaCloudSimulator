//! The versions and machine types of the Cloud SQL documentation of 2026-12-22.

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Engine {
    Mysql,
    Postgres,
}

#[derive(Debug)]
pub struct Version {
    pub name: &'static str,
    pub engine: Engine,
    /// The Enterprise Plus edition has it.
    pub plus: bool,
    /// And it is the edition of a request that names none.
    pub plus_default: bool,
}

const fn mysql(name: &'static str, plus: bool, plus_default: bool) -> Version {
    Version {
        name,
        engine: Engine::Mysql,
        plus,
        plus_default,
    }
}
const fn postgres(name: &'static str, plus: bool, plus_default: bool) -> Version {
    Version {
        name,
        engine: Engine::Postgres,
        plus,
        plus_default,
    }
}

/// In the order of their releases, which the flags count on.
pub const MYSQL: &[Version] = &[
    mysql("MYSQL_5_6", false, false),
    mysql("MYSQL_5_7", false, false),
    mysql("MYSQL_8_0", true, false),
    mysql("MYSQL_8_4", true, true),
    mysql("MYSQL_9_7", true, true),
];
pub const POSTGRES: &[Version] = &[
    postgres("POSTGRES_9_6", false, false),
    postgres("POSTGRES_10", false, false),
    postgres("POSTGRES_11", false, false),
    postgres("POSTGRES_12", true, false),
    postgres("POSTGRES_13", true, false),
    postgres("POSTGRES_14", true, false),
    postgres("POSTGRES_15", true, false),
    postgres("POSTGRES_16", true, true),
    postgres("POSTGRES_17", true, true),
    postgres("POSTGRES_18", true, true),
];

pub fn version(name: &str) -> Option<&'static Version> {
    MYSQL.iter().chain(POSTGRES).find(|v| v.name == name)
}

pub const ENTERPRISE: &str = "ENTERPRISE";
pub const ENTERPRISE_PLUS: &str = "ENTERPRISE_PLUS";

/// A predefined machine type. Its disk, in GB, is the largest documented one
/// with SSD storage.
pub struct Tier {
    pub name: &'static str,
    pub edition: &'static str,
    pub memory: i64,
    pub disk: i64,
}

const DEDICATED: i64 = 64 << 10;

const fn shared(name: &'static str, memory: i64) -> Tier {
    Tier {
        name,
        edition: ENTERPRISE,
        memory,
        disk: 3054,
    }
}
const fn optimized(name: &'static str, gigabytes: i64) -> Tier {
    Tier {
        name,
        edition: ENTERPRISE_PLUS,
        memory: gigabytes << 30,
        disk: DEDICATED,
    }
}

/// They exist in every region of the simulator.
pub const TIERS: &[Tier] = &[
    shared("db-f1-micro", 614 << 20),
    shared("db-g1-small", (17 << 30) / 10),
    optimized("db-perf-optimized-N-2", 16),
    optimized("db-perf-optimized-N-4", 32),
    optimized("db-perf-optimized-N-8", 64),
    optimized("db-perf-optimized-N-16", 128),
    optimized("db-perf-optimized-N-32", 256),
    optimized("db-perf-optimized-N-48", 384),
    optimized("db-perf-optimized-N-64", 512),
    optimized("db-perf-optimized-N-80", 640),
    optimized("db-perf-optimized-N-96", 768),
    optimized("db-perf-optimized-N-128", 864),
];

/// The largest disk in GB of a machine type, None if the edition does not have it.
pub fn largest_disk(name: &str, edition: &str) -> Option<i64> {
    let predefined = TIERS
        .iter()
        .find(|t| t.name == name && t.edition == edition)
        .map(|t| t.disk);
    predefined.or_else(|| (edition == ENTERPRISE && is_custom(name)).then_some(DEDICATED))
}

/// db-custom-CPUS-MEMORY has 1 or an even number up to 96 of vCPUs with 0.9 to
/// 6.5 GB each, in steps of 256 MB from 3.75 GB.
fn is_custom(name: &str) -> bool {
    let number = |text: &str, least: usize, most: usize| {
        let fits = (least..=most).contains(&text.len())
            && !text.starts_with('0')
            && text.bytes().all(|b| b.is_ascii_digit());
        fits.then(|| text.parse::<u32>().ok()).flatten()
    };
    let size = name
        .strip_prefix("db-custom-")
        .and_then(|size| size.split_once('-'))
        .and_then(|(cpus, memory)| Some((number(cpus, 1, 2)?, number(memory, 4, 6)?)));
    size.is_some_and(|(cpus, memory)| {
        (cpus == 1 || cpus % 2 == 0)
            && cpus <= 96
            && memory % 256 == 0
            && memory >= 3840
            && ((cpus * 9) << 10..=(cpus * 65) << 10).contains(&(memory * 10))
    })
}
