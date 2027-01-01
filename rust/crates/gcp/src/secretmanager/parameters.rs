//! Parameters, their versions and the rendering that puts secrets into them.
use super::*;
use crate::front::{empty, missing, one, wrong};
use crate::message::{Fields, Kind, enumeration};
use std::sync::LazyLock;

const MAX_VALUE: usize = 1 << 20;
const MAX_VALUE_BODY: usize = 3 << 19; // MAX_VALUE in base64
const MAX_REFERENCES: usize = 15;
const VALUES: Owner = Owner {
    values: "gcp_parameter_values",
    versions: "gcp_parameter_versions",
    parent: "parameter",
};

macro_rules! methods {
    ($(($verb:literal, $path:literal, $id:literal, $permission:literal, $query:expr, $body:expr)),* $(,)?) => {
        &[$((
            concat!($verb, " locations/*/parameters", $path),
            concat!("projects.locations.parameters.", $id),
            concat!("parametermanager.", $permission),
            $query,
            $body,
        )),*]
    };
}

const PAGE: &[&str] = &["pageSize", "pageToken"];
pub(super) const METHODS: &[Method] = methods![
    (
        "POST",
        "",
        "create",
        "parameters.create",
        &["parameterId"],
        MAX_METADATA
    ),
    ("GET", "/*", "get", "parameters.get", &[], 0),
    ("GET", "", "list", "parameters.list", PAGE, 0),
    (
        "PATCH",
        "/*",
        "patch",
        "parameters.update",
        &["updateMask"],
        MAX_METADATA
    ),
    ("DELETE", "/*", "delete", "parameters.delete", &[], 0),
    (
        "POST",
        "/*/versions",
        "versions.create",
        "parameterVersions.create",
        &["parameterVersionId"],
        MAX_VALUE_BODY
    ),
    (
        "GET",
        "/*/versions/*",
        "versions.get",
        "parameterVersions.get",
        &["view"],
        0
    ),
    (
        "GET",
        "/*/versions",
        "versions.list",
        "parameterVersions.list",
        PAGE,
        0
    ),
    (
        "PATCH",
        "/*/versions/*",
        "versions.patch",
        "parameterVersions.update",
        &["updateMask"],
        MAX_METADATA
    ),
    (
        "DELETE",
        "/*/versions/*",
        "versions.delete",
        "parameterVersions.delete",
        &[],
        0
    ),
    (
        "GET",
        "/*/versions/*:render",
        "versions.render",
        "parameterVersions.render",
        &[],
        0
    ),
];

const MEMBERS: &str = "The simulator does not have customer-managed encryption or policy members.";
const UNSPECIFIED: &str = "PARAMETER_FORMAT_UNSPECIFIED";
const UNFORMATTED: &str = "UNFORMATTED";
const PARAMETER: Fields = &[
    ("name", Kind::Text),
    ("createTime", Kind::Time),
    ("updateTime", Kind::Time),
    ("labels", Kind::Labels),
    (
        "format",
        Kind::Enum("format", &[UNSPECIFIED, UNFORMATTED, "YAML", "JSON"]),
    ),
];
const PARAMETER_VERSION: Fields = &[
    ("name", Kind::Text),
    ("createTime", Kind::Time),
    ("updateTime", Kind::Time),
    ("disabled", Kind::Flag),
    (
        "payload",
        Kind::Object(&[("data", Kind::Bytes), ("dataCrc32c", Kind::Int64)]),
    ),
];

pub(super) fn valid_id(id: &str) -> bool {
    (1..=63).contains(&id.len())
        && !id.starts_with('-')
        && id
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}

struct Parameter {
    seq: i64,
    name: String,
    spec: Map<String, Value>,
    created: i64,
    updated: i64,
}

impl Parameter {
    fn reply(&self) -> Value {
        let mut reply = self.spec.clone();
        reply.insert("name".into(), full(&self.name).into());
        reply.insert("createTime".into(), at(self.created));
        reply.insert("updateTime".into(), at(self.updated));
        reply.into()
    }
    fn save(&self, tx: &Transaction<'_>) -> Result<()> {
        one(tx.execute(
            "UPDATE gcp_parameters SET spec=?, updated=? WHERE seq=?",
            params![serde_json::to_string(&self.spec)?, self.updated, self.seq],
        )?)
    }
}

