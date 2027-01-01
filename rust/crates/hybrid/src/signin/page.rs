//! The sign-in page of the emulator, which Tenka fills in as a browser does. Any page
//! that it does not know completely is refused: a guess could send other fields.
use super::pools::Reserved;
use crate::{Reply, clock::Ctx, form::Form};
use anyhow::{Context as _, Result, anyhow, bail};
use http::{
    Method, Request, StatusCode,
    header::{CONTENT_TYPE, HOST, LOCATION},
};
use regex::Regex;
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
};

/// The part of HTML that is read. A start or end tag has quoted or plain attribute
/// values.
static TAG: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(concat!(
        r#"^<(/?)([a-zA-Z][a-zA-Z0-9]*)((?:[\t\n\x0c ]+[^\t\n\x0c "'<>/=]+"#,
        r#"(?:[\t\n\x0c ]*=[\t\n\x0c ]*(?:"[^"]*"|'[^']*'|[^\t\n\x0c "'<>=`]+))?)*)[\t\n\x0c ]*/?>"#
    ))
    .expect("a constant pattern")
});
static ATTRIBUTE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(concat!(
        r#"([^\t\n\x0c "'<>/=]+)(?:[\t\n\x0c ]*=[\t\n\x0c ]*"#,
        r#"(?:"([^"]*)"|'([^']*)'|([^\t\n\x0c "'<>=`]+)))?"#
    ))
    .expect("a constant pattern")
});
static REFERENCE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new("&(amp|lt|gt|quot|#[0-9]+|#x[0-9a-fA-F]+);").expect("a constant pattern")
});
/// What does not change what a browser sends, or what is looked at.
const ELEMENTS: &str = " html head title meta link style body main header footer section div p span h1 h2 h3 h4 h5 h6 a label br hr img strong em b i small ul ol li form input ";
const ATTRIBUTES: &str = " lang charset content rel href src alt id class for method action name type value autocomplete placeholder required autofocus ";
/// What a user fills in or presses, with its type.
const CONTROLS: [(&str, &str); 3] = [
    ("username", "text"),
    ("password", "password"),
    ("signInSubmitButton", "submit"),
];

fn unread(what: impl std::fmt::Display) -> anyhow::Error {
    anyhow!("the AWS Emulator's sign-in page has {what}, which Tenka does not read")
}

fn unescaped(text: &str) -> Result<String> {
    let mut wrong = false;
    let plain = REFERENCE.replace_all(text, |found: &regex::Captures<'_>| {
        let number = |digits: &str, base| {
            let letter = u32::from_str_radix(digits, base)
                .ok()
                .and_then(char::from_u32);
            letter.filter(|letter| *letter != '\0' && !('\u{80}'..'\u{a0}').contains(letter))
        };
        let letter = match &found[1] {
            "amp" => Some('&'),
            "lt" => Some('<'),
            "gt" => Some('>'),
            "quot" => Some('"'),
            other => match other.strip_prefix("#x") {
                Some(digits) => number(digits, 16),
                None => number(&other[1..], 10),
            },
        };
        wrong |= letter.is_none();
        letter.map_or_else(String::new, String::from)
    });
    if wrong || REFERENCE.replace_all(text, "").contains('&') {
        bail!(unread(
            "a character reference other than &amp; &lt; &gt; &quot; and a number"
        ));
    }
    Ok(plain.into_owned())
}

fn attributes(text: &str) -> Result<BTreeMap<String, String>> {
    let mut found = BTreeMap::new();
    for attribute in ATTRIBUTE.captures_iter(text) {
        let key = attribute[1].to_ascii_lowercase();
        let value = (2..=4)
            .find_map(|at| attribute.get(at))
            .map_or("", |v| v.as_str());
        if found.contains_key(&key) || !ATTRIBUTES.contains(&format!(" {key} ")) {
            bail!(unread(format_args!(
                "a repeated or unknown attribute {key}"
            )));
        }
        found.insert(key, unescaped(value)?);
    }
    Ok(found)
}

