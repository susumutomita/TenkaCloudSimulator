//! Create, tag and delete a resource group.
use super::{Failure, KIND, OWNER, Result, SUBSCRIPTION, internal};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::azure::groups::LOCATIONS;
use tenka_sim_wire::google_azure_json::{Protocol, Shape};

const MOST_BYTES: i64 = 32 << 20;

fn content(message: impl Into<String>) -> Failure {
    Failure(400, "InvalidRequestContent", message.into())
}

fn payload(body: &[u8], patch: bool) -> Result<Value> {
    let fields = [
        ("tags", Shape::Map(&Shape::Text)),
        ("managedBy", Shape::Text),
        ("location", Shape::Text),
        ("id", Shape::Text),
        (
            "properties",
            Shape::Object(&[("provisioningState", Shape::Text)]),
        ),
    ];
    let fields = if patch { &fields[..2] } else { &fields };
    let doc = Protocol::Azure
        .object(body, "ResourceGroup", fields)
        .map_err(|_| content("The request content was invalid and could not be deserialized."))?;
    let tags = doc.get("tags").and_then(Value::as_object);
    if tags.is_some_and(|tags| tags.len() > 50) {
        let message = "A resource can have at most 50 tags.";
        return Err(Failure(400, "InvalidTagCount", message.into()));
    }
    for (name, value) in tags.into_iter().flatten() {
        if name.is_empty()
            || name.len() > 512
            || name.contains(['<', '>', '%', '&', '\\', '?', '/'])
            || value.as_str().is_none_or(|value| value.len() > 256)
        {
            return Err(Failure(
                400,
                "InvalidTagNameCharacters",
                "Tag names must be 1-512 characters without <>%&\\?/ and values at most 256 characters."
                    .into(),
            ));
        }
    }
    Ok(doc)
}

/// The group that a request names, with its stored document.
pub struct Group<'a> {
    pub name: &'a str,
    pub key: &'a str,
    pub parent: &'a str,
    pub stored: Option<Value>,
}

