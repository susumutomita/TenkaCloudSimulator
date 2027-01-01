//! Read-only directories of published facts. Nothing of them is stored.
use crate::catalog::{Map, Result, call::Call, internal, invalid, missing, read, spec::Kind};
use crate::{OWNER, PROJECT};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use regex::Regex;
use serde_json::{Value, json};
use sha2::Sha256;
use std::sync::{LazyLock, OnceLock};
use tenka_sim_rules::gcp::catalog as rules;

/// The token of a page belongs to this process and to the exact query. The
/// directories are short, so trying every place also refuses a token that was
/// given for another path, page size or filter.
fn cursor(call: &Call<'_>, place: usize, size: i64, selector: &str) -> Result<String> {
    static KEY: OnceLock<[u8; 32]> = OnceLock::new();
    let key = match KEY.get() {
        Some(key) => key,
        None => {
            let mut key = [0; 32];
            call.host.random(&mut key).map_err(|_| internal())?;
            KEY.get_or_init(|| key)
        }
    };
    let mut mac = Hmac::<Sha256>::new_from_slice(key).map_err(|_| internal())?;
    let api = &call.service.api.key;
    let text = format!(
        "{OWNER}\0{PROJECT}\0{api}\0{}\0{size}\0{selector}\0{place}",
        call.path
    );
    mac.update(text.as_bytes());
    Ok(URL_SAFE_NO_PAD.encode(mac.finalize().into_bytes()))
}

fn page(
    call: &Call<'_>,
    mut rows: Vec<Value>,
    size: i64,
    selector: &str,
) -> Result<(Vec<Value>, Option<String>)> {
    let mut start = 0;
    if call.params.contains_key("pageToken") {
        let token = call.text("pageToken");
        for place in 1..rows.len() {
            if cursor(call, place, size, selector)? == token {
                start = place;
            }
        }
        if start == 0 {
            return Err(invalid("Invalid or stale location page token."));
        }
    }
    let end = rows.len().min(start + size as usize);
    let next = (end < rows.len())
        .then(|| cursor(call, end, size, selector))
        .transpose()?;
    Ok((rows.drain(start..end).collect(), next))
}

fn size(call: &Call<'_>, field: &str, default: i64, most: i64) -> Result<i64> {
    match call
        .params
        .get(field)
        .and_then(Value::as_i64)
        .unwrap_or_default()
    {
        0 => Ok(default),
        n if (1..=most).contains(&n) => Ok(n),
        _ => Err(invalid(format!("{field} must be between 0 and {most}."))),
    }
}

/// A zone or a region has no entry here without its territory.
fn territory(region: &str) -> Option<&'static str> {
    Some(match region {
        "asia-northeast1" => "JP",
        "europe-west1" => "BE",
        "us-central1" | "us-east1" | "us-west1" => "US",
        _ => return None,
    })
}

/// The comparisons of a filter, as a part of the documented syntax.
/// <https://docs.cloud.google.com/location-finder/docs/syntax>
fn filter(call: &Call<'_>, text: &str) -> Result<Map> {
    static TERM: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r#"^([a-z_]+)\s*=\s*("[a-zA-Z0-9_./:-]+"|[A-Z_]+)(?:\s+|$)"#)
            .expect("fixed pattern")
    });
    static PARENT: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new("^projects/[a-z0-9-]+/locations/global/cloudLocations/[a-z0-9-]+$")
            .expect("fixed pattern")
    });
    if text.len() > 1024 {
        return Err(invalid("The location filter exceeds 1024 bytes."));
    }
    let mut terms = Map::new();
    let mut rest = text.trim();
    while !rest.is_empty() {
        if !terms.is_empty() {
            rest = rest.strip_prefix("AND ").unwrap_or(rest).trim();
        }
        let found = TERM
            .captures(rest)
            .ok_or_else(|| invalid("Expected equality comparisons separated by spaces or AND."))?;
        let (whole, [name, value]) = found.extract();
        let value = value.trim_matches('"');
        let (field, valid) = match name {
            "territory_code" => (
                "territoryCode",
                value.len() == 2 && value.bytes().all(|b| b.is_ascii_uppercase()),
            ),
            "containing_cloud_location" => ("containingCloudLocation", PARENT.is_match(value)),
            "cloud_location_type" => ("cloudLocationType", true),
            "cloud_provider" => ("cloudProvider", true),
            _ => ("", false),
        };
        let listed = call
            .service
            .schema("CloudLocation")
            .and_then(|schema| schema.property(field))
            .is_some_and(|p| p.values.is_empty() || p.values.iter().any(|v| v == value));
        if !valid || !listed || terms.contains_key(field) {
            return Err(invalid(format!(
                "Unknown, invalid or repeated cloud location filter {name:?}."
            )));
        }
        terms.insert(field.into(), value.into());
        rest = &rest[whole.len()..];
    }
    Ok(terms)
}

