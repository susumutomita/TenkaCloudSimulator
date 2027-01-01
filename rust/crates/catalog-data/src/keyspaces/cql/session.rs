//! What a client said so far, and the answer to its next message.
use super::{
    Backend, MAX_MESSAGE, MAX_PREPARED, PER_ELEMENT, Place,
    change::together,
    login::{self, hex},
    plan::{MAX_LOGGED, MAX_UNLOGGED, too_many},
    read::Answer,
    statement::Verb,
    value::Env,
    view::{Kind, VERSION},
    wire::{Bound, Names, Options, Reader, Refusal, Shown, Writer, quoted, short, unequal},
    work::Work,
};
use std::collections::BTreeMap;

const STARTUP: u8 = 0x01;
const READY: u8 = 0x02;
const AUTHENTICATE: u8 = 0x03;
const OPTIONS: u8 = 0x05;
const SUPPORTED: u8 = 0x06;
const QUERY: u8 = 0x07;
const RESULT: u8 = 0x08;
const PREPARE: u8 = 0x09;
const EXECUTE: u8 = 0x0a;
const REGISTER: u8 = 0x0b;
const BATCH: u8 = 0x0d;
const AUTH_CHALLENGE: u8 = 0x0e;
const AUTH_RESPONSE: u8 = 0x0f;
const AUTH_SUCCESS: u8 = 0x10;

const LEVELS: [&str; 11] = [
    "ANY",
    "ONE",
    "TWO",
    "THREE",
    "QUORUM",
    "ALL",
    "LOCAL_QUORUM",
    "EACH_QUORUM",
    "SERIAL",
    "LOCAL_SERIAL",
    "LOCAL_ONE",
];

/// A request without its header.
pub struct Message {
    pub version: u8,
    pub opcode: u8,
    pub body: Vec<u8>,
    /// Bytes that `Backend::holds` was told for it.
    pub kept: usize,
}
pub struct Reply {
    pub opcode: u8,
    pub body: Vec<u8>,
}

pub struct Session {
    place: Place,
    started: bool,
    signed: bool,
    /// What the SigV4 plugin has to sign.
    nonce: Option<String>,
    /// The keyspace in use.
    keyspace: String,
}

/// Refuse the consistency levels that Amazon Keyspaces refuses.
fn level(level: usize, allowed: &[&str]) -> Result<(), Refusal> {
    let name = LEVELS
        .get(level)
        .map_or_else(|| level.to_string(), ToString::to_string);
    if allowed.contains(&name.as_str()) {
        return Ok(());
    }
    Err(Refusal::invalid(format!(
        "Consistency level {name} is not supported for this operation. Supported consistency levels are: {}",
        allowed.join(", ")
    )))
}

/// The identifier of a prepared statement is the statement itself with the
/// keyspace it was prepared in, so nothing is kept for it and it stays valid.
fn prepared(id: &[u8]) -> Result<(String, &[u8]), Refusal> {
    let end = id.iter().position(|byte| *byte == 0).ok_or_else(|| {
        let mut after = Writer::new(0);
        after.short(id.len());
        after.write(id);
        Refusal {
            after: after.data,
            ..Refusal::new(0x2500, "The statement was not prepared here.")
        }
    })?;
    let keyspace = String::from_utf8_lossy(&id[..end]).into_owned();
    Ok((keyspace, &id[end + 1..]))
}

impl Session {
    pub fn new(place: Place) -> Self {
        Self {
            place,
            started: false,
            signed: false,
            nonce: None,
            keyspace: String::new(),
        }
    }
    pub fn signed(&self) -> bool {
        self.signed
    }

    pub fn answer<B: Backend>(
        &mut self,
        backend: &mut B,
        message: &Message,
    ) -> Result<Reply, Refusal> {
        let mut out = Writer::new(message.version);
        let opcode = self.message(backend, message, &mut out)?;
        out.check()?;
        Ok(Reply {
            opcode,
            body: out.data,
        })
    }

    fn message<B: Backend>(
        &mut self,
        backend: &mut B,
        message: &Message,
        out: &mut Writer,
    ) -> Result<u8, Refusal> {
        let mut reader = Reader::new(&message.body);
        match message.opcode {
            OPTIONS => {
                out.short(3);
                for (name, values) in [
                    ("CQL_VERSION", &[VERSION][..]),
                    ("COMPRESSION", &[]),
                    ("PROTOCOL_VERSIONS", &["3/v3", "4/v4"]),
                ] {
                    out.text(name);
                    out.short(values.len());
                    for value in values {
                        out.text(value);
                    }
                }
                return Ok(SUPPORTED);
            }
            STARTUP if !self.started => return self.start(&mut reader, out),
            AUTH_RESPONSE if self.started && !self.signed => {
                let answer = reader.value().data.unwrap_or_default();
                return self.sign_in(backend, answer, out);
            }
            _ if !self.signed => {
                return Err(Refusal::protocol("The client has to sign in first."));
            }
            _ => {}
        }
        let caller = backend.caller().ok_or_else(Refusal::signed_out)?;
        let work = Work::new(&*backend, &self.place, caller, message.kept);
        let answer = match message.opcode {
            REGISTER => {
                register(&mut reader)?;
                return Ok(READY);
            }
            PREPARE => {
                let text = reader.long_bytes();
                reader.check()?;
                prepare(&work, &self.keyspace, text, out)?;
                return Ok(RESULT);
            }
            QUERY => {
                let text = reader.long_bytes();
                run(&work, &self.keyspace, text, reader)?
            }
            EXECUTE => {
                let (keyspace, text) = prepared(reader.short_bytes())?;
                run(&work, &keyspace, text, reader)?
            }
            BATCH => batch(&work, &self.keyspace, reader)?,
            other => {
                return Err(Refusal::protocol(format!(
                    "The simulator does not know the message 0x{other:02x}."
                )));
            }
        };
        answer.write(out);
        out.check()?;
        match answer {
            // A write is stored by now, and its answer is small.
            Answer::Rows(rows) if rows.read => {
                work.keep(out.data.len() - rows.body.data.len())?;
            }
            Answer::InUse(keyspace) => self.keyspace = keyspace,
            _ => {}
        }
        Ok(RESULT)
    }

