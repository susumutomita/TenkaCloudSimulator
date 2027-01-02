//! DRAFT definitions only. A stored parent bot is required; no builds or runtime calls.
mod input;
mod locale;
mod rows;
use rusqlite::{Connection, OptionalExtension, params};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, fault, internal},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    references::Result,
    store::{page, write},
    value::{Failure, stamp},
};
use time::OffsetDateTime;
pub(super) const HOOKS: &[Attachment] = &[
    ("lexv2-models.Resources.botLocale", Hook::View(locale::view)),
    (
        "lexv2-models.CreateBotLocale",
        Hook::Handle(locale::metadata),
    ),
    (
        "lexv2-models.CreateBotLocale.authorizeResource",
        Hook::Target(locale::bot),
    ),
    (
        "lexv2-models.DescribeBotLocale",
        Hook::Handle(locale::metadata),
    ),
    (
        "lexv2-models.DescribeBotLocale.authorizeResource",
        Hook::Target(locale::bot),
    ),
    (
        "lexv2-models.ListBotLocales",
        Hook::Handle(locale::metadata),
    ),
    (
        "lexv2-models.ListBotLocales.authorizeResource",
        Hook::Target(locale::bot),
    ),
    (
        "lexv2-models.UpdateBotLocale",
        Hook::Handle(locale::metadata),
    ),
    (
        "lexv2-models.UpdateBotLocale.authorizeResource",
        Hook::Target(locale::bot),
    ),
    (
        "lexv2-models.DeleteBotLocale",
        Hook::Handle(locale::metadata),
    ),
    (
        "lexv2-models.DeleteBotLocale.authorizeResource",
        Hook::Target(locale::bot),
    ),
    ("lexv2-models.CreateIntent.check", Hook::Check(input::check)),
    ("lexv2-models.CreateIntent.handle", Hook::Handle(elements)),
    ("lexv2-models.DescribeIntent.handle", Hook::Handle(elements)),
    ("lexv2-models.ListIntents.handle", Hook::Handle(elements)),
    ("lexv2-models.UpdateIntent.check", Hook::Check(input::check)),
    ("lexv2-models.UpdateIntent.handle", Hook::Handle(elements)),
    ("lexv2-models.DeleteIntent.handle", Hook::Handle(elements)),
    (
        "lexv2-models.CreateSlotType.check",
        Hook::Check(input::check),
    ),
    ("lexv2-models.CreateSlotType.handle", Hook::Handle(elements)),
    (
        "lexv2-models.DescribeSlotType.handle",
        Hook::Handle(elements),
    ),
    ("lexv2-models.ListSlotTypes.handle", Hook::Handle(elements)),
    (
        "lexv2-models.UpdateSlotType.check",
        Hook::Check(input::check),
    ),
    ("lexv2-models.UpdateSlotType.handle", Hook::Handle(elements)),
    ("lexv2-models.DeleteSlotType.handle", Hook::Handle(elements)),
    ("lexv2-models.CreateSlot.check", Hook::Check(input::check)),
    ("lexv2-models.CreateSlot.handle", Hook::Handle(elements)),
    ("lexv2-models.DescribeSlot.handle", Hook::Handle(elements)),
    ("lexv2-models.ListSlots.handle", Hook::Handle(elements)),
    ("lexv2-models.UpdateSlot.check", Hook::Check(input::check)),
    ("lexv2-models.UpdateSlot.handle", Hook::Handle(elements)),
    ("lexv2-models.DeleteSlot.handle", Hook::Handle(elements)),
];

const FALLBACK: &str = "FALLBCKINT";
fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "ValidationException", message)
}
fn quota(message: impl Into<String>) -> Failure {
    fault("limit", "ServiceQuotaExceededException", message)
}
fn missing(read: bool, message: impl Into<String>) -> Failure {
    if read {
        fault("notfound", "ResourceNotFoundException", message)
    } else {
        fault("conflict", "PreconditionFailedException", message)
    }
}
fn conflict(message: impl Into<String>) -> Failure {
    fault("conflict", "ConflictException", message)
}
fn text(v: &Value) -> &str {
    v.as_str().unwrap_or_default()
}
fn list(v: &Value) -> &[Value] {
    v.as_array().map(Vec::as_slice).unwrap_or_default()
}

