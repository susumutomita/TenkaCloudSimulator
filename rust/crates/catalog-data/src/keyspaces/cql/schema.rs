//! Statements that change the schema. Each runs as the operation of the control
//! plane that does the same, with its checks, quotas and authorization.
use super::{
    Backend,
    read::Answer,
    statement::{Act, Kind, Statement, Thing},
    table::Table,
    wire::{Refusal, Writer},
    work::Work,
};
use crate::keyspaces::SERVICE;
use tenka_sim_aws_catalog::{dispatch::Fields, raw::Raw, store::Row, value::Failure};

fn said(text: &str) -> Raw {
    Raw::String(text.into())
}
fn fields<const N: usize>(members: [(&str, Raw); N]) -> Fields {
    members
        .into_iter()
        .map(|(name, value)| (name.to_owned(), value))
        .collect()
}
fn objects<const N: usize>(items: impl Iterator<Item = [(&'static str, Raw); N]>) -> Raw {
    Raw::Array(items.map(|item| Raw::Object(fields(item))).collect())
}
fn names(names: &[String]) -> Raw {
    objects(names.iter().map(|name| [("name", said(name))]))
}

/// The input of the operation.
fn input(act: Act, thing: Thing, keyspace: &str, s: &Statement) -> Result<Fields, Refusal> {
    let mut input = fields([("keyspaceName", said(keyspace))]);
    let defined = objects(
        s.defined
            .iter()
            .map(|one| [("name", said(&one.name)), ("type", said(&one.kind))]),
    );
    if let Some(lifetime) = &s.lifetime {
        let seconds = lifetime
            .integer()
            .ok_or_else(|| Refusal::invalid("default_time_to_live is a number of seconds."))?;
        input.insert("defaultTimeToLive".into(), Raw::Number(seconds.to_string()));
    }
    match thing {
        Thing::Keyspace => {}
        Thing::Type => {
            input.insert("typeName".into(), said(&s.table));
            if act == Act::Create {
                input.insert("fieldDefinitions".into(), defined);
            }
        }
        Thing::Table => {
            input.insert("tableName".into(), said(&s.table));
            match act {
                Act::Create => new_table(&mut input, defined, s)?,
                Act::Alter if !s.defined.is_empty() => {
                    input.insert("addColumns".into(), defined);
                }
                _ => {}
            }
        }
    }
    Ok(input)
}

fn new_table(input: &mut Fields, defined: Raw, s: &Statement) -> Result<(), Refusal> {
    let mut schema = fields([
        ("allColumns", defined),
        ("partitionKeys", names(&s.partition)),
    ]);
    if !s.statics.is_empty() {
        schema.insert("staticColumns".into(), names(&s.statics));
    }
    if !s.clustering.is_empty() {
        let keys = objects(s.clustering.iter().map(|key| {
            let order = if key.descending == Some(true) {
                "DESC"
            } else {
                "ASC"
            };
            [("name", said(&key.column)), ("orderBy", said(order))]
        }));
        schema.insert("clusteringKeys".into(), keys);
    }
    input.insert("schemaDefinition".into(), Raw::Object(schema));
    if s.lifetime.is_some() {
        let enabled = fields([("status", said("ENABLED"))]);
        input.insert("ttl".into(), Raw::Object(enabled));
    }
    if let Some(comment) = &s.comment {
        if comment.kind != Kind::Text {
            return Err(Refusal::invalid("comment is a string."));
        }
        let comment = fields([("message", said(&comment.text))]);
        input.insert("comment".into(), Raw::Object(comment));
    }
    Ok(())
}

/// None for a statement that the parser refuses.
fn operation(act: Act, thing: Thing) -> Option<&'static str> {
    Some(match (act, thing) {
        (Act::Create, Thing::Keyspace) => "CreateKeyspace",
        (Act::Drop, Thing::Keyspace) => "DeleteKeyspace",
        (Act::Create, Thing::Table) => "CreateTable",
        (Act::Alter, Thing::Table) => "UpdateTable",
        (Act::Drop, Thing::Table) => "DeleteTable",
        (Act::Create, Thing::Type) => "CreateType",
        (Act::Drop, Thing::Type) => "DeleteType",
        (Act::Alter, Thing::Keyspace | Thing::Type) => return None,
    })
}

/// What a refusal of the control plane means for the statement.
fn refused(
    failure: &Failure,
    act: Act,
    thing: Thing,
    keyspace: &str,
    s: &Statement,
) -> Option<Refusal> {
    let kind = failure.fault.kind.as_str();
    if s.if_absent && kind == "conflict" || s.if_exists && kind == "notfound" {
        return None;
    }
    if kind == "conflict" && act == Act::Create && thing != Thing::Type {
        let mut after = Writer::new(0);
        after.text(keyspace);
        after.text(&s.table);
        return Some(Refusal {
            after: after.data,
            ..Refusal::new(0x2400, &failure.fault.message)
        });
    }
    Some(failure.into())
}

impl<B: Backend> Work<'_, B> {
    pub fn change_schema(
        &self,
        act: Act,
        thing: Thing,
        s: &Statement,
        in_use: &str,
    ) -> Result<Answer, Refusal> {
        let keyspace = if thing != Thing::Keyspace && s.keyspace.is_empty() {
            in_use
        } else {
            &s.keyspace
        };
        if keyspace.is_empty() {
            return Err(Refusal::no_keyspace());
        }
        if s.markers > 0 {
            return Err(Refusal::invalid(
                "Bind variables cannot be used in a statement that changes the schema.",
            ));
        }
        let input = input(act, thing, keyspace, s)?;
        if act == Act::Create && thing == Thing::Table {
            // The API stores any type for a key column. A table that is made
            // here is one that statements can use.
            self.allow("Create", &self.place.table(keyspace, &s.table))?;
            let row = new_row(keyspace, &s.table, input.clone());
            self.look(|tx| {
                self.typed(tx, keyspace, |types, source| {
                    Table::of(row, types, source).map(|_| ())
                })
            })?;
        }
        let operation = operation(act, thing).ok_or_else(Refusal::store)?;
        if let Err(failure) = self.backend.operate(&self.caller, operation, input) {
            return refused(&failure, act, thing, keyspace, s).map_or(Ok(Answer::Nothing), Err);
        }
        let (act, kind) = (
            match act {
                Act::Create => "CREATED",
                Act::Alter => "UPDATED",
                Act::Drop => "DROPPED",
            },
            match thing {
                Thing::Keyspace => "KEYSPACE",
                Thing::Table => "TABLE",
                Thing::Type => "TYPE",
            },
        );
        let mut change = vec![act.to_owned(), kind.to_owned(), keyspace.to_owned()];
        if thing != Thing::Keyspace {
            change.push(s.table.clone());
        }
        Ok(Answer::Changed(change))
    }
}

/// A table that is not stored yet.
fn new_row(keyspace: &str, name: &str, document: Fields) -> Row {
    Row {
        service: SERVICE.into(),
        region: String::new(),
        kind: "table".into(),
        parent: keyspace.into(),
        id: String::new(),
        name: name.into(),
        arn: String::new(),
        document,
        tags: Default::default(),
        seq: 0,
        generation: 0,
    }
}