impl Group<'_> {
    fn missing(&self) -> Failure {
        super::absent(self.name)
    }

    pub fn put(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        body: &[u8],
        patch: bool,
    ) -> Result<(u16, Value)> {
        let mut doc = payload(body, patch)?;
        let now = time::OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
            .ok()
            .and_then(|now| {
                now.format(&time::format_description::well_known::Rfc3339)
                    .ok()
            })
            .ok_or_else(internal)?;
        let history = self.stored.as_ref().map(|stored| &stored["systemData"]);
        let first = |field: &str, or: &str| {
            json!(
                history
                    .and_then(|history| history[field].as_str())
                    .unwrap_or(or)
            )
        };
        let audit = json!({"createdAt":first("createdAt", &now),"createdBy":first("createdBy", &OWNER),
            "createdByType":"User","lastModifiedAt":now,"lastModifiedBy":OWNER,"lastModifiedByType":"User"});
        let created = self.stored.is_none();
        if patch {
            let mut stored = self.stored.clone().ok_or_else(|| self.missing())?;
            for (member, value) in doc.as_object_mut().into_iter().flatten() {
                stored[member] = value.take();
            }
            doc = stored;
        } else {
            self.describe(&mut doc)?;
        }
        doc["systemData"] = audit;
        self.store(tx, &doc, created)?;
        Ok((if created { 201 } else { 200 }, doc))
    }

    fn describe(&self, doc: &mut Value) -> Result<()> {
        let given = doc["location"].as_str().ok_or_else(|| {
            content("The request content was invalid and could not be deserialized: required member 'location' is missing.")
        })?;
        let location = given.replace(' ', "").to_ascii_lowercase();
        if location.is_empty() {
            return Err(Failure(
                400,
                "LocationRequired",
                "The location property is required for this definition.".into(),
            ));
        }
        if !LOCATIONS.contains(&location.as_str()) {
            return Err(Failure(
                400,
                "LocationNotAvailableForResourceType",
                format!(
                    "The provided location is not available for resource type 'Microsoft.Resources/resourceGroups'. List of available regions for the resource type is '{}'.",
                    LOCATIONS.join(",")
                ),
            ));
        }
        doc["location"] = json!(location);
        doc["type"] = json!("Microsoft.Resources/resourceGroups");
        doc["properties"] = json!({"provisioningState":"Succeeded"});
        let Some(stored) = &self.stored else {
            doc["id"] = json!(format!("{}/resourceGroups/{}", self.parent, self.name));
            doc["name"] = json!(self.name);
            return Ok(());
        };
        if stored["location"] != location {
            return Err(Failure(
                409,
                "InvalidResourceGroupLocation",
                format!(
                    "Invalid resource group location '{location}'. The resource group '{}' already exists in location '{}'.",
                    self.name,
                    stored["location"].as_str().unwrap_or_default()
                ),
            ));
        }
        doc["id"] = stored["id"].clone();
        doc["name"] = stored["name"].clone();
        Ok(())
    }

    fn store(&self, tx: &Transaction<'_>, doc: &Value, created: bool) -> Result<()> {
        let data = doc.to_string();
        if data.len() > 64 << 10 {
            return Err(content(
                "The resource exceeds the simulator's 64 KiB metadata limit.",
            ));
        }
        let full = || {
            Failure(
                429,
                "QuotaExceeded",
                "The local limit of resource groups or of their data is reached.".into(),
            )
        };
        let changed = if created {
            if tx.query_row(
                "SELECT count(*)>=10000 OR count(*) FILTER (WHERE parent=? AND type=?)>=100
                 FROM azure_arm_resources",
                params![self.parent, KIND],
                |r| r.get::<_, bool>(0),
            )? {
                return Err(full());
            }
            let seq: i64 = tx.query_row(
                "UPDATE azure_arm_sequence SET next=next+1
                 WHERE id=1 AND next<9223372036854775807 RETURNING next-1",
                [],
                |r| r.get(0),
            )?;
            tx.execute(
                "INSERT INTO azure_arm_resources VALUES(?,?,?,?,?,?,?,1)",
                params![
                    self.key,
                    doc["id"].as_str(),
                    SUBSCRIPTION,
                    self.parent,
                    KIND,
                    data,
                    seq
                ],
            )?
        } else {
            tx.execute(
                "UPDATE azure_arm_resources SET document=?,generation=generation+1
                 WHERE key=? AND generation<9223372036854775807",
                params![data, self.key],
            )?
        };
        if changed != 1 {
            return Err(internal());
        }
        let bytes: i64 = tx.query_row(
            "SELECT coalesce(sum(length(document)),0) FROM (SELECT document FROM azure_arm_resources
             UNION ALL SELECT document FROM azure_arm_records WHERE history='')",
            [],
            |r| r.get(0),
        )?;
        if bytes > MOST_BYTES {
            return Err(full());
        }
        Ok(())
    }

    pub fn delete(self, tx: &Transaction<'_>) -> Result<()> {
        if self.stored.is_none() {
            return Err(self.missing());
        }
        let holds = tx
            .query_row(
                "SELECT key FROM azure_arm_resources WHERE parent=?1 OR instr(key,?1||'/')=1
                 UNION ALL SELECT source FROM azure_arm_references WHERE target=?1 LIMIT 1",
                [self.key],
                |r| r.get::<_, String>(0),
            )
            .optional()?;
        if let Some(resource) = holds {
            // Azure would delete the resources as well. Their services are not all here yet.
            return Err(Failure(
                501,
                "NotImplemented",
                format!(
                    "The simulator deletes only an empty resource group, and '{resource}' belongs to it."
                ),
            ));
        }
        if tx.execute("DELETE FROM azure_arm_resources WHERE key=?", [self.key])? != 1 {
            return Err(internal());
        }
        // The history of the group, such as its deployments.
        tx.execute(
            "DELETE FROM azure_arm_records WHERE scope=?1 OR instr(scope,?1||'/')=1",
            [self.key],
        )?;
        Ok(())
    }
}
