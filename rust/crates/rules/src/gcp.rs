//! Startup decisions for the standalone synthetic GCP project.
pub mod alloydb;
pub mod appengine;
#[path = "gcp/appengine/locations.rs"]
pub mod appengine_locations;
pub mod bigquery;
pub mod bigtable;
pub mod catalog;
pub mod cloudfunctions;
pub mod cloudscheduler;
pub mod cloudsql;
pub mod cloudtasks;
pub mod dataflow;
pub mod dns;
pub mod earthengine;
pub mod errorreporting;
pub mod eventarc;
pub mod licensemanager;
pub mod profiler;
pub mod pubsub;
pub mod rest;
pub mod retry;
#[path = "gcp/cloudscheduler/locations.rs"]
pub mod scheduler_locations;
pub mod storage;
pub mod telcoautomation;
pub mod trace;
pub mod universalledger;
pub mod workflows;
pub const ENVIRONMENT: &str = "local";
pub const PROJECT: &str = "tenkacloud-local";
pub const NUMBER: &str = "100000000001";
pub const OWNER: &str = "simulator-admin";
pub const DNS_KEY_BYTES: usize = 32;

type Check<T = ()> = Result<T, &'static str>;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Binding {
    Keep,
    Create,
}

#[derive(Clone, Copy)]
pub enum Service {
    Trace,
    Profiler,
    ErrorReporting,
    Dns,
}

pub fn owner(service: Service, saved: &str) -> Check {
    if saved == OWNER {
        return Ok(());
    }
    Err(match service {
        Service::Trace => "Cloud Trace stored project owner differs from configuration",
        Service::Profiler => "Cloud Profiler stored project owner differs from configuration",
        Service::ErrorReporting => {
            "Error Reporting stored project owner does not match configuration"
        }
        Service::Dns => "Cloud DNS project owner migration is unsupported",
    })
}

pub fn project(number: &str) -> Check {
    if number != NUMBER {
        return Err("persisted synthetic project binding differs from configuration");
    }
    Ok(())
}

pub fn bucket_owners(foreign: bool) -> Check {
    if foreign {
        return Err("persisted bucket owner is not a configured synthetic project");
    }
    Ok(())
}

pub fn parents(orphaned: bool) -> Check {
    if orphaned {
        return Err("invalid persisted GCP Storage parent graph");
    }
    Ok(())
}

pub fn generation(saved: Option<i64>) -> Check<i64> {
    saved
        .filter(|v| *v >= 0)
        .ok_or("invalid persisted generation sequence")
}

pub struct Usage {
    pub buckets: i64,
    pub objects: i64,
    /// Includes UTF-8 metadata bytes.
    pub bytes: i64,
    /// Only the payload counts toward the per-object limit.
    pub largest: i64,
    pub max_generation: i64,
}

pub fn storage_budget(usage: &Usage, generation: i64) -> Check {
    if usage.buckets > 100
        || usage.objects > 10_000
        || usage.bytes > 64 << 20
        || usage.largest > 1 << 20
        || usage.max_generation > generation
    {
        return Err("persisted GCP Storage state exceeds configured budgets or sequence");
    }
    Ok(())
}

pub fn storage_owner(project: &str, owner: &str) -> Check {
    if project != PROJECT || owner != OWNER {
        return Err("immutable synthetic project owner cannot be removed or changed");
    }
    Ok(())
}

pub fn storage_binding(bound: bool, buckets: i64) -> Check<Binding> {
    match (bound, buckets) {
        (true, _) => Ok(Binding::Keep),
        (false, 0) => Ok(Binding::Create),
        _ => Err("refusing adoption of preexisting unbound synthetic project buckets"),
    }
}

pub fn dns_binding(saved: Option<&str>) -> Check<Binding> {
    if let Some(saved) = saved {
        owner(Service::Dns, saved)?;
        Ok(Binding::Keep)
    } else {
        Ok(Binding::Create)
    }
}

pub fn dns_capacity(projects: i64) -> Check {
    if projects >= 64 {
        return Err("The finite local Cloud DNS storage budget is exhausted.");
    }
    Ok(())
}

pub fn dns_authority(size: i64) -> Check {
    if size != DNS_KEY_BYTES as i64 {
        return Err("invalid persisted Cloud DNS token authority");
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn existing_data_needs_its_original_owner_and_monotonic_generation() {
        assert_eq!(storage_binding(false, 0), Ok(Binding::Create));
        assert!(storage_binding(false, 1).is_err());
        assert!(storage_owner(PROJECT, "other").is_err());
        let mut usage = Usage {
            buckets: 100,
            objects: 10_000,
            bytes: 64 << 20,
            largest: 1 << 20,
            max_generation: 8,
        };
        assert!(storage_budget(&usage, 8).is_ok());
        assert!(storage_budget(&usage, 7).is_err());
        usage.bytes += 1;
        assert!(storage_budget(&usage, 8).is_err());
    }
}
