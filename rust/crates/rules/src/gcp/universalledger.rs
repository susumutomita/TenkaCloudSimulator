//! Static Universal Ledger inventory after the adapter checks the owner,
//! project, enabled state and request options. Pass the canonical project ID.
use alloc::{format, string::String};
use serde::Serialize;

const LOCATION: &str = "us-central1";
const ENDPOINT: &str = "local-testing";

#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Location {
    pub name: String,
    pub location_id: &'static str,
    pub display_name: &'static str,
}

#[derive(Debug, PartialEq, Eq, Serialize)]
pub struct Endpoint {
    pub name: String,
}

#[derive(Debug, PartialEq, Eq, Serialize)]
#[serde(untagged)]
pub enum Inventory {
    Locations { locations: [Location; 1] },
    Location(Location),
    Endpoints { endpoints: [Endpoint; 1] },
    Endpoint(Endpoint),
}

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    NotFound,
    InvalidBody,
}

/// Accept only the four GET resource shapes, after project routing.
/// A supplied ID is the escaped path segment, including an empty segment.
pub enum Read<'a> {
    Locations,
    Location(&'a str),
    Endpoints(&'a str),
    Endpoint(&'a str, &'a str),
}

pub fn inventory(project: &str, read: Read<'_>, body: &str) -> Result<Inventory, Error> {
    match read {
        Read::Locations
        | Read::Location(LOCATION)
        | Read::Endpoints(LOCATION)
        | Read::Endpoint(LOCATION, ENDPOINT) => {}
        _ => return Err(Error::NotFound),
    }
    if !matches!(body.trim(), "" | "{}") {
        return Err(Error::InvalidBody);
    }
    let name = format!("projects/{project}/locations/{LOCATION}");
    let location = || Location {
        name: name.clone(),
        location_id: LOCATION,
        display_name: "Iowa",
    };
    let endpoint = || Endpoint {
        name: format!("{name}/endpoints/{ENDPOINT}"),
    };
    Ok(match read {
        Read::Locations => Inventory::Locations {
            locations: [location()],
        },
        Read::Location(_) => Inventory::Location(location()),
        Read::Endpoints(_) => Inventory::Endpoints {
            endpoints: [endpoint()],
        },
        Read::Endpoint(_, _) => Inventory::Endpoint(endpoint()),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn singleton_inventory_and_request_errors() {
        let get = |read| inventory("demo", read, " {} ");
        let location = Location {
            name: "projects/demo/locations/us-central1".into(),
            location_id: "us-central1",
            display_name: "Iowa",
        };
        let endpoint = Endpoint {
            name: "projects/demo/locations/us-central1/endpoints/local-testing".into(),
        };
        assert_eq!(
            get(Read::Location(LOCATION)),
            Ok(Inventory::Location(location))
        );
        assert_eq!(
            get(Read::Endpoint(LOCATION, ENDPOINT)),
            Ok(Inventory::Endpoint(endpoint))
        );
        assert!(matches!(
            get(Read::Locations),
            Ok(Inventory::Locations { .. })
        ));
        assert!(matches!(
            get(Read::Endpoints(LOCATION)),
            Ok(Inventory::Endpoints { .. })
        ));
        assert_eq!(get(Read::Location("")), Err(Error::NotFound));
        assert_eq!(get(Read::Endpoint(LOCATION, "other")), Err(Error::NotFound));
        assert_eq!(
            inventory("demo", Read::Locations, "{ }"),
            Err(Error::InvalidBody)
        );
    }
}
