//! Brings the global secondary indexes of a table from what a stack stated before to
//! what it states now, through the API of the emulator and with the limits that
//! CloudFormation has. The table itself belongs to the CloudFormation of the emulator.
use super::{
    Channel,
    asks::{StackAction, about},
    read::given,
    request::{Attributes, CustomRequest},
};
use crate::{
    clock::Ctx,
    failure::unanswered,
    provision::{Fault, TABLE_INDEXES_SUFFIX, Word, new_fault},
};
use anyhow::{Context, Result, bail};
use serde::{Deserialize, Deserializer, Serialize};
use serde_json::{Map, Number, Value, json};

const TABLE: &str = "AWS::DynamoDB::Table";
const READS: &str = "DescribeTable";
const CHANGES: &str = "UpdateTable";
const FIELD: &str = "GlobalSecondaryIndexes";

/// A global secondary index in a template and in the API.
#[derive(Clone, Debug, Default, PartialEq, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
struct Index {
    index_name: String,
    #[serde(deserialize_with = "given")]
    key_schema: Vec<Value>,
    #[serde(deserialize_with = "given")]
    projection: Projection,
    #[serde(skip_serializing_if = "Option::is_none")]
    provisioned_throughput: Option<Units>,
    #[serde(skip_serializing_if = "Option::is_none")]
    on_demand_throughput: Option<Units>,
    #[serde(skip_serializing_if = "Option::is_none")]
    warm_throughput: Option<Units>,
    // CloudFormation sets these through other operations.
    #[serde(skip_serializing_if = "Value::is_null")]
    contributor_insights_specification: Value,
    #[serde(skip_serializing_if = "Value::is_null")]
    resource_policy: Value,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
struct Projection {
    projection_type: String,
    #[serde(deserialize_with = "given", skip_serializing_if = "Vec::is_empty")]
    non_key_attributes: Vec<String>,
}

macro_rules! units {
    ($($name:ident)*) => {
        /// Each is a number. CloudFormation sends it to a custom resource as text.
        #[derive(Clone, Debug, Default, PartialEq, Deserialize, Serialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Units { $(
            #[serde(deserialize_with = "number", skip_serializing_if = "Option::is_none")]
            $name: Option<Number>,
        )* }
    };
}
units!(read_capacity_units write_capacity_units max_read_request_units max_write_request_units
    read_units_per_second write_units_per_second);

fn number<'de, D: Deserializer<'de>>(from: D) -> Result<Option<Number>, D::Error> {
    match Value::deserialize(from)? {
        Value::Null => Ok(None),
        Value::Number(number) => Ok(Some(number)),
        Value::String(text) => text.parse().map(Some).map_err(serde::de::Error::custom),
        _ => Err(serde::de::Error::custom("not a number")),
    }
}

impl Index {
    /// What no update changes.
    fn shape(&self) -> Self {
        let mut projection = self.projection.clone();
        projection.non_key_attributes.sort_unstable();
        Self {
            index_name: self.index_name.clone(),
            key_schema: self.key_schema.clone(),
            projection,
            ..Self::default()
        }
    }

    fn apart(&self) -> [&Value; 2] {
        [
            &self.contributor_insights_specification,
            &self.resource_policy,
        ]
    }

    /// The new limits of an index. Auto scaling can have changed the capacity that the
    /// template states, so only a change of the template counts.
    fn limits(&self, earlier: &Self, has: &Self) -> Map<String, Value> {
        let all = [
            (
                "ProvisionedThroughput",
                [self, earlier, has].map(|one| &one.provisioned_throughput),
            ),
            (
                "OnDemandThroughput",
                [self, earlier, has].map(|one| &one.on_demand_throughput),
            ),
            (
                "WarmThroughput",
                [self, earlier, has].map(|one| &one.warm_throughput),
            ),
        ];
        all.into_iter()
            .filter(|(_, [now, before, has])| now.is_some() && now != before && now != has)
            .map(|(name, [now, ..])| (name.to_owned(), json!(now)))
            .collect()
    }
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Part {
    #[serde(deserialize_with = "given")]
    attribute_definitions: Vec<Value>,
    #[serde(deserialize_with = "given")]
    global_secondary_indexes: Vec<Index>,
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Stated {
    table_name: String,
    #[serde(deserialize_with = "given")]
    wanted: Part,
    #[serde(deserialize_with = "given")]
    before: Part,
}

fn named<'a>(indexes: &'a [Index], name: &str) -> Option<&'a Index> {
    indexes.iter().find(|one| one.index_name == name)
}

