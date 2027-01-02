//! The hosted zones of Amazon Route 53 that the account of the operator already has.
//! Route 53 chooses the ID of a new zone, so a template that names an existing one
//! fits no zone that somebody creates in the emulator. Tenka creates each zone there
//! and puts one ID in the place of the other: the emulator's in templates and in
//! requests, the stated one in the answers.
use crate::{
    Input, Reply,
    browser::target,
    clock::Ctx,
    emulator::{Call, Emulator},
    failure::xml_text,
    form::{Form, escape_path},
    gate::Gate,
    ports::Zones,
    sign::payload_hash,
};
use anyhow::{Context as _, Result, anyhow, bail};
use http::{
    HeaderValue, Method, StatusCode, Uri,
    header::{CONTENT_LENGTH, LOCATION},
};
use regex::{Regex, bytes};
use roxmltree::{Document, Node};
use std::{
    borrow::Cow,
    collections::BTreeMap,
    sync::{Arc, LazyLock, OnceLock},
};

static STATED: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(Z[A-Z0-9]{1,31})=((?:[a-z0-9_-]{1,63}\.)+[a-z0-9-]{2,63})\.?$")
        .expect("a constant pattern")
});
static WORD: LazyLock<bytes::Regex> = LazyLock::new(|| {
    bytes::Regex::new(r"(?-u:\b)Z[A-Z0-9]{1,31}(?-u:\b)").expect("a constant pattern")
});
const ROOT: &str = "/2013-04-01/hostedzone";

type Ids = BTreeMap<String, String>;

pub struct HostedZones {
    emulator: Arc<Emulator>,
    /// The stated ID to the domain name.
    names: Ids,
    creating: Gate,
    /// The stated ID to the emulator's, and the other way.
    ids: OnceLock<(Ids, Ids)>,
}

impl HostedZones {
    /// Takes `<hosted zone ID>=<domain name>` assignments.
    pub fn new(emulator: Arc<Emulator>, zones: &[String]) -> Result<Self> {
        let mut names = Ids::new();
        for zone in zones {
            let parts = STATED.captures(zone).filter(|p| !names.contains_key(&p[1]));
            let Some(parts) = parts else {
                bail!("expected distinct --hosted-zone <hosted zone ID>=<domain name> assignments");
            };
            names.insert(parts[1].into(), format!("{}.", &parts[2]));
        }
        Ok(Self {
            emulator,
            names,
            creating: Gate::default(),
            ids: OnceLock::new(),
        })
    }

    /// Both directions after every zone exists. A later process finds the zones of an
    /// earlier one by their caller reference.
    fn ready(&self, ctx: &Ctx) -> Result<&(Ids, Ids)> {
        let _place = self.creating.write(ctx)?;
        if let Some(ids) = self.ids.get() {
            return Ok(ids);
        }
        let (mut local, mut stated) = (Ids::new(), Ids::new());
        for (id, name) in &self.names {
            let made = self.zone(ctx, id, name).with_context(|| {
                format!("tenka cannot create the hosted zone {id} in the AWS Emulator")
            })?;
            stated.insert(made.clone(), id.clone());
            local.insert(id.clone(), made);
        }
        Ok(self.ids.get_or_init(|| (local, stated)))
    }

    fn zone(&self, ctx: &Ctx, id: &str, name: &str) -> Result<String> {
        let reference = format!("tenka-hosted-zone-{id}");
        let by_name = format!("{ROOT}sbyname");
        let call = |call: Call<'_>, wanted: StatusCode| -> Result<String> {
            let call = call.header("content-type", "application/xml");
            let (data, status) = self.emulator.call(ctx, call)?;
            let text = String::from_utf8(data).unwrap_or_default();
            if status != wanted.as_u16() || Document::parse(&text).is_err() {
                bail!("HTTP {status} {}", code(&text));
            }
            Ok(text)
        };
        let question = Call::new("us-east-1", "route53", Method::GET, &by_name)
            .query(Form::of([("dnsname", name)]));
        let present = call(question, StatusCode::OK)?;
        let found = Document::parse(&present)?
            .descendants()
            .filter(|node| node.has_tag_name_local("HostedZone"))
            .find(|zone| {
                member(*zone, "Name") == name && member(*zone, "CallerReference") == reference
            })
            .map(|zone| bare(&member(zone, "Id")));
        if let Some(found) = found {
            return Ok(found);
        }
        let body = format!(
            "<CreateHostedZoneRequest xmlns=\"https://route53.amazonaws.com/doc/2013-04-01/\">\
             <Name>{}</Name><CallerReference>{}</CallerReference></CreateHostedZoneRequest>",
            xml_text(name),
            xml_text(&reference)
        );
        let create = Call::new("us-east-1", "route53", Method::POST, ROOT).body(body);
        let created = call(create, StatusCode::CREATED)?;
        let created = Document::parse(&created)?;
        let zone = created
            .descendants()
            .find(|node| node.has_tag_name_local("HostedZone"));
        let made = zone
            .map(|zone| bare(&member(zone, "Id")))
            .unwrap_or_default();
        let whole = WORD.find(made.as_bytes()).map(|word| word.as_bytes());
        if whole != Some(made.as_bytes()) {
            bail!("the answer has no ID");
        }
        Ok(made)
    }

    /// A text of a stack with the emulator's IDs. It is the text itself if that names
    /// none of the zones.
    pub fn localize<'a>(&self, ctx: &Ctx, text: &'a [u8]) -> Result<Cow<'a, [u8]>> {
        if !mentions(text, &self.names) {
            return Ok(Cow::Borrowed(text));
        }
        Ok(Cow::Owned(exchange(text, &self.ready(ctx)?.0)))
    }
}

