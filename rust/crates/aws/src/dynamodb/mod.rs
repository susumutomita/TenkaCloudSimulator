//! Regional DynamoDB JSON 1.0 endpoint. Validate request shape before IAM,
//! then use one snapshot for the generation, condition and write.
mod input;
pub(crate) mod store;
mod value;
use crate::shared::wire::encode;
use http::{Request, Response};
use rusqlite::{Connection, Transaction};
use serde_json::{Value, json};
use store::Table;
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::dynamodb::{canonical_number, condition};
use value::item_size;
pub(crate) use value::validate;
const TARGET: &str = "DynamoDB_20120810.";
type Input = Request<Vec<u8>>;
#[derive(Debug)]
pub(crate) struct Error(pub(crate) &'static str, pub(crate) String);
type Result<T> = std::result::Result<T, Error>;
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
fn internal() -> Error {
    Error(
        "InternalServerError",
        "Simulator DynamoDB state operation failed.".into(),
    )
}
fn invalid(s: &str) -> Error {
    Error("ValidationException", s.into())
}
fn field<'a>(r: &'a Input, k: &str) -> &'a str {
    r.headers()
        .get(k)
        .map_or("", |h| h.to_str().unwrap_or("\u{fffd}"))
}
pub fn matches(r: &Input) -> bool {
    field(r, "x-amz-target").starts_with(TARGET)
}
pub fn capabilities() -> Value {
    serde_json::from_str(include_str!("capabilities.json")).expect("DynamoDB capabilities")
}
fn arn(region: &str, name: &str) -> String {
    format!("arn:aws:dynamodb:{region}:000000000000:table/{name}")
}

fn create(region: &str, q: input::Form) -> Result<Table> {
    let mut t = Table {
        region: region.into(),
        name: q.table_name,
        key_schema: q.key_schema,
        billing_mode: q.billing_mode,
        ..Table::default()
    };
    for d in q.attribute_definitions {
        let n = d.attribute_name;
        if n.is_empty() || !matches!(d.attribute_type.as_str(), "S" | "N" | "B") {
            return Err(invalid(
                "AttributeDefinitions require a name and a type of S, N or B.",
            ));
        }
        if t.definitions.insert(n.clone(), d.attribute_type).is_some() {
            return Err(invalid(&format!("Duplicate attribute definition: {n}")));
        }
    }
    let mut seen = std::collections::BTreeSet::new();
    let mut hashes = 0;
    for k in &t.key_schema {
        match k.key_type.as_str() {
            "HASH" => hashes += 1,
            "RANGE" => {}
            _ => return Err(invalid("KeyType must be HASH or RANGE.")),
        }
        let n = &k.attribute_name;
        if !t.definitions.contains_key(n) {
            return Err(invalid(&format!(
                "Key attribute {n} is not defined in AttributeDefinitions."
            )));
        }
        if !seen.insert(n) {
            return Err(invalid(
                "A key attribute cannot appear more than once in KeySchema.",
            ));
        }
    }
    if hashes != 1 || seen.len() > 2 {
        return Err(invalid(
            "KeySchema requires exactly one HASH key and at most one RANGE key.",
        ));
    }
    if seen.len() != t.definitions.len() {
        return Err(invalid(
            "AttributeDefinitions must define exactly the key attributes; non-key attribute definitions are not supported.",
        ));
    }
    match t.billing_mode.as_str() {
        "PAY_PER_REQUEST" => {
            if q.provisioned_throughput.is_some() {
                return Err(invalid(
                    "ProvisionedThroughput must not be set with PAY_PER_REQUEST billing.",
                ));
            }
        }
        "PROVISIONED" | "" => {
            let cap = q.provisioned_throughput.ok_or_else(|| {
                invalid("ProvisionedThroughput is required unless BillingMode is PAY_PER_REQUEST.")
            })?;
            t.read_units = cap.read_capacity_units;
            t.write_units = cap.write_capacity_units;
            if t.read_units < 1 || t.write_units < 1 {
                return Err(invalid(
                    "ProvisionedThroughput capacity units must be at least 1.",
                ));
            }
            t.billing_mode = "PROVISIONED".into();
        }
        s => return Err(invalid(&format!("Unsupported BillingMode: {s}"))),
    }
    Ok(t)
}

fn describe(tx: &Transaction<'_>, t: &Table, op: &str) -> Result<Value> {
    let deleting = op == "DeleteTable";
    let (count, size) = if deleting {
        store::delete(tx, t)?;
        (0, 0)
    } else {
        store::stats(tx, t)?
    };
    let defs: Vec<_> = t
        .definitions
        .iter()
        .map(|(n, k)| json!({"AttributeName":n,"AttributeType":k}))
        .collect();
    let mut desc = json!({"TableName":t.name,"TableStatus":if deleting{"DELETING"}else{"ACTIVE"},
 "CreationDateTime":t.created,"TableArn":arn(&t.region,&t.name),"TableId":t.table_id,
 "KeySchema":t.key_schema,"AttributeDefinitions":defs,"BillingModeSummary":{"BillingMode":t.billing_mode},
 "ItemCount":count,"TableSizeBytes":size});
    if t.billing_mode == "PROVISIONED" {
        desc["ProvisionedThroughput"] = json!({"ReadCapacityUnits":t.read_units,"WriteCapacityUnits":t.write_units,"NumberOfDecreasesToday":0})
    }
    Ok(if op == "DescribeTable" {
        json!({"Table":desc})
    } else {
        json!({"TableDescription":desc})
    })
}

