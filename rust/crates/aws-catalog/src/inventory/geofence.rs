//! Local circle definitions. No positions, evaluation, events or consumers.
use super::*;
use crate::{mutation, references::Error};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Transaction, params};

pub(crate) const HOOKS: &[Attachment] = &[
    ("location.PutGeofence.handle", Hook::Handle(serve)),
    ("location.BatchPutGeofence.handle", Hook::Handle(serve)),
    ("location.GetGeofence.handle", Hook::Handle(serve)),
    ("location.ListGeofences.handle", Hook::Handle(serve)),
    ("location.BatchDeleteGeofence.handle", Hook::Handle(serve)),
];

fn invalid(message: impl Into<String>) -> Failure {
    attach::fault("validation", "ValidationException", message)
}

fn missing(message: impl Into<String>) -> Failure {
    attach::fault("notfound", "ResourceNotFoundException", message)
}

fn validate(geometry: &Value, at: &str) -> std::result::Result<(), Failure> {
    if geometry.as_object().is_none_or(|object| object.len() != 1) {
        return Err(invalid(format!(
            "{at} must specify exactly one of Polygon, Circle, Geobuf and MultiPolygon."
        )));
    }
    if geometry.get("Geobuf").is_some() {
        return Err(invalid(format!(
            "{at}.Geobuf: this simulator does not decode Geobuf geometries; send Polygon or MultiPolygon."
        )));
    }
    let Some(circle) = geometry.get("Circle") else {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Only circle definitions are supported locally.",
        ));
    };
    let Some([x, y]) = circle["Center"].as_array().map(Vec::as_slice) else {
        return Err(invalid(format!(
            "{at}.Circle.Center must be a [longitude, latitude] pair."
        )));
    };
    if !x.as_f64().is_some_and(|v| (-180.0..=180.0).contains(&v))
        || !y.as_f64().is_some_and(|v| (-90.0..=90.0).contains(&v))
    {
        return Err(invalid(format!(
            "{at}.Circle.Center must hold a longitude between -180 and 180 and a latitude between -90 and 90."
        )));
    }
    if !circle["Radius"]
        .as_f64()
        .is_some_and(|r| r > 0.0 && r <= 100_000.0)
    {
        return Err(invalid(format!(
            "{at}.Circle.Radius must be greater than zero and no larger than 100,000 meters."
        )));
    }
    Ok(())
}

fn encoded(value: &Value) -> Result<String> {
    let raw = Raw::Object(attach::document(value)?);
    String::from_utf8(crate::raw::encode(&raw).map_err(Failure::from)?)
        .map_err(|_| crate::authorize::internal().into())
}

fn put(tx: &Transaction<'_>, arn: &str, entry: &Value, now: i64) -> Result<Value> {
    let id = entry["GeofenceId"]
        .as_str()
        .ok_or_else(crate::authorize::internal)?;
    let geometry = encoded(&entry["Geometry"])?;
    let properties = encoded(entry.get("GeofenceProperties").unwrap_or(&json!({})))?;
    let (created, count, used): (Option<i64>, i64, i64) = tx.query_row(
        "SELECT (SELECT created FROM aws_location_geofences WHERE collection=?1 AND id=?2),
         (SELECT count(*) FROM aws_location_geofences WHERE collection=?1),
         (SELECT coalesce(sum(length(geometry)+length(properties)),0) FROM aws_location_geofences
          WHERE NOT (collection=?1 AND id=?2))",
        [arn, id],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
    )?;
    if created.is_none() && count >= 50_000 {
        return Err(invalid("A geofence collection holds at most 50000 geofences.").into());
    }
    if used + (geometry.len() + properties.len()) as i64 > 16 << 20 {
        return Err(invalid(
            "The simulator keeps at most 16 MiB of geofence geometry and properties per team.",
        )
        .into());
    }
    let created = created.unwrap_or(now);
    tx.execute(
        "INSERT INTO aws_location_geofences(collection,id,geometry,properties,created,updated)
        VALUES(?,?,?,?,?,?) ON CONFLICT(collection,id) DO UPDATE SET
        geometry=excluded.geometry,properties=excluded.properties,updated=excluded.updated",
        params![arn, id, geometry, properties, created, now],
    )?;
    Ok(json!({"GeofenceId":id,"CreateTime":timestamp(created)?,"UpdateTime":timestamp(now)?}))
}

fn view(row: &rusqlite::Row<'_>) -> Result<Value> {
    let decode = |i| -> Result<Value> {
        serde_json::from_str(&row.get::<_, String>(i)?)
            .map_err(|_| store::Error::Invalid("stored geofence JSON").into())
    };
    let properties = decode(2)?;
    let mut reply = json!({"GeofenceId":row.get::<_,String>(0)?,"Status":"ACTIVE",
        "Geometry":decode(1)?,"CreateTime":timestamp(row.get(3)?)?,"UpdateTime":timestamp(row.get(4)?)?});
    if properties.as_object().is_some_and(|p| !p.is_empty()) {
        reply["GeofenceProperties"] = properties;
    }
    Ok(reply)
}

