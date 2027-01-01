//! Vehicle telemetry. In AWS the Edge Agent of a vehicle decodes signals,
//! applies the campaigns of the vehicle and sends what they collect. Here the
//! operator supplies decoded samples, the campaigns apply to them, and only
//! the rows that reach the destinations of a campaign stay.
use super::{
    Fields, Raw, Row, by_arn, campaigns, decoders, invalid, items, load, nodes, telemetry, text,
    word,
};
use flate2::{Compression, write::GzEncoder};
use http::StatusCode;
use rusqlite::{Connection, Transaction};
use serde::Serialize;
use std::{
    collections::{BTreeMap, BTreeSet},
    io::Write,
};
use telemetry::{Campaign, Reading, Unusable};
use tenka_sim_aws_catalog::{
    attach,
    control::{self, Body, Desk, Stop, list, members, quote, refused},
    raw,
    references::{Error, Result},
    store::{self, read},
    value::Failure,
};

const MAX_SAMPLES: usize = 1000;
// It never repeats the condition, which the official model marks as sensitive.
const CONDITION: &str = "The simulator does not evaluate the campaign's condition. It supports $variable.`<signal>` of numeric and Boolean signals of the signal catalog, decimal numbers, true, false, parentheses and the operators + - * / < <= > >= == != && || !.";

struct Fixture {
    region: String,
    vehicle: String,
    samples: Vec<Sample>,
}
/// The value that a signal had at a time.
struct Sample {
    signal: String,
    at: i64,
    value: Raw,
}

fn sample(value: &Raw) -> Option<Sample> {
    let sample = members(value, &["signal", "timeMs", "value"])?;
    Some(Sample {
        signal: control::text(sample.get("signal"))?,
        at: control::whole(sample.get("timeMs"))?,
        value: sample.get("value").map_or(Raw::Null, |v| (*v).clone()),
    })
}
fn fixture(value: &Raw) -> Option<Fixture> {
    let fixture = members(value, &["region", "vehicleName", "samples"])?;
    let samples = list(fixture.get("samples"))?.iter().map(sample);
    Some(Fixture {
        region: control::text(fixture.get("region"))?,
        vehicle: control::text(fixture.get("vehicleName"))?,
        samples: samples.collect::<Option<_>>()?,
    })
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Ingestion {
    vehicle_name: String,
    campaigns: Vec<Collection>,
}
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Collection {
    campaign_name: String,
    status: String,
    events: usize,
    collected_rows: usize,
    #[serde(skip_serializing_if = "String::is_empty")]
    reason: String,
    deliveries: Vec<Delivery>,
}
/// The rows that a destination holds after the delivery, and why the others
/// are missing.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Delivery {
    destination: String,
    delivered_rows: usize,
    #[serde(skip_serializing_if = "String::is_empty")]
    reason: String,
}

/// An event with its identifier.
type Event = (String, Vec<Reading>);

struct Vehicle {
    row: Row,
    data_types: BTreeMap<String, String>,
    decoded: BTreeSet<String>,
}
impl Vehicle {
    fn load(db: &Connection, region: &str, name: &str) -> std::result::Result<Self, Stop> {
        let row = load(db, region, "vehicle", name).map_err(|error| match error {
            Error::Modeled(failure) if failure.fault.kind == "notfound" => {
                refused(StatusCode::NOT_FOUND, failure.fault.message)
            }
            _ => Stop::Internal,
        })?;
        let (data_types, decoded) = Self::signals(db, &row).map_err(|_| Stop::Internal)?;
        Ok(Self {
            row,
            data_types,
            decoded,
        })
    }

    fn signals(db: &Connection, row: &Row) -> Result<(BTreeMap<String, String>, BTreeSet<String>)> {
        let named = |row: &Row, kind: &str| {
            by_arn(
                db,
                &row.region,
                kind,
                text(&row.document, &format!("{kind}Arn")),
            )
        };
        let catalog = named(&named(row, "modelManifest")?, "signalCatalog")?;
        let nodes = nodes::of_catalog(db, &catalog.id)?.into_iter();
        let data_types = nodes.map(|node| {
            let data_type = text(&node.body, "dataType").into();
            (node.fqn, data_type)
        });
        let manifest = named(row, "decoderManifest")?;
        Ok((data_types.collect(), decoders::decoded(db, &manifest.id)?))
    }