    fn start(&mut self, reader: &mut Reader<'_>, out: &mut Writer) -> Result<u8, Refusal> {
        let mut options = BTreeMap::new();
        for _ in 0..reader.short() {
            if reader.failed() {
                break;
            }
            let name = reader.short_bytes();
            options.insert(name, reader.short_bytes());
        }
        let option = |name: &str| options.get(name.as_bytes()).copied().unwrap_or_default();
        if reader.failed() || !option("CQL_VERSION").starts_with(b"3.") {
            return Err(Refusal::protocol(format!(
                "STARTUP needs CQL_VERSION; the simulator has {VERSION}."
            )));
        }
        if !option("COMPRESSION").is_empty() {
            return Err(Refusal::protocol("The simulator offers no compression."));
        }
        self.started = true;
        out.text("org.apache.cassandra.auth.PasswordAuthenticator");
        Ok(AUTHENTICATE)
    }

    fn sign_in<B: Backend>(
        &mut self,
        backend: &mut B,
        answer: &[u8],
        out: &mut Writer,
    ) -> Result<u8, Refusal> {
        let proof = match &self.nonce {
            Some(nonce) => login::signature(answer, nonce, &self.place, backend.now()),
            None if answer == b"SigV4\0\0" => {
                let mut nonce = [0; 16];
                backend.random(&mut nonce)?;
                let nonce = hex(&nonce);
                out.bytes(Some(format!("nonce={nonce}").as_bytes()));
                self.nonce = Some(nonce);
                return Ok(AUTH_CHALLENGE);
            }
            None => login::password(answer),
        };
        if !proof.is_some_and(|proof| backend.sign_in(proof)) {
            return Err(Refusal::signed_out());
        }
        self.signed = true;
        out.bytes(None);
        Ok(AUTH_SUCCESS)
    }
}

/// The documentation says that no event is ever sent.
fn register(reader: &mut Reader<'_>) -> Result<(), Refusal> {
    for _ in 0..reader.short() {
        if reader.failed() {
            break;
        }
        let event = reader.short_bytes();
        if ![
            b"TOPOLOGY_CHANGE".as_slice(),
            b"STATUS_CHANGE",
            b"SCHEMA_CHANGE",
        ]
        .contains(&event)
        {
            return Err(Refusal::protocol(format!(
                "There is no event {}.",
                quoted(&String::from_utf8_lossy(event))
            )));
        }
    }
    reader.check()
}

fn prepare<B: Backend>(
    work: &Work<'_, B>,
    in_use: &str,
    text: &[u8],
    out: &mut Writer,
) -> Result<(), Refusal> {
    let statement = work.parse(text)?;
    if matches!(statement.verb, Verb::Use | Verb::Schema(..)) {
        return Err(Refusal::invalid(
            "The simulator prepares SELECT, INSERT, UPDATE, DELETE and BATCH only.",
        ));
    }
    let id = [in_use.as_bytes(), b"\0", text].concat();
    if id.len() > MAX_PREPARED {
        return Err(Refusal::invalid(format!(
            "The simulator prepares statements of at most {} bytes.",
            MAX_PREPARED - in_use.len() - 1
        )));
    }
    let planned = work.plan(&statement, in_use)?;
    out.int(4);
    out.short(id.len());
    out.write(&id);
    let table = planned.table.as_deref();
    out.metadata(table, &planned.marks, None, true);
    let answer = match (table, planned.parts.first()) {
        (Some(_), Some(plan)) => plan.answer.as_slice(),
        _ => &[],
    };
    out.metadata(table, answer, None, false);
    work.written(out)
}