fn batch_error(id: &str, code: &str, message: &str) -> Value {
    json!({"GeofenceId":id,"Error":{"Code":code,"Message":message}})
}

fn serve(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let data = attach::plain(q.input)?;
    let name = text(q.input, "CollectionName");
    let arn = attach::arn(q, "geofenceCollection", name)?;
    let op = q.call.name;
    if op == "PutGeofence" {
        validate(&data["Geometry"], "Geometry")?;
    }
    q.auth.authorize(&arn)?;
    let prefix = format!("{op}\0{arn}\0");
    let after = if let Some(token) = data["NextToken"].as_str() {
        URL_SAFE_NO_PAD
            .decode(token)
            .ok()
            .and_then(|bytes| String::from_utf8(bytes).ok())
            .and_then(|s| {
                s.strip_prefix(&prefix)
                    .filter(|v| !v.is_empty())
                    .map(str::to_owned)
            })
            .ok_or_else(|| invalid("The NextToken does not belong to this request."))?
    } else {
        String::new()
    };
    let now = (q.env.now.unix_timestamp_nanos().div_euclid(1_000_000)) as i64;
    let tx = mutation::begin(q.call.request, q.db)?;
    let stored: Option<String> = tx.query_row(
        "SELECT arn FROM aws_catalog_resources
        WHERE service='location' AND region=? AND kind='geofenceCollection' AND parent='' AND name=?",
        [&q.call.region, name],
        |r| r.get(0),
    ).optional()?;
    if stored.as_deref() != Some(arn.as_str()) {
        return Err(missing(format!("Geofence collection {name} does not exist.")).into());
    }
    let reply = match op {
        "PutGeofence" => put(&tx, &arn, &data, now)?,
        "BatchPutGeofence" => {
            let mut successes = vec![];
            let mut errors = vec![];
            for (i, e) in data["Entries"]
                .as_array()
                .ok_or_else(crate::authorize::internal)?
                .iter()
                .enumerate()
            {
                let result = validate(&e["Geometry"], &format!("Entries[{i}].Geometry"))
                    .map_err(Error::from)
                    .and_then(|_| put(&tx, &arn, e, now));
                match result {
                    Ok(v) => successes.push(v),
                    Err(Error::Modeled(f)) if f.fault.kind == "validation" => {
                        errors.push(batch_error(
                            e["GeofenceId"].as_str().unwrap_or_default(),
                            "ValidationError",
                            &f.fault.message,
                        ))
                    }
                    Err(e) => return Err(e),
                }
            }
            json!({"Successes":successes,"Errors":errors})
        }
        "BatchDeleteGeofence" => {
            let mut errors = vec![];
            for value in data["GeofenceIds"]
                .as_array()
                .ok_or_else(crate::authorize::internal)?
            {
                let id = value.as_str().ok_or_else(crate::authorize::internal)?;
                if tx.execute(
                    "DELETE FROM aws_location_geofences WHERE collection=? AND id=?",
                    [&arn, id],
                )? == 0
                {
                    errors.push(batch_error(
                        id,
                        "ResourceNotFoundError",
                        &format!("Geofence {id} does not exist."),
                    ));
                }
            }
            json!({"Errors":errors})
        }
        "GetGeofence" => {
            let id = text(q.input, "GeofenceId");
            let mut stmt = tx.prepare(
                "SELECT id,geometry,properties,created,updated
                 FROM aws_location_geofences WHERE collection=? AND id=?",
            )?;
            let mut rows = stmt.query([&arn, id])?;
            view(rows.next()?.ok_or_else(|| {
                missing(format!(
                    "Geofence {id} does not exist in geofence collection {name}."
                ))
            })?)?
        }
        "ListGeofences" => {
            let limit = match input.get("MaxResults") {
                Some(Canonical::Integer(n)) => *n,
                _ => 100,
            };
            let mut stmt = tx.prepare(
                "SELECT id,geometry,properties,created,updated
                 FROM aws_location_geofences WHERE collection=? AND id>? ORDER BY id LIMIT ?",
            )?;
            let mut rows = stmt.query(params![arn, after, limit + 1])?;
            let mut entries = Vec::<Value>::new();
            let mut output = json!({});
            while let Some(row) = rows.next()? {
                if entries.len() == limit as usize {
                    let last = entries
                        .last()
                        .and_then(|e| e["GeofenceId"].as_str())
                        .ok_or_else(crate::authorize::internal)?;
                    output["NextToken"] = json!(URL_SAFE_NO_PAD.encode(format!("{prefix}{last}")));
                    break;
                }
                entries.push(view(row)?);
            }
            output["Entries"] = Value::Array(entries);
            output
        }
        _ => return Err(crate::authorize::internal().into()),
    };
    let output = attach::output(q, attach::document(&reply)?)?;
    mutation::commit(q.call.request, tx)?;
    Ok(output)
}