    fn data_type(&self, signal: &str) -> &str {
        self.data_types.get(signal).map_or("", String::as_str)
    }

    /// Every sample as a reading, in the order of time.
    fn readings(&self, samples: &[Sample], now: i64) -> std::result::Result<Vec<Reading>, String> {
        let mut seen = BTreeSet::new();
        let mut readings = Vec::with_capacity(samples.len());
        for (index, sample) in samples.iter().enumerate() {
            let signal = sample.signal.as_str();
            if !self.decoded.contains(signal) {
                return Err(format!(
                    "Sample {index}: the vehicle's decoder manifest does not decode the signal {}.",
                    quote(signal)
                ));
            }
            if !(0..=now).contains(&sample.at) {
                return Err(format!(
                    "Sample {index}: timeMs must be milliseconds since the epoch and not in the future."
                ));
            }
            let data_type = self.data_type(signal);
            let reading = telemetry::reading(signal, sample.at, data_type, &sample.value);
            let Some(reading) = reading else {
                return Err(format!(
                    "Sample {index}: the value is not a scalar of the signal's data type {data_type}, or the simulator does not collect that type."
                ));
            };
            if !seen.insert((sample.at, signal)) {
                return Err(format!(
                    "Sample {index}: the signal {signal} already has a value at that time."
                ));
            }
            readings.push(reading);
        }
        readings.sort_by_key(|reading| reading.at);
        Ok(readings)
    }
}

pub(super) fn ingest(desk: &mut Desk<'_>, body: &Body<'_>) -> std::result::Result<Vec<u8>, Stop> {
    let fixture = body.read(fixture)?;
    desk.serves(&fixture.region)?;
    if fixture.samples.is_empty() || fixture.samples.len() > MAX_SAMPLES {
        let message = format!("Supply 1 to {MAX_SAMPLES} samples.");
        return Err(refused(StatusCode::BAD_REQUEST, message));
    }
    let tx = desk.db.unchecked_transaction()?;
    let vehicle = Vehicle::load(&tx, &fixture.region, &fixture.vehicle)?;
    let now = (desk.clock().unix_timestamp_nanos() / 1_000_000) as i64;
    let readings = vehicle
        .readings(&fixture.samples, now)
        .map_err(|message| refused(StatusCode::BAD_REQUEST, message))?;
    let mut collections = Vec::new();
    for campaign in campaigns::of_vehicle(&tx, &vehicle.row)? {
        let run = Run {
            tx: &tx,
            vehicle: &vehicle,
            campaign: &campaign,
        };
        collections.push(run.apply(desk, &readings)?);
    }
    tx.commit()?;
    control::answer(&Ingestion {
        vehicle_name: fixture.vehicle,
        campaigns: collections,
    })
}

/// One campaign applied to the readings of a vehicle.
struct Run<'a, 'd> {
    tx: &'a Transaction<'d>,
    vehicle: &'a Vehicle,
    campaign: &'a Row,
}
impl Run<'_, '_> {
    fn apply(
        &self,
        desk: &mut Desk<'_>,
        readings: &[Reading],
    ) -> std::result::Result<Collection, Stop> {
        let document = &self.campaign.document;
        let mut out = Collection {
            campaign_name: self.campaign.name.clone(),
            status: text(document, "status").into(),
            events: 0,
            collected_rows: 0,
            reason: String::new(),
            deliveries: Vec::new(),
        };
        if out.status != "RUNNING" {
            out.reason = "Only a RUNNING campaign collects data.".into();
            return Ok(out);
        }
        let kinds = |signal: &str| telemetry::kind(self.vehicle.data_type(signal));
        let campaign = match Campaign::read(document, kinds) {
            Ok(campaign) => campaign,
            Err(Unusable::Condition) => {
                out.reason = CONDITION.into();
                return Ok(out);
            }
            Err(Unusable::Corrupt) => return Err(Stop::Internal),
        };
        let mut events = Vec::new();
        for event in campaign.collect(readings) {
            out.collected_rows += event.len();
            events.push((desk.issue("uuid")?, event));
        }
        out.events = events.len();
        if events.is_empty() {
            out.reason = "The campaign collects none of these samples.".into();
            return Ok(out);
        }
        let destinations = items(document, "dataDestinationConfigs");
        if destinations.is_empty() {
            out.reason = "The campaign has no data destination.".into();
        }
        for destination in destinations {
            let Raw::Object(destination) = destination else {
                return Err(Stop::Internal);
            };
            let delivery = match (
                destination.get("s3Config"),
                destination.get("timestreamConfig"),
            ) {
                (Some(Raw::Object(config)), _) => self.object(desk, config, &events),
                (_, Some(Raw::Object(config))) => self.records(desk, config, &events),
                _ => return Err(Stop::Internal),
            };
            out.deliveries.push(delivery?);
        }
        Ok(out)
    }