fn read(tx: &Transaction<'_>, rest: &str, values: &[&dyn ToSql]) -> Result<Vec<Parameter>> {
    let mut all: Vec<&dyn ToSql> = vec![&PROJECT];
    all.extend(values);
    tx.prepare(&format!(
        "SELECT seq, name, spec, created, updated FROM gcp_parameters WHERE project=? {rest}"
    ))?
    .query_and_then(all.as_slice(), |r| {
        Ok(Parameter {
            seq: r.get(0)?,
            name: r.get(1)?,
            spec: serde_json::from_str(r.get_ref(2)?.as_str().map_err(rusqlite::Error::from)?)?,
            created: r.get(3)?,
            updated: r.get(4)?,
        })
    })?
    .collect()
}

fn parameter(tx: &Transaction<'_>, name: &str) -> Result<Parameter> {
    read(tx, "AND name=?", &[&name])?
        .pop()
        .ok_or_else(|| missing(format!("Parameter [{}] not found.", full(name))))
}

struct Version {
    seq: i64,
    id: String,
    disabled: bool,
    created: i64,
    updated: i64,
}

impl Version {
    fn name(&self, parameter: &str) -> String {
        format!("{}/versions/{}", full(parameter), self.id)
    }
    fn reply(&self, parameter: &str) -> Value {
        let mut reply = json!({
            "name": self.name(parameter), "createTime": at(self.created), "updateTime": at(self.updated),
        });
        if self.disabled {
            reply["disabled"] = true.into();
        }
        reply
    }
}

const VERSION: &str =
    "SELECT seq, id, disabled, created, updated FROM gcp_parameter_versions WHERE parameter=?";
fn version_row(r: &rusqlite::Row<'_>) -> rusqlite::Result<Version> {
    Ok(Version {
        seq: r.get(0)?,
        id: r.get(1)?,
        disabled: r.get(2)?,
        created: r.get(3)?,
        updated: r.get(4)?,
    })
}

fn version(tx: &Transaction<'_>, name: &str, id: &str) -> Result<(Parameter, Version)> {
    let parameter = parameter(tx, name)?;
    let found = if id == LATEST {
        tx.query_row(
            &format!("{VERSION} ORDER BY seq DESC LIMIT 1"),
            [parameter.seq],
            version_row,
        )
    } else {
        tx.query_row(
            &format!("{VERSION} AND id=?"),
            params![parameter.seq, id],
            version_row,
        )
    };
    match found.optional()? {
        Some(version) => Ok((parameter, version)),
        None => Err(missing(format!(
            "Parameter Version [{}/versions/{id}] not found.",
            full(name)
        ))),
    }
}

/// The ID that a create method takes in its query.
fn new_id(c: &Call<'_>, member: &str) -> Result<String> {
    let id = c.query(member);
    if !valid_id(id) || id.eq_ignore_ascii_case(LATEST) {
        return Err(wrong(format!(
            "{member} must have 1 to 63 letters, digits, dashes and underscores, not begin with a dash and not be latest."
        )));
    }
    Ok(id.to_owned())
}

