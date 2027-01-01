//! The application, its locations and the operations of its changes.
use super::{
    admin::{Call, Members, denied, fields, masked, string},
    store::{self, Application, State},
};
use crate::PROJECT;
use crate::front::{Fault, Result, exists, missing, wrong};
use rusqlite::params;
use serde_json::{Value, json};
use tenka_sim_rules::gcp::appengine::{
    firewall::{DEFAULT, Rule},
    location,
    locations::{LOCATIONS, Location},
    traffic::hostname,
};

fn resource(app: &Application) -> Value {
    json!({"name":format!("apps/{PROJECT}"),"id":PROJECT.get(),"locationId":app.location,
        "servingStatus":app.serving_status,
        "defaultHostname":hostname(&PROJECT, &app.location, "", "")})
}

pub fn create(state: State<'_>, call: &Call<'_>, body: Members<'_>) -> Result<Value> {
    let body = fields(body, "Application", &["id", "locationId"])?;
    let id = string(&body, "id")?;
    if id.is_empty() {
        return Err(wrong("Application id is required; it is the project ID."));
    }
    if id != PROJECT.get() {
        return Err(denied());
    }
    let id = match body.contains_key("locationId") {
        true => string(&body, "locationId")?,
        false => "us-central".into(),
    };
    if location(&id).is_none() {
        let ids: Vec<&str> = LOCATIONS.iter().map(|l| l.id).collect();
        return Err(wrong(format!(
            "Location {id} is not supported; use one of {}.",
            ids.join(", ")
        )));
    }
    state.write(|tx| {
        match store::application(tx) {
            Ok(_) => {
                return Err(exists(format!(
                    "An App Engine application already exists for project {PROJECT}; it cannot be created again or deleted."
                )));
            }
            Err(Fault::Refused(_)) => {}
            Err(e) => return Err(e),
        }
        let now = state.now();
        let app = Application {
            location: id,
            serving_status: "SERVING".into(),
        };
        tx.execute(
            "INSERT INTO gcp_appengine_applications(project, location, serving_status, created, updated) VALUES(?,?,?,?,?)",
            params![PROJECT, app.location, app.serving_status, now, now],
        )?;
        store::add_rule(
            tx,
            &Rule {
                priority: DEFAULT,
                action: "ALLOW".into(),
                source_range: "*".into(),
                description: "The default action.".into(),
            },
        )?;
        changed(state, tx, call, "CreateApplication", &app)
    })
}

fn changed(
    state: State<'_>,
    tx: &rusqlite::Transaction<'_>,
    call: &Call<'_>,
    rpc: &str,
    app: &Application,
) -> Result<Value> {
    state.operation(
        tx,
        call.subject,
        &format!("Applications.{rpc}"),
        &format!("apps/{PROJECT}"),
        "appengine.v1.Application",
        resource(app),
    )
}

pub fn get(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let extra = call.parameter("includeExtraData");
    if !matches!(
        extra,
        "" | "INCLUDE_EXTRA_DATA_UNSPECIFIED" | "INCLUDE_EXTRA_DATA_NONE"
    ) {
        return Err(wrong(
            "includeExtraData is not supported by the local App Engine simulator.",
        ));
    }
    state.read(|db| Ok(resource(&store::application(db)?)))
}

pub fn patch(state: State<'_>, call: &Call<'_>, body: Members<'_>) -> Result<Value> {
    let mask = call.mask(&["servingStatus"])?;
    let status = string(&masked(body, "Application", &mask)?, "servingStatus")?;
    if !matches!(status.as_str(), "SERVING" | "USER_DISABLED") {
        return Err(wrong("servingStatus must be SERVING or USER_DISABLED."));
    }
    state.write(|tx| {
        let mut app = store::application(tx)?;
        app.serving_status = status;
        tx.execute(
            "UPDATE gcp_appengine_applications SET serving_status=?, updated=? WHERE project=?",
            params![app.serving_status, state.now(), PROJECT],
        )?;
        changed(state, tx, call, "UpdateApplication", &app)
    })
}

fn place(l: &Location) -> Value {
    json!({"name":format!("apps/{PROJECT}/locations/{}", l.id),"locationId":l.id,
        "displayName":l.display,"labels":{"cloud.googleapis.com/region":l.region},
        "metadata":{"@type":"type.googleapis.com/google.appengine.v1.LocationMetadata",
            "standardEnvironmentAvailable":true,"flexibleEnvironmentAvailable":false,
            "searchApiAvailable":false}})
}

pub fn locations(call: &Call<'_>) -> Result<Value> {
    if !call.parameter("filter").is_empty() || !call.parameter("extraLocationTypes").is_empty() {
        return Err(wrong(
            "filter and extraLocationTypes are not supported by the local App Engine simulator.",
        ));
    }
    let page = call.page()?;
    let found = LOCATIONS.iter().filter(|l| page.wants(l.id)).collect();
    Ok(page.reply("locations", found, |l| l.id.into(), |l| place(l)))
}

pub fn get_location(call: &Call<'_>) -> Result<Value> {
    let id = call.id("locationsId");
    location(id).map(place).ok_or_else(|| {
        missing(format!(
            "Location {id} is not available to this application."
        ))
    })
}

pub fn operations(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    if !call.parameter("filter").is_empty() || call.parameter("returnPartialSuccess") == "true" {
        return Err(wrong(
            "filter and returnPartialSuccess are not supported by the local App Engine simulator.",
        ));
    }
    let page = call.page()?;
    let after = match page.after().as_str() {
        "" => 0,
        key => key.parse().map_err(|_| wrong("Invalid page token."))?,
    };
    let found = state.read(|db| store::operations(db, after, page.most()))?;
    Ok(page.reply("operations", found, |o| o.0.to_string(), |o| o.1.clone()))
}

pub fn get_operation(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let name = format!("apps/{PROJECT}/operations/{}", call.id("operationsId"));
    state.read(|db| store::operation(db, &name))
}