fn dispatch(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    op: &str,
    q: input::Form,
) -> Result<Value> {
    if op == "ListTables" {
        if q.limit.is_some_and(|v| !(1..=100).contains(&v)) {
            return Err(invalid("Limit must be between 1 and 100."));
        }
        if q.exclusive_start_table_name
            .as_deref()
            .is_some_and(|s| !input::name(s))
        {
            return Err(invalid("Invalid ExclusiveStartTableName."));
        }
        let (names, last) = store::list(
            tx,
            region,
            &q.exclusive_start_table_name.unwrap_or_default(),
            q.limit.unwrap_or_default(),
        )?;
        let mut out = json!({"TableNames":names});
        if !last.is_empty() {
            out["LastEvaluatedTableName"] = Value::String(last)
        }
        return Ok(out);
    }
    if op == "CreateTable" {
        let t = store::create(tx, host, create(region, q)?)?;
        return describe(tx, &t, op);
    }
    let t = store::get(tx, region, &q.table_name)?;
    if matches!(op, "DescribeTable" | "DeleteTable") {
        return describe(tx, &t, op);
    }
    let mode = || {
        condition(&q.condition_expression,t.partition_key()).ok_or_else(||invalid("Unsupported ConditionExpression; only attribute_not_exists(<partition key>) and attribute_exists(<partition key>) are simulated."))
    };
    if op == "PutItem" {
        if q.item.is_empty() {
            return Err(invalid("Item must not be empty."));
        }
        for (n, v) in &q.item {
            value::validate(v, 0).map_err(|e| invalid(&format!("Attribute {n}: {}", e.1)))?
        }
        let condition = mode()?;
        let item = Value::Object(q.item);
        let (pk, sk) = t.key_for(&item)?;
        if item_size(&item)? > 409600 {
            return Err(invalid("Item size has exceeded the maximum allowed size"));
        }
        store::put(tx, &t, &pk, &sk, &encode(&item), condition)?;
    } else {
        if q.key.len() != t.key_schema.len() {
            return Err(invalid(
                "Key must contain exactly the attributes declared in the table's key schema.",
            ));
        }
        for n in q.key.keys() {
            if n != t.partition_key() && n != t.sort_key() {
                return Err(invalid(&format!(
                    "The provided key element does not match the schema: unexpected attribute {n}"
                )));
            }
        }
        let (pk, sk) = t.key_for(&Value::Object(q.key))?;
        if op == "GetItem" {
            return Ok(
                store::get_item(tx, &t, &pk, &sk)?.map_or_else(|| json!({}), |v| json!({"Item":v}))
            );
        }
        store::delete_item(tx, &t, &pk, &sk, mode()?)?;
    }
    Ok(json!({}))
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    r: &Input,
) -> Response<Vec<u8>> {
    let mut builder = Response::builder().header("content-type", "application/x-amz-json-1.0");
    let mut header = None;
    let result = input::parse(r).and_then(|(region, op, q)| {
        let resource = if op == "ListTables" {
            "*".into()
        } else {
            arn(region, &q.table_name)
        };
        let tx = db.transaction()?;
        let snapshot = Identities::snapshot_in(
            &tx,
            if principal.is_empty() {
                ADMINISTRATOR
            } else {
                principal
            },
        )
        .map_err(|_| internal())?;
        let d = snapshot.decision(&format!("dynamodb:{op}"), &resource);
        header = Some(d.as_str());
        if d != Decision::Allowed {
            return Err(Error(
                "AccessDeniedException",
                format!("IAM evaluation: {}", d.as_str()),
            ));
        }
        let out = dispatch(&tx, host, region, op, q)?;
        tx.commit()?;
        Ok(out)
    });
    if let Some(d) = header {
        builder = builder.header("x-simulator-iam-decision", d)
    }
    let out = match result {
        Ok(v) => v,
        Err(Error(code, message)) => {
            if r.version() == http::Version::HTTP_11
                && message == "DynamoDB requests are limited to 1 MiB."
            {
                builder = builder.header("connection", "close");
            }
            builder = builder.status(match code {
                "AccessDeniedException" => 403,
                "UnknownOperationException" => 501,
                "InternalServerError" => 500,
                _ => 400,
            });
            json!({"__type":format!("com.amazonaws.dynamodb.v20120810#{code}"),"message":message})
        }
    };
    let mut body = encode(&out);
    body.push('\n');
    builder
        .body(body.into_bytes())
        .expect("static DynamoDB response")
}