/// The updates of indexes, and then the only creation or deletion.
fn steps(next: &Part, last: &Part, present: &[Index]) -> Result<[Vec<Value>; 2], Fault> {
    let refuse = |why: &'static str| new_fault(CHANGES, FIELD, why);
    let (mut updates, mut changes) = (Vec::new(), Vec::new());
    let none = Index::default();
    for one in &next.global_secondary_indexes {
        let name = &one.index_name;
        let earlier = named(&last.global_secondary_indexes, name).unwrap_or(&none);
        if earlier.apart() != one.apart() {
            return Err(refuse(
                "the simulator cannot change ContributorInsightsSpecification and ResourcePolicy of an index of a table that exists",
            ));
        }
        let Some(has) = named(present, name) else {
            let one = Index {
                contributor_insights_specification: Value::Null,
                resource_policy: Value::Null,
                ..one.clone()
            };
            changes.push(json!({"Create": one}));
            continue;
        };
        if has.shape() != one.shape() {
            return Err(refuse(
                "Cannot update GSI's properties other than Provisioned Throughput and Contributor Insights Specification. You can create a new GSI with a different name.",
            ));
        }
        let mut update = one.limits(earlier, has);
        if !update.is_empty() {
            update.insert("IndexName".into(), name.as_str().into());
            updates.push(json!({"Update": update}));
        }
    }
    for one in &last.global_secondary_indexes {
        let name = &one.index_name;
        let stays = named(&next.global_secondary_indexes, name).is_some();
        if named(present, name).is_some() && !stays {
            changes.push(json!({"Delete": {"IndexName": name}}));
        }
    }
    if changes.len() > 1 {
        return Err(refuse(
            "Cannot perform more than one GSI creation or deletion in a single update",
        ));
    }
    Ok([updates, changes])
}

impl Channel {
    pub(super) fn table_indexes(
        &self,
        ctx: &Ctx,
        region: &str,
        request: &CustomRequest,
        _physical: &mut String,
    ) -> Result<Attributes> {
        let done = Ok(Attributes::new());
        let invalid = || new_fault(CHANGES, FIELD, "invalid indexes of a table");
        let parse = |text: &str| -> Result<Stated> {
            serde_json::from_str(text).ok().with_context(invalid)
        };
        let stated = parse(&request.properties)?;
        let earlier = match request.old.as_str() {
            "" => Stated::default(),
            old => parse(old)?,
        };
        let (status, _) = self
            .asks(ctx, region, request)
            .map_err(|error| about(CHANGES, "StackId", error))?;
        let (next, last) = match (request.deletes(), status.contains("ROLLBACK")) {
            (true, false) => return done, // The table ends too, or another one takes its place.
            (true, true) => (stated.before, stated.wanted),
            _ if request.updates() => (stated.wanted, earlier.wanted),
            _ => (stated.wanted, stated.before),
        };
        let table = stated.table_name.as_str();
        let logical = &request.logical;
        let logical = logical
            .strip_suffix(TABLE_INDEXES_SUFFIX)
            .unwrap_or(logical);
        self.owns(ctx, region, request, logical, TABLE, table)
            .map_err(|error| about(CHANGES, "TableName", error))?;
        let present = self.settled_table(ctx, region, table)?;
        let steps = steps(&next, &last, &present)?;
        if steps.iter().all(Vec::is_empty) {
            return done;
        }
        let account = request.account();
        let arn = format!("arn:aws:dynamodb:{region}:{account}:table/{table}");
        let action = StackAction::new("dynamodb:UpdateTable", arn);
        self.allow(ctx, region, request, FIELD, action)?;
        for step in steps.into_iter().filter(|step| !step.is_empty()) {
            let creates = step.iter().any(|one| one.get("Create").is_some());
            let mut input = json!({"TableName": table, "GlobalSecondaryIndexUpdates": step});
            if creates {
                input["AttributeDefinitions"] = json!(next.attribute_definitions);
            }
            self.dynamodb(ctx, region, CHANGES, &input)?;
            self.settled_table(ctx, region, table)?;
        }
        done
    }

