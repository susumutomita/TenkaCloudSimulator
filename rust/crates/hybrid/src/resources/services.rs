//! One page of the main resource of each service.
use super::{
    call::{
        Source, count, list, member, no_list, number, other_resource, refused_with, rows, text,
    },
    identity::{Kind, arn_region, epoch_time, pool_region, stack_region},
    listing::{Item, Page},
};
use crate::stacks::text_at;
use anyhow::{Context, Result, bail, ensure};
use serde_json::{Value, json};
use std::collections::BTreeMap;

fn token_of<'a>(name: &'a str, token: &'a str) -> Vec<(&'a str, &'a str)> {
    if token.is_empty() {
        Vec::new()
    } else {
        vec![(name, token)]
    }
}

fn with_token(mut input: Value, name: &str, token: &str) -> Value {
    if !token.is_empty() {
        input[name] = token.into();
    }
    input
}

pub fn stacks(source: &Source<'_>, token: &str) -> Result<Page> {
    let page = token_of("NextToken", token);
    source.query("cloudformation", "DescribeStacks", &page, |root| {
        let rows = rows(root, "DescribeStacksResult>Stacks", "member")?;
        let items = rows.into_iter().map(|row| {
            let field = |name| text_at(row, name);
            let (name, id) = (field("StackName"), field("StackId"));
            let home = stack_region(&id, &name);
            Item::of([
                ("name", name.into()),
                ("id", id.into()),
                ("status", field("StackStatus").into()),
                ("created", field("CreationTime").into()),
                ("modified", field("LastUpdatedTime").into()),
                ("description", field("Description").into()),
            ])
            .at_home(home)
        });
        let next = text_at(root, "DescribeStacksResult>NextToken");
        Ok((items.collect(), next))
    })
}

pub fn roles(source: &Source<'_>, token: &str) -> Result<Page> {
    source.query("iam", "ListRoles", &token_of("Marker", token), |root| {
        let rows = rows(root, "ListRolesResult>Roles", "member")?;
        let items = rows.into_iter().map(|row| {
            Item::of([
                ("name", text_at(row, "RoleName").into()),
                ("path", text_at(row, "Path").into()),
                ("created", text_at(row, "CreateDate").into()),
                ("description", text_at(row, "Description").into()),
            ])
        });
        let more = match text_at(root, "ListRolesResult>IsTruncated").trim() {
            "" | "false" | "FALSE" | "False" | "0" | "f" | "F" => false,
            "true" | "TRUE" | "True" | "1" | "t" | "T" => true,
            _ => bail!("IsTruncated is no Boolean"),
        };
        let next = text_at(root, "ListRolesResult>Marker");
        ensure!(
            !more || !next.is_empty(),
            "the AWS Emulator has more roles but named no next page"
        );
        Ok((items.collect(), if more { next } else { String::new() }))
    })
}

pub fn buckets(source: &Source<'_>, token: &str) -> Result<Page> {
    // S3 names the Region of a bucket only in an answer that has pages.
    let mut page = token_of("continuation-token", token);
    page.push(("max-buckets", "500"));
    source.rest_xml("s3", "ListBuckets", "/", &page, |root| {
        let items = rows(root, "Buckets", "Bucket")?.into_iter().map(|row| {
            Item::of([
                ("name", text_at(row, "Name").into()),
                ("region", text_at(row, "BucketRegion").into()),
                ("created", text_at(row, "CreationDate").into()),
            ])
        });
        Ok((items.collect(), text_at(root, "ContinuationToken")))
    })
}

pub fn functions(source: &Source<'_>, token: &str) -> Result<Page> {
    let path = "/2015-03-31/functions";
    let page = token_of("Marker", token);
    let answer = source.rest_json("lambda", "ListFunctions", path, &page)?;
    let item = |row: &Value| {
        Ok(Item::of([
            ("name", text(row, "FunctionName")?.into()),
            ("package", text(row, "PackageType")?.into()),
            ("runtime", text(row, "Runtime")?.into()),
            ("memory", count(row, "MemorySize")?),
            ("timeout", count(row, "Timeout")?),
            ("modified", text(row, "LastModified")?.into()),
            ("description", text(row, "Description")?.into()),
        ]))
    };
    let items = list(&answer, "Functions")?.iter().map(item);
    Ok((items.collect::<Result<_>>()?, text(&answer, "NextMarker")?))
}

/// The items of a list that has only names.
fn named(answer: &Value, name: &str) -> Result<Vec<Item>> {
    let names = list(answer, name)?.iter();
    names
        .map(|name| {
            let name = name.as_str().context("a name is no text")?;
            Ok(Item::of([("name", name.into())]))
        })
        .collect()
}

pub fn tables(source: &Source<'_>, token: &str) -> Result<Page> {
    let input = with_token(json!({}), "ExclusiveStartTableName", token);
    let answer = source.json("dynamodb", "ListTables", &input)?;
    Ok((
        named(&answer, "TableNames")?,
        text(&answer, "LastEvaluatedTableName")?,
    ))
}

