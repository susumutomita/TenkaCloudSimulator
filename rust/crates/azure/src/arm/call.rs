//! One request: its route, the caller, its parameters and its body.
use super::{
    Answer, BASE, Result, fail, internal, malformed,
    model::Parameter,
    query_refused,
    spec::{self, Bound, Kind, Name, Type, Values},
    store,
    value::{self, Decoder, same},
};
use http::Request;
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use rusqlite::{Connection, Transaction};
use serde_json::Value;
use std::{
    cell::RefCell,
    collections::{BTreeMap, HashMap},
};
use tenka_sim_core::Host;
use tenka_sim_rules::{
    azure::{OWNER, SUBSCRIPTION},
    policy::lower,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// The limit of a request body without a limit of its own.
const BODY: usize = 256 << 10;

pub(super) type Reply = (u16, Option<Value>, Vec<(&'static str, String)>);

pub(super) struct Call<'a> {
    pub bound: &'static Bound,
    pub request: &'a Request<Vec<u8>>,
    pub host: &'a dyn Host,
    pub subject: &'a str,
    pub values: Values,
    /// The names of the addressed resource and of its parents, outermost
    /// first.
    pub names: Vec<String>,
    pub group: String,
    /// The accepted query parameters by their names in lower case.
    pub params: BTreeMap<String, Value>,
    pub token: String,
    /// The checked body, null without one.
    pub body: Value,
    pub now: OffsetDateTime,
    /// A deployment only finds out what it would write.
    pub rehearsal: bool,
    /// Headers of the answer.
    pub headers: RefCell<Vec<(&'static str, String)>>,
    pub holding: RefCell<HashMap<(String, String), Holding>>,
}

/// For each resource that a reference of a document names, the elements that
/// name it.
pub(super) type Holding = BTreeMap<String, Vec<Value>>;

pub(super) fn uuid(host: &dyn Host) -> Result<String> {
    let mut b = [0; 16];
    host.random(&mut b).map_err(|_| internal())?;
    b[6] = b[6] & 15 | 64;
    b[8] = b[8] & 63 | 128;
    let text = format!("{:032x}", u128::from_be_bytes(b));
    Ok([
        &text[..8],
        &text[8..12],
        &text[12..16],
        &text[16..20],
        &text[20..],
    ]
    .join("-"))
}

/// The raw segments of a request path.
fn raw_parts(path: &str) -> impl Iterator<Item = &str> {
    let path = path.trim_matches('/');
    path.split('/').filter(move |_| !path.is_empty())
}

pub(super) fn prepare<'a>(
    host: &'a dyn Host,
    subject: &'a str,
    request: &'a Request<Vec<u8>>,
    operation: &mut Option<String>,
) -> Result<Call<'a>> {
    let parts = raw_parts(request.uri().path())
        .map(|part| {
            percent_decode_str(part)
                .decode_utf8()
                .ok()
                .filter(|text| {
                    !text.is_empty() && !text.contains('/') && value::percent_escapes(part)
                })
                .map(String::from)
        })
        .collect::<Option<Vec<_>>>()
        .ok_or_else(|| {
            fail(
                400,
                "InvalidRequestUri",
                "The request URI is not a valid ARM path.",
            )
        })?;
    let query: Vec<(String, String)> =
        form_urlencoded::parse(request.uri().query().unwrap_or_default().as_bytes())
            .into_owned()
            .collect();
    let versions: Vec<&str> = query
        .iter()
        .filter(|(key, _)| key == "api-version")
        .map(|(_, value)| value.as_str())
        .collect();
    let version = versions.first().copied().unwrap_or_default();
    let (found, known) = spec::route(request.method().as_str(), &parts, version);
    let (route, values) = found.ok_or_else(|| unmatched(&parts, known))?;
    let provider = route.provider();
    *operation = Some(format!("{}/{}", provider.namespace, route.id));
    if version.is_empty() {
        return Err(fail(
            400,
            "MissingApiVersionParameter",
            "The api-version query parameter (?api-version=) is required for all requests.",
        ));
    }
    if versions != [provider.version.as_str()] {
        return Err(fail(
            400,
            "InvalidApiVersionParameter",
            format!(
                "The api-version '{}' is invalid. The supported version for {} is '{}'.",
                versions.join(","),
                provider.namespace,
                provider.version
            ),
        ));
    }
    let bound = route.bound().ok_or_else(|| {
        fail(
            501,
            "NotImplemented",
            format!(
                "Operation {} of {} api-version {} is not implemented by the simulator.",
                route.id, provider.namespace, provider.version
            ),
        )
    })?;
    if subject.is_empty() {
        return Err(fail(
            401,
            "AuthenticationFailed",
            "Authentication failed. A valid simulator access token is required.",
        ));
    }
    let mut call = Call {
        bound,
        request,
        host,
        subject,
        group: values.get(&bound.group).cloned().unwrap_or_default(),
        names: Vec::new(),
        values,
        params: BTreeMap::new(),
        token: String::new(),
        body: Value::Null,
        now: OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)
            .map_err(|_| internal())?,
        rehearsal: false,
        headers: RefCell::default(),
        holding: RefCell::default(),
    };
    call.path()?;
    call.authorize()?;
    call.parameters(&query)?;
    call.decode(request.body())?;
    Ok(call)
}