    fn dynamodb(&self, ctx: &Ctx, region: &str, operation: &str, input: &Value) -> Result<Value> {
        let target = format!("DynamoDB_20120810.{operation}");
        let media = "application/x-amz-json-1.0";
        self.emulator
            .json(ctx, region, "dynamodb", media, &target, input)
    }

    /// Waits until neither a table nor one of its indexes changes, and returns the
    /// indexes. AWS refuses another change until then.
    fn settled_table(&self, ctx: &Ctx, region: &str, name: &str) -> Result<Vec<Index>> {
        const ACTIVE: &str = "ACTIVE";
        loop {
            let answer = self.dynamodb(ctx, region, READS, &json!({"TableName": name}))?;
            let table = &answer["Table"];
            let rows = table[FIELD].as_array().map_or(&[][..], Vec::as_slice);
            let indexes = rows.iter().map(Index::deserialize).collect();
            let indexes: Result<Vec<_>, _> = indexes;
            let Ok(indexes) = indexes else {
                bail!(unanswered(READS, "", 200));
            };
            let status = table["TableStatus"].as_str().unwrap_or_default();
            if status == ACTIVE && rows.iter().all(|row| row["IndexStatus"] == ACTIVE) {
                return Ok(indexes);
            }
            if ctx.pause(self.times.pause).is_err() {
                let status = if status.is_empty() { "unknown" } else { status };
                let kind = Word::received(format!("the table is still {status}"));
                bail!(new_fault(READS, "TableName", kind));
            }
        }
    }
}

#[test]
fn a_table_gets_one_new_index_or_loses_one() {
    let part = |names: &str, units: &str| -> Part {
        let index = |name: &str| {
            json!({"IndexName": name, "KeySchema": [{"AttributeName": name, "KeyType": "HASH"}],
                "Projection": {"ProjectionType": "ALL"}, "ProvisionedThroughput": {"ReadCapacityUnits": units}})
        };
        let all = names
            .split_ascii_whitespace()
            .map(index)
            .collect::<Vec<_>>();
        serde_json::from_value(json!({FIELD: all})).unwrap()
    };
    let (one, two) = (part("a", "5"), part("a b", "5"));
    let has = part("a", "5").global_secondary_indexes;
    let [updates, changes] = steps(&two, &one, &has).unwrap();
    assert!(updates.is_empty() && changes[0]["Create"]["IndexName"] == "b");
    let units = &changes[0]["Create"]["ProvisionedThroughput"];
    assert_eq!(units.to_string(), r#"{"ReadCapacityUnits":5}"#);
    let [_, changes] = steps(&one, &two, &two.global_secondary_indexes).unwrap();
    assert_eq!(changes, [json!({"Delete": {"IndexName": "b"}})]);
    assert!(steps(&part("b c", "5"), &one, &has).is_err());
    // Auto scaling changed the capacity, and the template did not.
    let scaled = part("a", "9").global_secondary_indexes;
    let none = steps(&one, &one, &scaled).unwrap();
    assert!(none.iter().all(Vec::is_empty));
    let [updates, _] = steps(&part("a", "7"), &one, &scaled).unwrap();
    assert_eq!(updates.len(), 1);
}
