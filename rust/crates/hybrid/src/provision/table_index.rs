//! The global secondary indexes of a table that the stack already has.
use super::{
    error::{Result, refuse},
    reads::references,
    render::Helper,
    template::Template,
    types::{TABLE, TABLE_INDEXES_SUFFIX, TABLE_INDEXES_TYPE},
    value::{Fields, FieldsMut, is, is_null, words},
    values::Values,
    web_acl::depends_on,
};
use std::collections::BTreeMap;
use tenka_sim_rules::cfn::{Object, Value};

/// What the helper of a table changes.
const INDEXES: [&str; 2] = ["AttributeDefinitions", "GlobalSecondaryIndexes"];
/// The properties whose change replaces a table.
const IDENTITY: [&str; 4] = [
    "ImportSourceSpecification",
    "KeySchema",
    "LocalSecondaryIndexes",
    "TableName",
];

fn indexes(values: &Values, properties: &Value) -> Object {
    let stated = INDEXES.iter().filter(|name| !is_null(properties.at(name)));
    stated
        .map(|name| ((*name).to_owned(), values.fixed(properties.at(name))))
        .collect()
}

impl Template {
    /// Returns the tables whose helper changes their indexes, for the update that leads
    /// from the template of `was` to this one, the one of `now`. `render` leaves such a
    /// table the indexes that it has for the emulator, and the helper gets the new ones.
    /// `ids` are the physical IDs of the resources that the stack has, by logical ID.
    ///
    /// The helper comes before its table, so whoever waits for the table also waits for
    /// the indexes.
    pub fn keep_indexes(
        &mut self,
        now: &Values,
        was: &Values,
        ids: &BTreeMap<String, String>,
    ) -> Result<Vec<String>> {
        self.physical.clone_from(ids);
        let mut changed = Vec::new();
        for (id, _) in self.selected(&[TABLE]) {
            let kept = self.kept_indexes(&id, now, was);
            if let Some(kept) = kept.map_err(|error| error.within(&id))? {
                self.kept.insert(id.clone(), kept);
                changed.push(id);
            }
        }
        Ok(changed)
    }

    fn kept_indexes(&self, id: &str, now: &Values, was: &Values) -> Result<Option<Object>> {
        let before = was.resource(id);
        let exists = self.physical.get(id).is_some_and(|id| !id.is_empty());
        if !is(before.at("Type"), TABLE) || !exists {
            return Ok(None);
        }
        let (properties, present) = (self.resource(id).at("Properties"), before.at("Properties"));
        let changes = |name: &&str| now.fixed(properties.at(name)) != was.fixed(present.at(name));
        if IDENTITY.iter().any(changes) {
            return Ok(None); // The emulator replaces it, with everything in the template.
        }
        let kept = indexes(was, present);
        let helper = format!("{id}{TABLE_INDEXES_SUFFIX}");
        if !is(was.resource(&helper).at("Type"), TABLE_INDEXES_TYPE)
            && indexes(now, properties) == kept
        {
            return Ok(None);
        }
        self.free(&helper)?;
        for name in references(&Value::Object(kept.clone())) {
            if !is_null(was.resource(&name)) && is_null(self.resource(&name)) {
                return refuse(format!(
                    "the emulator still reads the resource {name} for the first indexes of {id}. Keep {name} in the template, or give {id} another logical ID"
                ));
            }
        }
        Ok(Some(kept))
    }

    /// Moves the indexes of a table to its helper.
    pub(super) fn move_indexes(&mut self, id: &str, topic: (&str, Value)) -> Helper {
        let before = self.kept.get(id).cloned();
        let mut wanted = Object::new();
        if let Some(properties) = self.properties_mut(id) {
            for name in INDEXES {
                let new = properties.remove(name).filter(|value| !is_null(value));
                wanted.extend(new.map(|value| (name.to_owned(), value)));
                let old = before.as_ref().and_then(|before| before.get(name));
                let old = old.filter(|value| !is_null(value)).cloned();
                properties.extend(old.map(|value| (name.to_owned(), value)));
            }
        }
        let mut after = depends_on(self.resource(id));
        after.push(words(format!("{id}{TABLE_INDEXES_SUFFIX}")));
        if let Some(resource) = self.resource_mut(id).and_then(FieldsMut::fields_mut) {
            resource.insert("DependsOn".into(), Value::Array(after));
        }
        let name = self.physical.get(id).cloned().unwrap_or_default();
        let properties = [
            topic,
            ("TableName", words(name)),
            ("Wanted", Value::Object(wanted)),
            // The rollback of the first change deletes the helper. The table then gets
            // these indexes again.
            ("Before", before.map_or(Value::Null, Value::Object)),
        ];
        Helper::new((TABLE_INDEXES_TYPE, TABLE_INDEXES_SUFFIX), properties)
    }
}
