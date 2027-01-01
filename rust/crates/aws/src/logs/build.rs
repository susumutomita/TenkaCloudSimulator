//! The log of a build of AWS CodeBuild. It carries only what the service
//! knows: never the output, the commands or the variables of the build.
use super::{
    Result,
    input::{Input, InputEvent},
    store,
};
use rusqlite::{Connection, Transaction};
use tenka_sim_core::Host;

/// Where an event goes, and the status of the build that it reports.
#[derive(Clone, Debug)]
pub struct Event {
    pub region: String,
    pub group: String,
    pub stream: String,
    pub status: String,
}

/// Whether the service role may write the event. The first event of a build
/// makes its stream, and its group when the role may do that.
pub fn prepare(
    tx: &Transaction<'_>,
    host: &dyn Host,
    allows: &dyn Fn(&str, &str) -> bool,
    event: &Event,
    first: bool,
) -> std::result::Result<bool, String> {
    let Event {
        region,
        group,
        stream,
        ..
    } = event;
    let arn = format!("arn:aws:logs:{region}:000000000000:log-group:{group}");
    let target = format!("{arn}:log-stream:{stream}");
    if !allows("logs:PutLogEvents", &target) {
        return Ok(false);
    }
    if !first {
        return Ok(true);
    }
    if !allows("logs:CreateLogStream", &target) {
        return Ok(false);
    }
    if allows("logs:CreateLogGroup", &arn) {
        match store::create_group(tx, host, region, group) {
            Err(error) if error.0 != "ResourceAlreadyExistsException" => return Err(error.1),
            _ => {}
        }
    }
    match store::create(tx, host, region, group, Some(stream)) {
        Ok(()) => Ok(true),
        Err(error) if error.0 == "ServiceUnavailableException" => Err(error.1),
        Err(_) => Ok(false),
    }
}

/// Write the event with the checks and the limits of PutLogEvents.
pub fn write(db: &Connection, host: &dyn Host, event: &Event) -> std::result::Result<(), String> {
    let put = || -> Result<()> {
        let tx = db.unchecked_transaction()?;
        let input = Input {
            log_group_name: event.group.clone(),
            log_stream_name: event.stream.clone(),
            log_events: vec![InputEvent {
                timestamp: host.unix_millis(),
                message: format!("Build {}", event.status),
            }],
            ..Input::default()
        };
        store::write(&tx, host, &event.region, "PutLogEvents", &input)?;
        Ok(tx.commit()?)
    };
    put().map_err(|error| error.1)
}