/// Give the bind markers their values.
fn bind<'m, B: Backend>(
    work: &Work<'_, B>,
    marks: &[Shown],
    values: Vec<Bound<'m>>,
    names: Option<Names<'m>>,
) -> Result<Vec<Bound<'m>>, Refusal> {
    let given = values.len();
    let values = match names {
        Some(names) => {
            let of = names.into_iter().zip(values).collect::<BTreeMap<_, _>>();
            let find = |mark: &Shown| {
                of.get(mark.name.as_bytes()).copied().ok_or_else(|| {
                    Refusal::invalid(format!(
                        "There is no value for the bind marker {}.",
                        mark.name
                    ))
                })
            };
            marks.iter().map(find).collect::<Result<_, _>>()?
        }
        None => values,
    };
    if values.len() != marks.len() {
        return Err(unequal(marks.len(), given));
    }
    let (mut size, mut kept) = (0, 0);
    for (value, mark) in values.iter().zip(marks) {
        let bytes = value.data.map_or(0, <[u8]>::len);
        size += bytes;
        kept += bytes * if mark.of.is_scalar() { 1 } else { PER_ELEMENT };
    }
    // A name can stand for many markers.
    if size > MAX_MESSAGE {
        return Err(Refusal::invalid(format!(
            "The values of all bind markers have at most {MAX_MESSAGE} bytes in the simulator."
        )));
    }
    work.keep(kept)?;
    Ok(values)
}

/// Run one statement. `reader` still has its options.
fn run<B: Backend>(
    work: &Work<'_, B>,
    in_use: &str,
    text: &[u8],
    mut reader: Reader<'_>,
) -> Result<Answer, Refusal> {
    reader.check()?;
    let statement = work.parse(text)?;
    let Options {
        level: asked,
        values,
        names,
        page,
        state,
    } = reader.options(statement.markers);
    reader.check()?;
    match statement.verb {
        Verb::Use => return use_keyspace(work, &statement.keyspace),
        Verb::Schema(act, thing) => return work.change_schema(act, thing, &statement, in_use),
        _ => {}
    }
    let mut planned = work.plan(&statement, in_use)?;
    let values = bind(work, &planned.marks, values, names)?;
    let random = |bytes: &mut [u8]| work.backend.random(bytes);
    let env = Env {
        values,
        now: work.backend.now(),
        random: &random,
    };
    if statement.verb == Verb::Select {
        level(asked, &["ONE", "LOCAL_ONE", "LOCAL_QUORUM"])?;
        let plan = planned.parts.pop().ok_or_else(Refusal::store)?;
        return work.read(plan, &env, page, state).map(Answer::Rows);
    }
    level(asked, &["LOCAL_QUORUM"])?;
    let changes = planned
        .parts
        .iter()
        .map(|plan| plan.change(&env))
        .collect::<Result<Vec<_>, _>>()?;
    together(
        &changes,
        statement.verb != Verb::Batch || statement.unlogged,
    )?;
    work.change(&changes, env.seconds())
}

/// Run a BATCH message, whose statements have values of their own.
fn batch<B: Backend>(
    work: &Work<'_, B>,
    in_use: &str,
    mut reader: Reader<'_>,
) -> Result<Answer, Refusal> {
    let (kind, count) = (reader.byte(), reader.short());
    if kind > 1 {
        return Err(Refusal::invalid("The simulator does not write counters."));
    }
    if count > MAX_LOGGED || kind == 1 && count > MAX_UNLOGGED {
        return Err(too_many());
    }
    let now = work.backend.now();
    let random = |bytes: &mut [u8]| work.backend.random(bytes);
    let mut changes = Vec::new();
    for _ in 0..count {
        let (keyspace, text) = if reader.byte() == 0 {
            (in_use.to_owned(), reader.long_bytes())
        } else {
            prepared(reader.short_bytes())?
        };
        reader.check()?;
        let statement = work.parse(text)?;
        let (values, _) = reader.values(false, statement.markers);
        reader.check()?;
        if !matches!(statement.verb, Verb::Insert | Verb::Update | Verb::Delete) {
            return Err(Refusal::invalid(
                "A batch has INSERT, UPDATE and DELETE statements only.",
            ));
        }
        let planned = work.plan(&statement, &keyspace)?;
        let values = bind(work, &planned.marks, values, None)?;
        let env = Env {
            values,
            now,
            random: &random,
        };
        for plan in &planned.parts {
            changes.push(plan.change(&env)?);
        }
    }
    let asked = reader.short();
    let flags = reader.byte();
    if flags & !0x30 != 0 {
        return Err(Refusal::protocol(format!(
            "The simulator does not support the batch flags 0x{flags:02x}."
        )));
    }
    reader.check()?;
    level(asked, &["LOCAL_QUORUM"])?;
    together(&changes, kind == 1)?;
    work.change(&changes, now.div_euclid(1_000_000_000) as i64)
}

fn use_keyspace<B: Backend>(work: &Work<'_, B>, keyspace: &str) -> Result<Answer, Refusal> {
    work.allow("Select", &work.place.table("system_schema", "keyspaces"))?;
    let names = work.names(Kind::Keyspace)?;
    if !names
        .iter()
        .any(|name| name.first().is_some_and(|name| name == keyspace))
    {
        return Err(Refusal::invalid(format!(
            "Keyspace '{}' does not exist",
            short(keyspace, 100)
        )));
    }
    Ok(Answer::InUse(keyspace.into()))
}