pub(super) fn answer(c: &Call<'_>) -> Result<Value> {
    let (verb, path) = c.call.key().split_once(' ').unwrap_or_default();
    let path = path.strip_prefix("locations/*/parameters").unwrap_or(path);
    let ids = &c.call.ids;
    let prefix = format!("locations/{}/parameters/", ids[0]);
    let name = format!("{prefix}{}", ids.get(1).map_or("", String::as_str));
    let id = ids.get(2).map_or("", String::as_str);
    match (verb, path) {
        ("POST", "") => create(c, &prefix),
        ("GET", "") => {
            let end = format!("{prefix}~");
            let all = c.transact(|m| {
                let within = "AND name>? AND name<? ORDER BY name";
                read(m.transaction(), within, &[&prefix, &end])
            })?;
            let key = |p: &Parameter| p.name.clone();
            front::list(&c.call.query, "parameters", MAX_PAGE, all, key, Parameter::reply)
        }
        ("GET", "/*") => c.transact(|m| Ok(parameter(m.transaction(), &name)?.reply())),
        ("PATCH", "/*") => patch(c, &name),
        ("DELETE", "/*") => c.transact(|m| {
            let tx = m.transaction();
            let p = parameter(tx, &name)?;
            let has_versions: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM gcp_parameter_versions WHERE parameter=?)",
                [p.seq],
                |r| r.get(0),
            )?;
            if has_versions {
                return Err(precondition(format!(
                    "Parameter [{}] has versions. Delete them first.",
                    full(&p.name)
                )));
            }
            one(tx.execute("DELETE FROM gcp_parameters WHERE seq=?", [p.seq])?)?;
            Ok(empty())
        }),
        ("POST", "/*/versions") => create_version(c, &name),
        ("GET", "/*/versions") => {
            let all: Vec<Version> = c.transact(|m| {
                let tx = m.transaction();
                let p = parameter(tx, &name)?;
                Ok(tx
                    .prepare(&format!("{VERSION} ORDER BY id"))?
                    .query_map([p.seq], version_row)?
                    .collect::<rusqlite::Result<_>>()?)
            })?;
            let (key, reply) = (|v: &Version| v.id.clone(), |v: &Version| v.reply(&name));
            front::list(&c.call.query, "parameterVersions", MAX_PAGE, all, key, reply)
        }
        ("GET", "/*/versions/*") => {
            // A number of the query is the one of the enum.
            let view = c.query("view");
            let view = match view.parse::<u64>() {
                _ if view.is_empty() => None,
                Ok(number) if view.starts_with(|c: char| c.is_ascii_digit()) => Some(number.into()),
                _ => Some(Value::from(view)),
            };
            let view = enumeration(view.as_ref(), "view", &["VIEW_UNSPECIFIED", "BASIC", "FULL"])?;
            c.transact(|m| {
                let (_, v) = version(m.transaction(), &name, id)?;
                let mut reply = v.reply(&name);
                if !v.disabled && view != "BASIC" {
                    reply["payload"] = payload(&m.get(Table::Parameter, v.seq)?);
                }
                Ok(reply)
            })
        }
        ("PATCH", "/*/versions/*") => patch_version(c, &name, id),
        ("DELETE", "/*/versions/*") => c.transact(|m| {
            let (_, v) = version(m.transaction(), &name, id)?;
            // Its value goes with it.
            one(m.transaction().execute(
                "DELETE FROM gcp_parameter_versions WHERE seq=?",
                [v.seq],
            )?)?;
            Ok(empty())
        }),
        ("GET", "/*/versions/*:render") => c.transact(|m| {
            let (p, v) = version(m.transaction(), &name, id)?;
            let name = v.name(&name);
            if v.disabled {
                return Err(precondition(format!(
                    "Parameter Version [{name}] is disabled."
                )));
            }
            let data = m.get(Table::Parameter, v.seq)?;
            let rendered = match text(&p.spec, "format") {
                UNFORMATTED => padded(&data),
                _ => padded(&render(m, &data)?),
            };
            Ok(json!({"parameterVersion": name, "payload": payload(&data), "renderedPayload": rendered}))
        }),
        _ => Err("a method without an answer".into()),
    }
}

fn create(c: &Call<'_>, prefix: &str) -> Result<Value> {
    let name = format!("{prefix}{}", new_id(c, "parameterId")?);
    let mut spec = c.decode("Parameter", MEMBERS, PARAMETER)?;
    spec.retain(|member, value| match member.as_str() {
        "labels" => value != &json!({}),
        member => member == "format",
    });
    if matches!(text(&spec, "format"), "" | UNSPECIFIED) {
        spec.insert("format".into(), UNFORMATTED.into());
    }
    let created = c.micros();
    c.transact(|m| {
        let (tx, times) = (m.transaction(), "created, updated");
        let seq = insert_named(
            tx,
            "gcp_parameters",
            "Parameter",
            &name,
            times,
            [&created, &created],
        )?;
        let p = Parameter {
            seq,
            name,
            spec,
            created,
            updated: created,
        };
        p.save(tx)?;
        Ok(p.reply())
    })
}