/// Returns what a browser sends from a sign-in page besides the user name and the
/// password. The page has one form, which posts to `address` and has each of the controls
/// once. Its address names no parameter that the query lacks or has with another value.
/// It can name fewer: the emulator leaves out `lang` and `nonce`. Every other control is
/// hidden and has a name of its own.
fn fields(page: &[u8], address: &str, query: &Form) -> Result<Form> {
    let page = String::from_utf8_lossy(page);
    let page = page.replace("\r\n", "\n").replace('\r', "\n");
    if page.contains('\0') {
        bail!(unread("a NUL character"));
    }
    let (mut fields, mut controls) = (Form::default(), BTreeSet::new());
    let (mut forms, mut open) = (0, false);
    let mut text = page.as_str();
    while let Some(at) = text.find('<') {
        text = &text[at..];
        if let Some(rest) = text.strip_prefix("<!--") {
            let (body, rest) = rest.split_once("-->").unwrap_or((">", ""));
            if body.starts_with('>') || body.starts_with("->") || body.contains("--!>") {
                bail!(unread("an unclear comment"));
            }
            text = rest;
            continue;
        }
        if text
            .get(..9)
            .is_some_and(|t| t.eq_ignore_ascii_case("<!doctype"))
        {
            let end = text
                .split_once('>')
                .ok_or_else(|| unread("an unclosed doctype"))?;
            text = end.1;
            continue;
        }
        // A "<" before anything else is text.
        let next = text.as_bytes().get(1);
        if !next.is_some_and(|c| matches!(c, b'/' | b'!' | b'?') || c.is_ascii_alphabetic()) {
            text = &text[1..];
            continue;
        }
        let Some(tag) = TAG.captures(text) else {
            bail!(unread("markup other than tags and comments"));
        };
        text = &text[tag[0].len()..];
        let name = tag[2].to_ascii_lowercase();
        if !ELEMENTS.contains(&format!(" {name} ")) {
            bail!(unread(format_args!("a <{name}> element")));
        }
        if &tag[1] == "/" {
            if name == "form" {
                if !open {
                    bail!(unread("the end of a form that is not open"));
                }
                open = false;
            }
            continue;
        }
        let stated = attributes(&tag[3])?;
        let stated = |name: &str| stated.get(name).map_or("", String::as_str);
        match name.as_str() {
            // Their content is text up to the end tag.
            "style" | "title" => text = &text[end(text, &name)?..],
            "form" => {
                forms += 1;
                let (action, named) = stated("action")
                    .split_once('?')
                    .unwrap_or((stated("action"), ""));
                let known = Form::parse(named)
                    .is_some_and(|named| named.iter().all(|(n, v)| v == query.all(n)));
                if forms > 1
                    || action != address
                    || !known
                    || !stated("method").eq_ignore_ascii_case("post")
                {
                    bail!(unread("a form other than its login form"));
                }
                open = true;
            }
            "input" => {
                let control = stated("name").to_owned();
                let wanted = CONTROLS.iter().find(|(name, _)| *name == control);
                let wanted = wanted.map_or("hidden", |(_, kind)| kind);
                if !open
                    || control.is_empty()
                    || !stated("type").eq_ignore_ascii_case(wanted)
                    || !controls.insert(control.clone())
                {
                    bail!(unread("a control that no user fills in"));
                }
                if control != "username" && control != "password" {
                    fields.set(control, stated("value"));
                }
            }
            _ => {}
        }
    }
    if open || !CONTROLS.iter().all(|(name, _)| controls.contains(*name)) {
        bail!("the AWS Emulator's sign-in page has no complete login form");
    }
    Ok(fields)
}

/// Where the end tag of an element with text begins.
fn end(text: &str, name: &str) -> Result<usize> {
    let close = format!("</{name}");
    let at = text.match_indices("</").map(|(at, _)| at).find(|at| {
        let tag = text.get(*at..at + close.len());
        let next = text.as_bytes().get(at + close.len());
        tag.is_some_and(|tag| tag.eq_ignore_ascii_case(&close))
            && next.is_some_and(|c| matches!(c, b'\t' | b'\n' | 0x0c | b' ' | b'/' | b'>'))
    });
    at.ok_or_else(|| unread(format_args!("an unclosed <{name}> element")))
}

impl Reserved {
    /// Signs a user in and returns the address to which the page sends the browser. Only
    /// a complete page and an answer with exactly one address count.
    pub fn enter(
        &self,
        ctx: &Ctx,
        domain: &str,
        query: &Form,
        user: &str,
        password: &str,
    ) -> Result<String> {
        let target = format!("/{domain}/login?{}", query.encode());
        let send = |method: Method, body: String, status: StatusCode| -> Result<Reply> {
            let mut request = Request::builder()
                .method(method)
                .uri(&target)
                .header(HOST, self.host());
            if !body.is_empty() {
                request = request.header(CONTENT_TYPE, "application/x-www-form-urlencoded");
            }
            let reply = self.page(ctx, request.body(body.into_bytes())?)?;
            if reply.status() != status {
                bail!(
                    "the AWS Emulator's sign-in page answered with status {}",
                    reply.status().as_u16()
                );
            }
            Ok(reply)
        };
        let page = send(Method::GET, String::new(), StatusCode::OK)?;
        let address = format!("https://{}/{domain}/login", self.host());
        let mut filled = fields(page.body(), &address, query)?;
        filled.set("username", user);
        filled.set("password", password);
        let reply = send(Method::POST, filled.encode(), StatusCode::FOUND)?;
        let mut targets = reply.headers().get_all(LOCATION).iter();
        let first = targets.next().and_then(|target| target.to_str().ok());
        first
            .filter(|_| targets.next().is_none())
            .map(str::to_owned)
            .context("the AWS Emulator's sign-in page did not name one address")
    }
}

#[test]
fn only_a_complete_login_form_is_filled_in() {
    let query = Form::of([("client_id", "c"), ("nonce", "n")]);
    let address = "https://127.0.0.1:1/desk/login";
    let page = |inputs: &str| {
        format!(
            "<!DOCTYPE html><html><head><title>a < b</title></head><body><!-- form -->\
             <form method=\"POST\" action=\"{address}?client_id=c\">{inputs}</form></body></html>"
        )
    };
    let whole = "<input type='hidden' name=_csrf value='a&amp;b'><input name=username type=text>\
                 <input name=\"password\" type=\"password\" required/>\
                 <input type=\"submit\" name=\"signInSubmitButton\" value=\"Sign in\">";
    let read = |page: &str| fields(page.as_bytes(), address, &query);
    let filled = read(&page(whole)).unwrap();
    assert_eq!(filled.get("_csrf"), "a&b");
    assert_eq!(filled.get("signInSubmitButton"), "Sign in");
    assert!(!filled.has("username"));
    for wrong in [
        page("<input name=username type=text>"),
        page(&format!("{whole}<input name=code type=text>")),
        page(&format!("{whole}<select name=a>")),
        page(&format!("{whole}<input name=a type=hidden value='&nbsp;'>")),
        page(whole).replace("client_id=c", "client_id=d"),
        page(whole).replace("/desk/", "/other/"),
        page(whole) + "<form method=post>",
    ] {
        assert!(read(&wrong).is_err(), "{wrong}");
    }
}