pub fn describe_tables(source: &Source<'_>, tables: Vec<Item>) -> Result<Vec<Item>> {
    let mut items = Vec::new();
    for table in tables {
        let name = table.name();
        let input = json!({"TableName": name});
        let answer = match source.json("dynamodb", "DescribeTable", &input) {
            // Deleted since ListTables.
            Err(error) if refused_with(&error, "ResourceNotFoundException") => continue,
            answer => answer?,
        };
        let table = member(&answer, "Table").unwrap_or(&Value::Null);
        ensure!(text(table, "TableName")? == name, other_resource());
        let inside = |object, name| -> Value {
            let object = member(table, object);
            let value = object.and_then(|object| member(object, name));
            value.cloned().unwrap_or_default()
        };
        let mut billing = inside("BillingModeSummary", "BillingMode");
        if billing.as_str().unwrap_or_default().is_empty() {
            let units = inside("ProvisionedThroughput", "ReadCapacityUnits");
            let paid = units.as_i64().is_some_and(|units| units > 0);
            billing = if paid { "PROVISIONED" } else { "" }.into();
        }
        items.push(Item::of([
            ("name", name.into()),
            ("status", text(table, "TableStatus")?.into()),
            ("items", count(table, "ItemCount")?),
            ("billing", billing),
            (
                "created",
                epoch_time(number(table, "CreationDateTime")?).into(),
            ),
        ]));
    }
    Ok(items)
}

pub fn user_pools(source: &Source<'_>, token: &str) -> Result<Page> {
    let input = with_token(json!({"MaxResults": 60}), "NextToken", token);
    let answer = source.json("cognito-idp", "ListUserPools", &input)?;
    let item = |row: &Value| {
        let id = text(row, "Id")?;
        let home = pool_region(&id);
        let time = |name| Ok::<_, anyhow::Error>(epoch_time(number(row, name)?));
        Ok(Item::of([
            ("name", text(row, "Name")?.into()),
            ("id", id.into()),
            ("created", time("CreationDate")?.into()),
            ("modified", time("LastModifiedDate")?.into()),
        ])
        .at_home(home))
    };
    let items = list(&answer, "UserPools")?.iter().map(item);
    Ok((items.collect::<Result<_>>()?, text(&answer, "NextToken")?))
}

pub fn projects(source: &Source<'_>, token: &str) -> Result<Page> {
    let input = with_token(json!({}), "nextToken", token);
    let answer = source.json("codebuild", "ListProjects", &input)?;
    Ok((named(&answer, "projects")?, text(&answer, "nextToken")?))
}

pub fn describe_projects(source: &Source<'_>, projects: Vec<Item>) -> Result<Vec<Item>> {
    let names: Vec<&str> = projects.iter().map(Item::name).collect();
    let answer = source.json("codebuild", "BatchGetProjects", &json!({"names": names}))?;
    let missing = match member(&answer, "projectsNotFound") {
        None => &[],
        Some(missing) => missing.as_array().ok_or_else(no_list)?.as_slice(),
    };
    let found = list(&answer, "projects")?;
    // Each name has one entry: a project, or a note that it was deleted since then.
    ensure!(found.len() + missing.len() == names.len(), other_resource());
    let mut described = BTreeMap::new();
    for project in found {
        let name = text(project, "name")?;
        let inside = |object, name| {
            let object = member(project, object).unwrap_or(&Value::Null);
            text(object, name)
        };
        let item = Item::of([
            ("name", name.as_str().into()),
            ("source", inside("source", "type")?.into()),
            ("image", inside("environment", "image")?.into()),
            (
                "modified",
                epoch_time(number(project, "lastModified")?).into(),
            ),
            ("description", text(project, "description")?.into()),
        ]);
        let home = arn_region(&text(project, "arn")?, Kind::Project, &name);
        described.insert(name, Some(item.at_home(home)));
    }
    for name in missing {
        described.insert(name.as_str().ok_or_else(no_list)?.into(), None);
    }
    let mut items = Vec::new();
    for name in names {
        items.extend(described.remove(name).ok_or_else(other_resource)?);
    }
    Ok(items)
}

pub fn state_machines(source: &Source<'_>, token: &str) -> Result<Page> {
    let input = with_token(json!({}), "nextToken", token);
    let answer = source.json("states", "ListStateMachines", &input)?;
    let item = |row: &Value| {
        let (name, arn) = (text(row, "name")?, text(row, "stateMachineArn")?);
        let home = arn_region(&arn, Kind::StateMachine, &name);
        Ok(Item::of([
            ("name", name.into()),
            ("type", text(row, "type")?.into()),
            ("created", epoch_time(number(row, "creationDate")?).into()),
            ("arn", arn.into()),
        ])
        .at_home(home))
    };
    let items = list(&answer, "stateMachines")?.iter().map(item);
    Ok((items.collect::<Result<_>>()?, text(&answer, "nextToken")?))
}

pub fn log_groups(source: &Source<'_>, token: &str) -> Result<Page> {
    let input = with_token(json!({}), "nextToken", token);
    let answer = source.json("logs", "DescribeLogGroups", &input)?;
    let item = |row: &Value| {
        // The second ARN is the first one without the last part, or absent.
        let (arn, short) = (text(row, "arn")?, text(row, "logGroupArn")?);
        let arn = arn.strip_suffix(":*").unwrap_or(&arn);
        let name = text(row, "logGroupName")?;
        let home = if short.is_empty() || short == arn {
            arn_region(arn, Kind::LogGroup, &name)
        } else {
            String::new()
        };
        // CloudWatch Logs leaves it out if the events never expire.
        let retention = count(row, "retentionInDays")?.as_i64().unwrap_or_default();
        let created = count(row, "creationTime")?.as_i64().unwrap_or_default();
        Ok(Item::of([
            ("name", name.into()),
            ("retention", retention.into()),
            ("bytes", count(row, "storedBytes")?),
            ("created", epoch_time(created as f64 / 1000.0).into()),
        ])
        .at_home(home))
    };
    let items = list(&answer, "logGroups")?.iter().map(item);
    Ok((items.collect::<Result<_>>()?, text(&answer, "nextToken")?))
}