struct Scope<'a> {
    region: &'a str,
    bot: &'a str,
    locale: &'a str,
    owner: &'a str,
    kind: &'static str,
    label: &'static str,
}
fn elements(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let data = attach::plain(q.input)?;
    let op = q.call.name;
    let (kind, label) = if op.contains("SlotType") {
        ("slotType", "Slot type")
    } else if op.contains("Slot") {
        ("slot", "Slot")
    } else {
        ("intent", "Intent")
    };
    let bot = text(&data["botId"]);
    let region = &q.call.region;
    let version = text(&data["botVersion"]);
    q.auth
        .authorize(&format!("arn:aws:lex:{region}:{}:bot/{bot}", q.env.account))?;
    if version != "DRAFT" {
        return Err(missing(true,format!("The simulator serves {}s of the DRAFT version only; version {version} is readable through its aliases.",label.to_ascii_lowercase())).into());
    }
    let scope = Scope {
        region,
        bot,
        locale: text(&data["localeId"]),
        owner: if kind == "slot" {
            text(&data["intentId"])
        } else {
            ""
        },
        kind,
        label,
    };
    let id = if op.starts_with("Create") {
        attach::issue(q, "alnum:10")?
    } else {
        text(&data[format!("{kind}Id")]).to_string()
    };
    let read = op.starts_with("Describe") || op.starts_with("List");
    if op == "DeleteIntent" && id == FALLBACK {
        return Err(invalid("The built-in AMAZON.FallbackIntent cannot be deleted.").into());
    }
    let tx = if read {
        q.db.unchecked_transaction()?
    } else {
        mutation::begin(q.call.request, q.db)?
    };
    let created = scope.parent(&tx, read, op)?;
    let answer = if read {
        let items = scope.load(
            &tx,
            if op.starts_with("List") {
                None
            } else {
                Some(&id)
            },
            created,
        )?;
        if op.starts_with("List") {
            scope.page(op, &data, items)?
        } else {
            items
                .into_iter()
                .next()
                .ok_or_else(|| missing(true, format!("{label} {id} does not exist.")))?
        }
    } else {
        let now = i64::try_from(q.env.now.unix_timestamp_nanos().div_euclid(1_000_000))
            .map_err(|_| internal())?;
        if op.starts_with("Delete") {
            scope.delete(&tx, &id, &data, now)?;
            json!({})
        } else {
            scope.save(&tx, &id, &data, now, op.starts_with("Create"))?
        }
    };
    let reply = attach::reply(q, &answer)?;
    if read {
        tx.commit()?;
    } else {
        mutation::commit(q.call.request, tx)?;
    }
    Ok(reply)
}

impl Scope<'_> {
    fn page(&self, op: &str, data: &Value, mut items: Vec<Value>) -> Result<Value> {
        let name = format!("{}Name", self.kind);
        let id = format!("{}Id", self.kind);
        if let Some(filter) = list(&data["filters"]).first() {
            let wanted = text(&filter["values"][0]);
            items.retain(|v| match text(&filter["operator"]) {
                "EQ" => v[&name] == wanted,
                "CO" => text(&v[&name]).contains(wanted),
                _ => false,
            });
        }
        let sort = &data["sortBy"];
        if !sort.is_null() {
            let by_name = text(&sort["attribute"]).ends_with("Name");
            items.sort_by(|a, b| {
                if by_name {
                    text(&a[&name]).cmp(text(&b[&name]))
                } else {
                    attach::millis(&a["lastUpdatedDateTime"])
                        .cmp(&attach::millis(&b["lastUpdatedDateTime"]))
                        .then_with(|| text(&a[&id]).cmp(text(&b[&id])))
                }
            });
            if sort["order"] == "Descending" {
                items.reverse();
            }
        }
        let filters = scope_part(&data["filters"]);
        let order = scope_part(sort);
        let scope = [self.bot, self.locale, self.owner, &filters, &order].join("\0");
        let size =
            usize::try_from(data["maxResults"].as_u64().unwrap_or(100)).map_err(|_| internal())?;
        let start = match text(&data["nextToken"]) {
            "" => 0,
            t => page::page_after(t, op, self.region, &scope)
                .and_then(|i| usize::try_from(i).ok())
                .filter(|i| *i <= items.len())
                .ok_or_else(|| invalid("The nextToken is not valid for this request."))?,
        };
        let end = start.saturating_add(size).min(items.len());
        let mut out = self.identity();
        if end < items.len() {
            out["nextToken"] = page::page_token(
                op,
                self.region,
                &scope,
                i64::try_from(end).map_err(|_| internal())?,
            )
            .into();
        }
        if self.kind == "slot" {
            for item in &mut items[start..end] {
                item["slotConstraint"] = item["valueElicitationSetting"]["slotConstraint"].clone();
                if let Some(prompt) = item["valueElicitationSetting"].get("promptSpecification") {
                    item["valueElicitationPromptSpecification"] = prompt.clone();
                }
            }
        }
        out[format!("{}Summaries", self.kind)] = Value::Array(items.drain(start..end).collect());
        Ok(out)
    }
}

// Match the catalog page scope for the two modeled string/list/map selectors.
fn scope_part(v: &Value) -> String {
    match v {
        Value::Null => "<nil>".into(),
        Value::Array(items) => format!(
            "[{}]",
            items.iter().map(scope_part).collect::<Vec<_>>().join(" ")
        ),
        Value::Object(items) => {
            let mut fields = items
                .iter()
                .map(|(k, v)| format!("{k}:{}", scope_part(v)))
                .collect::<Vec<_>>();
            fields.sort();
            format!("map[{}]", fields.join(" "))
        }
        _ => text(v).into(),
    }
}