fn patch(c: &Call<'_>, name: &str) -> Result<Value> {
    let mut given = c.decode("Parameter", MEMBERS, PARAMETER)?;
    let (mask, now) = (c.query("updateMask").to_owned(), c.micros());
    c.transact(|m| {
        let tx = m.transaction();
        let mut p = parameter(tx, name)?;
        let mut mask = mask.as_str();
        if mask.is_empty() {
            // Then the members that the body has are changed.
            let format = text(&given, "format");
            if !matches!(format, "" | UNSPECIFIED) && format != text(&p.spec, "format") {
                return Err(wrong("The format of a parameter cannot be changed."));
            }
            mask = "labels";
            if let (None, Some(labels)) = (given.get(mask), p.spec.get(mask)) {
                given.insert(mask.into(), labels.clone());
            }
        }
        if given.get("labels") == Some(&json!({})) {
            given.remove("labels");
        }
        p.spec = message::merge(mask, &["labels"], PARAMETER, &p.spec, &given)?;
        p.updated = now;
        p.save(tx)?;
        Ok(p.reply())
    })
}

/// A place in a value where render puts a secret. The documents show it without
/// quotes and with either kind, which JSON escapes.
static REFERENCE: LazyLock<regex::bytes::Regex> = LazyLock::new(|| {
    regex::bytes::Regex::new(
        r#"__REF__\(\\?["']?//secretmanager\.googleapis\.com/([a-zA-Z0-9/_.:-]{1,600})\\?["']?\)"#,
    )
    .expect("a fixed expression")
});

/// Whether the first document of a text has the syntax of YAML, as Go's library
/// reads it. The parser here takes some texts that Go's refuses, and refuses
/// a closing bracket at the start of a line and a tab behind a colon.
fn is_yaml(data: &[u8]) -> bool {
    let Ok(text) = std::str::from_utf8(data) else {
        return false;
    };
    let text = text.strip_prefix('\u{feff}').unwrap_or(text);
    let is_control = |c: char| match c {
        '\t' | '\n' | '\r' | '\u{85}' => false,
        c => c.is_control() || matches!(c, '\u{feff}' | '\u{fffe}' | '\u{ffff}'),
    };
    let blank = [' ', '\n', '\r'];
    let mut directives = text.lines().take_while(|line| line.starts_with('%'));
    if text.contains(is_control)
        || text.trim_start_matches(blank).starts_with('\t')
        || directives.any(|line| line.starts_with("%YAML") && line.trim_end() != "%YAML 1.1")
    {
        return false;
    }
    parses(text) || {
        let text = text.replace(":\t", ": ");
        parses(&text.replace("\n]", "\n ]").replace("\n}", "\n }"))
    }
}

fn parses(text: &str) -> bool {
    use yaml_rust2::{Event, parser::Parser};
    let mut parser = Parser::new_from_str(text);
    loop {
        match parser.next_token() {
            Ok((Event::DocumentEnd | Event::StreamEnd, _)) => return true,
            Ok(_) => {}
            Err(_) => return false,
        }
    }
}