    /// Write the rows as one object of JSON lines under the documented key.
    fn object(
        &self,
        desk: &mut Desk<'_>,
        config: &Fields,
        events: &[Event],
    ) -> std::result::Result<Delivery, Stop> {
        let arn = text(config, "bucketArn");
        if text(config, "dataFormat") != "JSON" {
            return Ok(missed(
                arn,
                "The simulator writes JSON only; the destination's dataFormat is PARQUET, which is also the default.",
            ));
        }
        let Some(bucket) = arn.strip_prefix("arn:aws:s3:::") else {
            return Ok(missed(
                arn,
                "The bucket is not in the simulator's partition.",
            ));
        };
        let now = desk.clock();
        let prefix = text(config, "prefix");
        let prefix = prefix.strip_suffix('/').unwrap_or(prefix);
        let mut key = format!(
            "{prefix}{}processed-data/year={:04}/month={:02}/day={:02}/hour={:02}/part-0000-{}.json",
            if prefix.is_empty() { "" } else { "/" },
            now.year(),
            u8::from(now.month()),
            now.day(),
            now.hour(),
            desk.issue("uuid")?
        );
        let (mut data, rows) = self.lines(events).map_err(|_| Stop::Internal)?;
        let mut content_type = "application/json";
        // GZIP is the documented default.
        if text(config, "storageCompressionFormat") != "NONE" {
            let mut file = GzEncoder::new(Vec::new(), Compression::default());
            file.write_all(&data).map_err(|_| Stop::Internal)?;
            data = file.finish().map_err(|_| Stop::Internal)?;
            key.push_str(".gz");
            content_type = "application/gzip";
        }
        let region = &self.campaign.region;
        let stored = desk
            .platform
            .store(self.tx, region, bucket, &key, content_type, &data);
        settle(
            arn,
            stored.map_err(Error::from).map(|()| Delivery {
                destination: format!("s3://{bucket}/{key}"),
                delivered_rows: rows,
                reason: String::new(),
            }),
        )
    }

    fn lines(&self, events: &[Event]) -> std::result::Result<(Vec<u8>, usize), raw::Fault> {
        let mut lines = Vec::new();
        let mut rows = 0;
        for (event, readings) in events {
            for reading in readings {
                let value = match reading.kind {
                    "VARCHAR" => Raw::String(reading.text.clone()),
                    "BOOLEAN" => Raw::Bool(reading.text == "true"),
                    _ => Raw::Number(reading.text.clone()),
                };
                let line = Fields::from([
                    ("eventId".into(), Raw::String(event.clone())),
                    (
                        "vehicleName".into(),
                        Raw::String(self.vehicle.row.name.clone()),
                    ),
                    ("name".into(), Raw::String(self.campaign.name.clone())),
                    ("time".into(), Raw::Number(reading.at.to_string())),
                    ("measure_name".into(), Raw::String(reading.signal.clone())),
                    (format!("measure_value_{}", reading.kind), value),
                ]);
                lines.extend(raw::encode(&Raw::Object(line))?);
                lines.push(b'\n');
                rows += 1;
            }
        }
        Ok((lines, rows))
    }