/// The regions of the simulator and their zones.
pub(super) fn cloud_locations(call: &Call<'_>) -> Result<Value> {
    let text = call.text("filter");
    let terms = filter(call, text)?;
    let prefix = format!("{}/cloudLocations/gcp-", call.root());
    let mut regions = rules::LOCATIONS;
    regions.sort_unstable();
    let zones: Vec<String> = rules::zones().collect();
    let mut rows = Vec::new();
    for region in regions {
        let Some(territory) = territory(region) else {
            continue;
        };
        let row = |name: &str| {
            json!({
                "name": format!("{prefix}{name}"), "displayName": name,
                "territoryCode": territory, "cloudProvider": "CLOUD_PROVIDER_GCP",
                "cloudLocationType": "CLOUD_LOCATION_TYPE_REGION",
            })
        };
        rows.push(row(region));
        for zone in &zones {
            if rules::region_of(zone) == Some(region) {
                let mut row = row(zone);
                row["cloudLocationType"] = "CLOUD_LOCATION_TYPE_ZONE".into();
                row["containingCloudLocation"] = format!("{prefix}{region}").into();
                rows.push(row);
            }
        }
    }
    if call.bound.kind == Kind::Get {
        return rows
            .into_iter()
            .find(|row| row["name"] == call.path)
            .ok_or_else(|| missing("Cloud location not found in the local directory."));
    }
    rows.retain(|row| terms.iter().all(|(field, value)| row[field] == *value));
    let size = size(call, "pageSize", rules::PAGE, i64::from(i32::MAX))?;
    let (rows, next) = page(call, rows, size, text)?;
    let mut out = json!({"cloudLocations": rows});
    if let Some(next) = next {
        out["nextPageToken"] = next.into();
    }
    Ok(out)
}

/// Selected facts of Google's colocation and cross-cloud location tables of
/// 2026-11-10. `docs/gcp-interconnect-locations.md` names the sources.
const DEDICATED: [(&str, &str, &str); 6] = [
    ("jnb-zone1-850", "Johannesburg", "zone1"),
    ("jnb-zone2-850", "Johannesburg", "zone2"),
    ("kix-zone1-1791", "Osaka", "zone1"),
    ("kix-zone2-1791", "Osaka", "zone2"),
    ("nrt-zone1-1893", "Tokyo", "zone1"),
    ("nrt-zone2-1893", "Tokyo", "zone2"),
];
const REMOTE: [(&str, &str, &str); 4] = [
    ("aws-eqos1", "Osaka", "Amazon Web Services"),
    ("aws-tejb1", "Johannesburg", "Amazon Web Services"),
    ("azure-equinix-osaka-os1", "Osaka", "Microsoft Azure"),
    ("azure-equinix-tokyo-ty4", "Tokyo", "Microsoft Azure"),
];

pub(super) fn interconnect(call: &Call<'_>) -> Result<Value> {
    let c = call.collection()?;
    let schema = call.service.schema(&c.schema).ok_or_else(internal)?;
    let root = call.link(&call.root());
    let row = |(name, city, fact): &(&str, &str, &str), remote: bool| {
        let mut row = Map::new();
        read::defaults(schema, &mut row);
        row.insert("name".into(), (*name).into());
        row.insert("city".into(), (*city).into());
        row.insert("selfLink".into(), format!("{root}/{}/{name}", c.id).into());
        if remote {
            // A partner's place connects to the places of the same city.
            let peers: Vec<Value> = DEDICATED
                .iter()
                .filter(|(_, other, _)| other == city)
                .map(|(peer, ..)| {
                    json!({"interconnectLocation": format!("{root}/interconnectLocations/{peer}")})
                })
                .collect();
            row.insert("remoteService".into(), (*fact).into());
            row.insert("permittedConnections".into(), peers.into());
        } else {
            row.insert("availabilityZone".into(), (*fact).into());
        }
        Value::Object(row)
    };
    let rows: Vec<Value> = if c.id == "interconnectRemoteLocations" {
        REMOTE.iter().map(|facts| row(facts, true)).collect()
    } else {
        DEDICATED.iter().map(|facts| row(facts, false)).collect()
    };
    if call.bound.kind == Kind::Get {
        let name = call.path.rsplit('/').next().unwrap_or_default();
        if !rules::resource_id(name) {
            return Err(invalid("Invalid location resource name."));
        }
        return rows
            .into_iter()
            .find(|row| row["name"] == name)
            .ok_or_else(|| missing("Location not found in the published local directory."));
    }
    let size = size(call, "maxResults", rules::NAME_PAGE, rules::NAME_PAGE)?;
    let order = call.text("orderBy");
    if !matches!(order, "" | "name") {
        return Err(invalid(
            "Only name ordering is supported for this directory.",
        ));
    }
    let (rows, next) = page(call, rows, size, order)?;
    call.answer_list(&c.schema, rows, next)
}

/// The locations of Managed Lustre are zones.
pub(super) fn zones(call: &Call<'_>) -> Result<Value> {
    let closed = &call.service.api.unavailable;
    let zones: Vec<String> = rules::zones()
        .filter(|zone| !closed.contains(zone))
        .collect();
    let document = |zone: &str| {
        json!({
            "name": format!("projects/{PROJECT}/locations/{zone}"), "locationId": zone,
            "labels": {"cloud.googleapis.com/region": rules::region_of(zone)},
        })
    };
    if call.bound.kind == Kind::Get {
        if !zones.contains(&call.location) {
            return Err(missing(format!(
                "Location '{}' was not found.",
                call.location
            )));
        }
        return Ok(document(&call.location));
    }
    let page = call.page(&call.path, "locations")?;
    let rows = zones
        .iter()
        .zip(1i64..)
        .filter(|(_, place)| *place > page.after)
        .map(|(zone, place)| (place, document(zone)))
        .collect();
    let (rows, next) = page.take(Some(page.size), rows);
    let mut out = json!({"locations": rows});
    if let Some(next) = next {
        out["nextPageToken"] = next.into();
    }
    Ok(out)
}