trait Local {
    fn has_tag_name_local(&self, name: &str) -> bool;
}

impl Local for Node<'_, '_> {
    fn has_tag_name_local(&self, name: &str) -> bool {
        self.is_element() && self.tag_name().name() == name
    }
}

fn member(node: Node<'_, '_>, name: &str) -> String {
    let child = node.children().find(|child| child.has_tag_name_local(name));
    let text = child.and_then(|child| child.text());
    text.unwrap_or_default().into()
}

fn bare(id: &str) -> String {
    id.strip_prefix("/hostedzone/").unwrap_or(id).into()
}

/// The code of an error of an AWS REST API with XML.
fn code(text: &str) -> String {
    let Ok(document) = Document::parse(text) else {
        return String::new();
    };
    let root = document.root_element();
    let error = root.children().find(|n| n.has_tag_name_local("Error"));
    let code = error.map(|error| member(error, "Code")).unwrap_or_default();
    let code = code.split(':').next().unwrap_or_default();
    code.rsplit('#').next().unwrap_or_default().into()
}

/// Replaces each word that is a key of `ids`.
fn exchange(text: &[u8], ids: &Ids) -> Vec<u8> {
    let other = |word: &bytes::Captures<'_>| {
        let word = &word[0];
        let known = std::str::from_utf8(word).ok().and_then(|id| ids.get(id));
        known.map_or_else(|| word.to_vec(), |id| id.clone().into_bytes())
    };
    WORD.replace_all(text, other).into_owned()
}

fn exchanged(text: &str, ids: &Ids) -> String {
    String::from_utf8_lossy(&exchange(text.as_bytes(), ids)).into_owned()
}

/// Whether a word of a text is a key of `ids`.
fn mentions(text: &[u8], ids: &Ids) -> bool {
    WORD.find_iter(text)
        .any(|word| std::str::from_utf8(word.as_bytes()).is_ok_and(|id| ids.contains_key(id)))
}

impl Zones for HostedZones {
    fn enter(&self, ctx: &Ctx, request: &Input) -> Result<Input> {
        let (local, _) = self.ready(ctx)?;
        let uri = request.uri();
        let path = target::decoded(uri.path()).ok_or_else(|| anyhow!("invalid path"))?;
        let mut raw = exchanged(uri.path(), local);
        let changed = exchanged(&path, local);
        // An escape in front of an ID can hide the ID in the path as it was sent.
        if target::decoded(&raw).as_deref() != Some(&changed) {
            raw = escape_path(&changed);
        }
        let query = uri.query().map(|query| exchanged(query, local));
        let target = query.map_or(raw.clone(), |query| format!("{raw}?{query}"));
        let mut entered = request.clone();
        let body = exchange(request.body(), local);
        let headers = entered.headers_mut();
        if headers.contains_key(CONTENT_LENGTH) {
            headers.insert(CONTENT_LENGTH, body.len().into());
        }
        if headers.contains_key("x-amz-content-sha256") {
            headers.insert("x-amz-content-sha256", payload_hash(&body).parse()?);
        }
        *entered.uri_mut() = target.parse::<Uri>()?;
        *entered.body_mut() = body;
        Ok(entered)
    }

    fn template(&self, ctx: &Ctx, source: &[u8]) -> Result<Vec<u8>> {
        Ok(self.localize(ctx, source)?.into_owned())
    }

    /// A caller that has the emulator's ID, for example from an output of a stack,
    /// gets that one back.
    fn leave(&self, asked: &Input, answer: Reply) -> Reply {
        let Some((_, stated)) = self.ids.get() else {
            return answer; // `enter` failed, so nothing was exchanged.
        };
        let uri = asked.uri();
        let path = target::decoded(uri.path()).unwrap_or_default();
        let mut question = format!("{path}?{}\n", uri.query().unwrap_or_default()).into_bytes();
        question.extend_from_slice(asked.body());
        if mentions(&question, stated) {
            return answer;
        }
        let mut answer = answer.map(|body| exchange(&body, stated));
        answer.headers_mut().remove(CONTENT_LENGTH);
        let location = answer.headers().get(LOCATION);
        if let Some(location) = location
            .and_then(|value| HeaderValue::from_bytes(&exchange(value.as_bytes(), stated)).ok())
        {
            answer.headers_mut().insert(LOCATION, location);
        }
        answer
    }

    fn parameters(&self, ctx: &Ctx, form: &mut Form, body: Vec<u8>) -> Result<Vec<u8>> {
        let mut changes = Vec::new();
        for (name, values) in form.iter() {
            if !name.starts_with("Parameters.member.") || !name.ends_with(".ParameterValue") {
                continue;
            }
            let value = values.first().map_or("", String::as_str);
            let local = self.localize(ctx, value.as_bytes())?;
            if *local != *value.as_bytes() {
                changes.push((name.to_owned(), String::from_utf8(local.into_owned())?));
            }
        }
        if changes.is_empty() {
            return Ok(body);
        }
        for (name, value) in changes {
            form.set(name, value);
        }
        Ok(form.encode().into_bytes())
    }
}