    /// Write the rows to a local Timestream table with the role of the
    /// campaign and the rules of WriteRecords.
    fn records(
        &self,
        desk: &Desk<'_>,
        config: &Fields,
        events: &[Event],
    ) -> std::result::Result<Delivery, Stop> {
        let arn = text(config, "timestreamTableArn");
        let role = text(config, "executionRoleArn");
        settle(arn, self.write(desk, arn, role, events))
    }

    fn write(&self, desk: &Desk<'_>, arn: &str, role: &str, events: &[Event]) -> Result<Delivery> {
        let allowed = desk
            .platform
            .service_role(self.tx, role, "iotfleetwise.amazonaws.com")?
            .ok_or_else(|| {
                invalid("The campaign's execution role must exist in this account and trust iotfleetwise.amazonaws.com without a condition.")
            })?;
        if !allowed("timestream:WriteRecords", arn) {
            return Err(invalid(
                "The campaign's execution role is not allowed timestream:WriteRecords on the table.",
            )
            .into());
        }
        let table = match read::find_arn(self.tx, "timestream-write", arn) {
            Ok(table) if table.kind == "table" && table.region == self.campaign.region => table,
            Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                let message = "The Timestream table does not exist in this Region.";
                return Err(invalid(message).into());
            }
            Err(error) => return Err(error.into()),
        };
        let common = Fields::from([("Dimensions".into(), Raw::Array(self.dimensions()))]);
        let records = events.iter().flat_map(|(event, readings)| {
            readings.iter().map(|reading| {
                let fields = [
                    ("Time", reading.at.to_string()),
                    ("MeasureName", reading.signal.clone()),
                    ("MeasureValueType", reading.kind.into()),
                    ("MeasureValue", reading.text.clone()),
                ];
                let fields = fields.map(|(name, value)| (name.into(), Raw::String(value)));
                let mut record = Fields::from(fields);
                let dimensions = Raw::Array(vec![dimension("eventId", event)]);
                record.insert("Dimensions".into(), dimensions);
                Raw::Object(record)
            })
        });
        let records = records.collect::<Vec<_>>();
        let (stored, rejected) =
            attach::timestream_records(self.tx, &table, desk.now, &common, &records)?;
        let reason = rejected.first().map(|(_, why)| {
            let count = rejected.len();
            format!("Timestream rejected {count} rows. The first reason: {why}")
        });
        Ok(Delivery {
            destination: arn.into(),
            delivered_rows: stored,
            reason: reason.unwrap_or_default(),
        })
    }

    /// The dimensions of every row: the vehicle, the campaign and the extra
    /// attributes that the vehicle has.
    fn dimensions(&self) -> Vec<Raw> {
        let vehicle = &self.vehicle.row;
        let mut dimensions = vec![
            dimension("vehicleName", &vehicle.name),
            dimension("name", &self.campaign.name),
        ];
        if let Some(Raw::Object(attributes)) = vehicle.document.get("attributes") {
            for name in items(&self.campaign.document, "dataExtraDimensions") {
                let value = text(attributes, word(name));
                if !value.is_empty() {
                    dimensions.push(dimension(word(name), value));
                }
            }
        }
        dimensions
    }
}

fn dimension(name: &str, value: &str) -> Raw {
    Raw::Object(Fields::from([
        ("Name".into(), Raw::String(name.into())),
        ("Value".into(), Raw::String(value.into())),
    ]))
}

fn missed(destination: &str, reason: &str) -> Delivery {
    Delivery {
        destination: destination.into(),
        delivered_rows: 0,
        reason: reason.into(),
    }
}

/// A destination that refuses does not stop the others.
fn settle(destination: &str, result: Result<Delivery>) -> std::result::Result<Delivery, Stop> {
    match result {
        Err(Error::Modeled(Failure { fault, .. })) if fault.kind != "internal" => {
            Ok(missed(destination, &fault.message))
        }
        result => result.map_err(|_| Stop::Internal),
    }
}