fn unmatched(parts: &[String], known: bool) -> super::Failure {
    if known {
        return fail(
            405,
            "MethodNotAllowed",
            "The HTTP method is not allowed for this ARM path.",
        );
    }
    let namespace = parts
        .windows(2)
        .find(|pair| same(&pair[0], "providers"))
        .map(|pair| &pair[1]);
    match namespace {
        Some(name) if !spec::serves(name) => fail(
            400,
            "InvalidResourceNamespace",
            format!("The resource namespace '{name}' is invalid or not served by the simulator."),
        ),
        Some(name) => fail(
            404,
            "InvalidResourceType",
            format!(
                "The resource type could not be found in the namespace '{name}' for the simulator's api-version."
            ),
        ),
        None => fail(
            404,
            "NotFound",
            "The requested ARM path was not found on this simulator.",
        ),
    }
}

const PATH: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~')
    .remove(b'/')
    .remove(b'$')
    .remove(b'&')
    .remove(b'+')
    .remove(b',')
    .remove(b':')
    .remove(b';')
    .remove(b'=')
    .remove(b'@');
const QUERY: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~')
    .remove(b' ');

fn query_text(text: &str) -> String {
    utf8_percent_encode(text, QUERY)
        .to_string()
        .replace(' ', "+")
}

impl Call<'_> {
    /// Check the path parameters and keep the names among them.
    fn path(&mut self) -> Result<()> {
        for p in self
            .bound
            .op
            .parameters
            .iter()
            .filter(|p| p.place == "path")
        {
            value::parameter(p, self.values.get(&p.name).map_or("", String::as_str))?;
        }
        self.names = self
            .bound
            .names
            .iter()
            .map(|name| match name {
                Name::Fixed(word) => word.clone(),
                Name::Variable(name) => self.values.get(name).cloned().unwrap_or_default(),
            })
            .collect();
        Ok(())
    }

    /// The name of the action in an authorization error.
    fn action(&self) -> String {
        let verb = match self.bound.kind {
            Kind::Handler => return self.bound.action.clone(),
            Kind::Put | Kind::Patch => "write",
            Kind::Delete => "delete",
            _ => "read",
        };
        if self.target().group {
            return format!("Microsoft.Resources/subscriptions/resourceGroups/{verb}");
        }
        format!("{}/{verb}", self.target().full)
    }

    /// Only the owner gets to the subscription. A denied caller does not
    /// learn whether the resource exists.
    fn authorize(&self) -> Result<()> {
        let named = |variable: &str| self.values.get(variable).map_or("", String::as_str);
        let subscription = if !self.bound.subscription.is_empty() {
            named(&self.bound.subscription)
        } else if !self.bound.scope.is_empty() {
            let mut parts = named(&self.bound.scope).split('/');
            match parts.next() {
                Some(first) if same(first, "subscriptions") => parts.next().unwrap_or_default(),
                _ => "",
            }
        } else {
            SUBSCRIPTION
        };
        if same(subscription, SUBSCRIPTION) && self.subject == OWNER {
            return Ok(());
        }
        let scope: Vec<&str> = raw_parts(self.request.uri().path()).collect();
        Err(fail(
            403,
            "AuthorizationFailed",
            format!(
                "The client '{}' does not have authorization to perform action '{}' over scope '/{}' or the scope is invalid.",
                self.subject,
                self.action(),
                scope.join("/")
            ),
        ))
    }

    fn parameters(&mut self, query: &[(String, String)]) -> Result<()> {
        let id = &self.bound.id;
        for (at, (key, text)) in query.iter().enumerate() {
            let name = lower(key);
            if name == "api-version" {
                continue;
            }
            if query
                .iter()
                .enumerate()
                .any(|(other, (k, _))| other != at && k == key)
            {
                return Err(query_refused(format!(
                    "Query parameter '{key}' must appear once."
                )));
            }
            if self.bound.lists() && name == "$skiptoken" {
                self.token.clone_from(text);
                continue;
            }
            let p: &Parameter = self.bound.query(&name).ok_or_else(|| {
                query_refused(format!(
                    "Query parameter '{key}' is not an official parameter of {id}."
                ))
            })?;
            if !self.bound.accepts(&name) {
                return Err(query_refused(format!(
                    "Query parameter '{key}' of {id} is not supported by the simulator."
                )));
            }
            self.params.insert(name, value::parameter(p, text)?);
        }
        Ok(())
    }

    /// Check a request body and keep it.
    pub fn decode(&mut self, data: &[u8]) -> Result<()> {
        let large = self.bound.max_body > 0;
        let limit = if large { self.bound.max_body } else { BODY };
        if data.len() > limit {
            return Err(fail(
                413,
                "RequestEntityTooLarge",
                format!(
                    "Requests of this operation are limited to {} KiB by the simulator.",
                    limit >> 10
                ),
            ));
        }
        let blank = data.trim_ascii().is_empty();
        let Some(body) = self.bound.body() else {
            if !blank {
                return Err(malformed(format_args!(
                    "operation {} does not accept a request body.",
                    self.bound.id
                )));
            }
            return Ok(());
        };
        if blank {
            if !body.required {
                return Ok(());
            }
            return Err(malformed("the request content was empty."));
        }
        let raw = match serde_json::from_str(&String::from_utf8_lossy(data)) {
            Ok(Value::Null) => Value::Object(Default::default()),
            Ok(raw @ Value::Object(_)) => raw,
            _ => return Err(malformed("the body must be one JSON object.")),
        };
        let definition = spec::definition(&body.schema);
        self.body =
            Decoder::new(&self.bound.provider().model, large).decode(&definition, raw, "", 0)?;
        Ok(())
    }

    /// The type of the addressed resource. A handler has none.
    pub fn target(&self) -> &'static Type {
        self.bound.target().expect("an operation on a stored type")
    }

    /// A call for another resource on behalf of this one.
    pub fn inner(&self, bound: &'static Bound, names: Vec<String>) -> Call<'_> {
        Call {
            bound,
            request: self.request,
            host: self.host,
            subject: self.subject,
            values: Values::new(),
            names,
            group: self.group.clone(),
            params: BTreeMap::new(),
            token: String::new(),
            body: Value::Null,
            now: self.now,
            rehearsal: self.rehearsal,
            headers: RefCell::default(),
            holding: RefCell::default(),
        }
    }

    /// A request of the same caller for the resource that the variables of an
    /// official path name.
    pub fn on_behalf(&self, bound: &'static Bound, values: Values) -> Result<Call<'_>> {
        let mut call = self.inner(bound, Vec::new());
        call.group = values.get(&bound.group).cloned().unwrap_or_default();
        call.values = values;
        call.path()?;
        call.authorize()?;
        Ok(call)
    }

    pub fn uuid(&self) -> Result<String> {
        uuid(self.host)
    }

    /// The time of the request as RFC 3339 text.
    pub fn stamp(&self) -> String {
        self.now.format(&Rfc3339).unwrap_or_default()
    }

    pub fn group_key(&self) -> String {
        format!(
            "/subscriptions/{SUBSCRIPTION}/resourcegroups/{}",
            lower(&self.group)
        )
    }

    /// The key of the n-th resource among the addressed one and its parents.
    pub fn key_at(&self, n: usize) -> String {
        let mut key = self.group_key();
        if self.target().group {
            return key;
        }
        key.push_str("/providers/");
        key.push_str(&lower(&self.bound.provider().namespace));
        for (t, name) in self.target().chain().iter().zip(&self.names).take(n + 1) {
            key.push_str(&lower(&format!("/{}/{name}", t.leaf())));
        }
        key
    }

    pub fn key(&self) -> String {
        self.key_at(self.names.len().saturating_sub(1))
    }

    /// The key that holds the addressed type.
    pub fn parent_key(&self) -> String {
        let t = self.target();
        if t.group {
            format!("/subscriptions/{SUBSCRIPTION}")
        } else if t.parent().is_none() {
            self.group_key()
        } else {
            self.key_at(t.chain().len() - 2)
        }
    }

    pub fn name(&self) -> &str {
        self.names.last().map_or("", String::as_str)
    }

    /// The resource the way ARM errors name it, such as
    /// `Microsoft.Network/virtualNetworks/vnet/subnets/default`.
    pub fn display(&self) -> String {
        let mut out = self.bound.provider().namespace.clone();
        for (i, t) in self.target().chain().iter().enumerate() {
            out.push('/');
            out.push_str(t.leaf());
            if let Some(name) = self.names.get(i) {
                out.push('/');
                out.push_str(name);
            }
        }
        out
    }

    pub fn serve(self, db: &mut Connection) -> Result<Reply> {
        let tx = db.transaction()?;
        let (status, body) = self.execute(&tx)?;
        tx.commit()?;
        Ok((status, body, self.headers.into_inner()))
    }

    fn execute(&self, tx: &Transaction<'_>) -> Result<Answer> {
        if self.bound.kind == Kind::Handler {
            return super::hooks::handle(self, tx);
        }
        let t = self.target();
        if self.bound.through.is_some() {
            return self.through_reference(tx);
        }
        if !t.spec.within.is_empty() {
            return self.element(tx);
        }
        if t.spec.data_plane {
            return super::hooks::data_plane(self, tx);
        }
        match self.bound.kind {
            Kind::Put => self.put(tx),
            Kind::Get => {
                let found = self.read(tx)?;
                Ok((200, Some(self.observed(tx, found.document)?)))
            }
            Kind::Head => Ok((
                if store::find(tx, &self.key())?.is_some() {
                    204
                } else {
                    404
                },
                None,
            )),
            Kind::Patch => self.patch(tx),
            Kind::Delete => self.remove(tx),
            _ => self.list(tx),
        }
    }

    /// The address by which the client reached the simulator.
    pub fn origin(&self) -> String {
        let host = self
            .request
            .headers()
            .get("host")
            .and_then(|host| host.to_str().ok())
            .unwrap_or_default();
        format!("{}://{host}", tenka_sim_wire::scheme(self.request))
    }

    /// The external address of a path below the provider.
    pub fn external(&self, path: &str) -> String {
        format!("{}{BASE}{}", self.origin(), utf8_percent_encode(path, PATH))
    }

    /// The address of the next page, as ARM returns it.
    pub fn next_link(&self, token: &str) -> String {
        let uri = self.request.uri();
        let mut query: BTreeMap<String, String> =
            form_urlencoded::parse(uri.query().unwrap_or_default().as_bytes())
                .into_owned()
                // The token already stands after the skipped entries.
                .filter(|(key, _)| !value::any_of(key, &["api-version", "$skiptoken", "$skip"]))
                .collect();
        query.insert("api-version".into(), self.bound.provider().version.clone());
        query.insert("$skiptoken".into(), token.into());
        let query: Vec<String> = query
            .iter()
            .map(|(key, text)| format!("{}={}", query_text(key), query_text(text)))
            .collect();
        let path = percent_decode_str(uri.path()).decode_utf8_lossy();
        format!(
            "{}?{}",
            self.external(&format!("/{}", path.trim_matches('/'))),
            query.join("&")
        )
    }

    /// The number of entries for one page that `$top` asks for.
    pub fn page_size(&self) -> Result<usize> {
        match self.params.get("$top").and_then(Value::as_i64) {
            None => Ok(store::PAGE),
            Some(top) => usize::try_from(top)
                .ok()
                .filter(|n| *n > 0)
                .map(|n| n.min(store::LARGEST_PAGE))
                .ok_or_else(|| query_refused("Query parameter '$top' must be positive.")),
        }
    }

    /// Keep only what the official answer of the type has.
    pub fn projected(&self, document: Value) -> Value {
        let t = self.target();
        value::project(t.model(), &spec::definition(&t.response), document, 0)
    }
}

/// The key and the type of an ID in the subscription. The ID has to be the ID
/// of a resource as it is written: without a last slash, and without letters
/// whose lower case is a different name.
pub(super) fn parse_id(id: &str) -> Option<(String, String)> {
    let key = lower(id);
    let parts: Vec<&str> = key.strip_prefix('/')?.split('/').collect();
    if parts.len() < 4
        || key.ends_with('/')
        || parts[0] != "subscriptions"
        || parts[1] != SUBSCRIPTION
        || parts[2] != "resourcegroups"
        || !same(id, &key)
    {
        return None;
    }
    if parts.len() == 4 {
        return Some((key.clone(), "microsoft.resources/resourcegroups".into()));
    }
    if parts.len() < 8 || parts[4] != "providers" || !parts.len().is_multiple_of(2) {
        return None;
    }
    let kind: Vec<&str> = std::iter::once(parts[5])
        .chain(parts[6..].iter().step_by(2).copied())
        .collect();
    let kind = kind.join("/");
    Some((key, kind))
}
