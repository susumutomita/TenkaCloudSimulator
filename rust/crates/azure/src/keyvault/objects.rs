//! The operations of secrets, and those that secrets and keys share.
use super::{Call, Failure, Outcome, Result, input::Body, input::SECRET, input::UPDATE, ok};
use serde_json::{Value, json};
use tenka_sim_rules::azure::keyvault::{
    Kind, Settings, bad,
    settings::{check_content_type, check_value},
};

impl Call<'_> {
    pub fn set_secret(&self) -> Result<Outcome> {
        let body = Body::read(self.asked.body, SECRET)?;
        let value = body
            .text("value")
            .ok_or_else(|| bad("The value of the secret is missing."))?;
        check_value(value)?;
        let content_type = body.text("contentType");
        check_content_type(content_type)?;
        let settings = Settings {
            content_type: content_type.map(str::to_owned),
            ..Settings::default()
        }
        .apply(self.kind(), &body.attributes(), body.tags())?;
        let object = self.room()?;
        let entry = self.add(object, settings, json!(null), value.as_bytes())?;
        let mut out = self.describe(&entry, true);
        out["value"] = json!(value);
        ok(out)
    }

    pub fn get_secret(&self) -> Result<Outcome> {
        let entry = self.find(false)?;
        entry.settings.readable()?;
        let value = String::from_utf8(self.material(&entry)?).map_err(|_| Failure::Internal)?;
        let mut out = self.describe(&entry, true);
        out["value"] = Value::String(value);
        ok(out)
    }

    /// Change a version of a secret or a key, but never its value or key.
    pub fn update(&self) -> Result<Outcome> {
        let body = Body::read(self.asked.body, UPDATE)?;
        let other = match self.kind() {
            Kind::Secrets => "key_ops",
            Kind::Keys => "contentType",
        };
        if body.has(other) || body.has("release_policy") {
            let id = self.asked.target.operation.id;
            return Err(bad(format!(
                "The operation {id} does not have one of the members."
            ))
            .into());
        }
        let content_type = body.text("contentType");
        check_content_type(content_type)?;
        let mut entry = self.find(false)?;
        let mut settings =
            entry
                .settings
                .clone()
                .apply(self.kind(), &body.attributes(), body.tags())?;
        if let Some(text) = content_type {
            settings.content_type = Some(text.to_owned());
        }
        if let Some(wanted) = body.key_operations() {
            settings.operations = entry.spec()?.operations(Some(wanted))?;
        }
        entry.settings = settings;
        self.save(&mut entry)?;
        self.bundle(&entry)
    }

    pub fn show(&self, deleted: bool) -> Result<Outcome> {
        self.bundle(&self.find(deleted)?)
    }

    /// Delete an object with all its versions. With soft delete it stays, out
    /// of reach, until the end of the retention period of the vault.
    pub fn delete(&self) -> Result<Outcome> {
        let mut entry = self.find(false)?;
        let now = self.asked.now;
        match self.vault.retention.purge_time(now) {
            None => self.erase(&entry)?,
            Some(purge) => {
                entry.deleted = Some((now, purge));
                self.set_deleted(&entry)?;
            }
        }
        self.bundle(&entry)
    }

    pub fn purge(&self) -> Result<Outcome> {
        let entry = self.find(true)?;
        self.vault.retention.purge()?;
        self.erase(&entry)?;
        Ok(Outcome::Reply(204, None))
    }

    pub fn recover(&self) -> Result<Outcome> {
        let mut entry = self.find(true)?;
        entry.deleted = None;
        self.set_deleted(&entry)?;
        self.bundle(&entry)
    }
}