fn create_version(c: &Call<'_>, name: &str) -> Result<Value> {
    let id = new_id(c, "parameterVersionId")?;
    let given = c.decode("ParameterVersion", MEMBERS, PARAMETER_VERSION)?;
    let sent = given.get("payload").and_then(Value::as_object);
    let data = sent.map(|sent| bytes(sent, "data")).unwrap_or_default();
    if !(1..=MAX_VALUE).contains(&data.len()) {
        return Err(wrong(format!(
            "The payload of a parameter version must have 1 to {MAX_VALUE} bytes."
        )));
    }
    if !is_sum(sent.and_then(|sent| sent.get("dataCrc32c")), &data) {
        return Err(wrong(WRONG_SUM));
    }
    let now = c.micros();
    c.transact(|m| {
        let tx = m.transaction();
        let p = parameter(tx, name)?;
        let format = text(&p.spec, "format");
        let is_format = match format {
            "JSON" => serde_json::from_slice::<serde::de::IgnoredAny>(&data).is_ok(),
            "YAML" => is_yaml(&data),
            _ => true,
        };
        if !is_format {
            return Err(wrong(format!(
                "The payload is not {format}, which is the format of the parameter."
            )));
        }
        if format != UNFORMATTED && REFERENCE.find_iter(&data).nth(MAX_REFERENCES).is_some() {
            return Err(wrong(format!(
                "A parameter version has at most {MAX_REFERENCES} references to secrets."
            )));
        }
        let mut v = Version {
            seq: 0,
            id,
            disabled: given.get("disabled") == Some(&Value::Bool(true)),
            created: now,
            updated: now,
        };
        let taken: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_parameter_versions WHERE parameter=? AND id=?)",
            params![p.seq, v.id],
            |r| r.get(0),
        )?;
        if taken {
            return Err(exists(format!(
                "Parameter Version [{}] already exists.",
                v.name(name)
            )));
        }
        VALUES.room(tx, p.seq, data.len())?;
        v.seq = tx.query_row(
            "INSERT INTO gcp_parameter_versions(parameter, id, disabled, created, updated) VALUES(?,?,?,?,?) RETURNING seq",
            params![p.seq, v.id, v.disabled, v.created, v.updated],
            |r| r.get(0),
        )?;
        m.put(Table::Parameter, v.seq, &data)?;
        Ok(v.reply(name))
    })
}

fn patch_version(c: &Call<'_>, name: &str, id: &str) -> Result<Value> {
    let given = c.decode("ParameterVersion", MEMBERS, PARAMETER_VERSION)?;
    let is_masked = match c.query("updateMask") {
        "" => false,
        "disabled" => true,
        _ => {
            return Err(wrong(
                "updateMask must be disabled: nothing else of a parameter version can be changed.",
            ));
        }
    };
    let now = c.micros();
    c.transact(|m| {
        let (_, mut v) = version(m.transaction(), name, id)?;
        let sent = given.get("payload").and_then(Value::as_object);
        if let (false, Some(sent)) = (is_masked, sent)
            && bytes(sent, "data") != m.get(Table::Parameter, v.seq)?
        {
            return Err(wrong(
                "The payload of a parameter version cannot be changed.",
            ));
        }
        v.disabled = match given.get("disabled").and_then(Value::as_bool) {
            Some(disabled) => disabled,
            // Without a mask, a body that does not set the member leaves it.
            None => v.disabled && !is_masked,
        };
        v.updated = now;
        one(m.transaction().execute(
            "UPDATE gcp_parameter_versions SET disabled=?, updated=? WHERE seq=?",
            params![v.disabled, v.updated, v.seq],
        )?)?;
        Ok(v.reply(name))
    })
}

/// Puts the values of the secrets in the place of the references as they are:
/// the documents show that Google does not quote them.
fn render(m: &Material<'_>, data: &[u8]) -> Result<Vec<u8>> {
    let (mut out, mut end) = (Vec::with_capacity(data.len()), 0);
    for found in REFERENCE.captures_iter(data).take(MAX_REFERENCES) {
        let (Some(whole), Some(target)) = (found.get(0), found.get(1)) else {
            continue;
        };
        let target = String::from_utf8_lossy(target.as_bytes());
        let (name, id) = target
            .strip_prefix(&full(""))
            .and_then(|name| name.split_once("/versions/"))
            .ok_or_else(|| {
                wrong(format!(
                    "The reference to {} does not name a version of a secret of this project.",
                    message::quoted(&target, 300)
                ))
            })?;
        let (_, value) = secrets::value(m, name, id)?;
        out.extend_from_slice(&data[end..whole.start()]);
        out.extend_from_slice(&value);
        end = whole.end();
    }
    out.extend_from_slice(&data[end..]);
    Ok(out)
}
