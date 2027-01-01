//! One query or one entity group transaction, executed by the account handler.
//! No embedded request is sent over the network.
use super::*;
use http::{HeaderMap, HeaderName, HeaderValue};
use std::{collections::BTreeSet, fmt::Write};

#[derive(Default)]
pub(super) struct Changes {
    scope: Option<(String, String)>,
    rows: BTreeSet<String>,
}
impl Changes {
    pub(super) fn add(&mut self, table: &str, partition: &str, row: &str) -> Result<()> {
        let (name, pk) = self
            .scope
            .get_or_insert_with(|| (table.into(), partition.into()));
        if !name.eq_ignore_ascii_case(table) || pk != partition {
            return Err(input(
                "All changes of a change set must be in one partition of one table.",
            ));
        }
        if !self.rows.insert(row.into()) {
            return Err(refuse(400, "InvalidDuplicateRow"));
        }
        Ok(())
    }
}
const PART: Error = input("A part of the batch is not an HTTP request.");
const BATCH: Error = input("The body is not a batch of multipart/mixed parts.");
struct Part<'a> {
    headers: HeaderMap,
    body: &'a str,
}
fn part(mut raw: &str) -> Result<Part<'_>> {
    let mut headers = HeaderMap::new();
    while !raw.is_empty() {
        let (line, tail) = raw.split_once('\n').unwrap_or((raw, ""));
        raw = tail;
        let line = line.trim_end_matches('\r');
        if line.is_empty() {
            break;
        }
        let (key, value) = line.split_once(':').ok_or(PART)?;
        let name = HeaderName::from_bytes(key.as_bytes()).map_err(|_| PART)?;
        let value = HeaderValue::from_str(value.trim()).map_err(|_| PART)?;
        if headers.try_insert(name, value).map_err(|_| PART)?.is_some() {
            return Err(PART);
        }
    }
    Ok(Part { headers, body: raw })
}
fn media(headers: &HeaderMap) -> Result<&str> {
    let value = headers
        .get("content-type")
        .ok_or(PART)?
        .to_str()
        .map_err(|_| PART)?;
    tenka_sim_wire::local::form_media_type(value.as_bytes()).ok_or(PART)?;
    Ok(value)
}
fn mixed(value: &str) -> bool {
    value
        .split(';')
        .next()
        .is_some_and(|m| m.trim().eq_ignore_ascii_case("multipart/mixed"))
}
fn parts<'a>(ty: &str, body: &'a str, limit: usize) -> Result<Vec<Part<'a>>> {
    if !mixed(ty) {
        return Err(BATCH);
    }
    let mut params = ty.split(';').skip(1);
    let (key, value) = params.next().and_then(|v| v.split_once('=')).ok_or(BATCH)?;
    if !key.trim().eq_ignore_ascii_case("boundary") || params.next().is_some() {
        return Err(BATCH);
    }
    let value = value.trim();
    let boundary = value
        .strip_prefix('"')
        .and_then(|v| v.strip_suffix('"'))
        .unwrap_or(value);
    if boundary.is_empty() || boundary.len() > 70 || !boundary.is_ascii() {
        return Err(BATCH);
    }
    let start = format!("--{boundary}");
    let end = format!("{start}--");
    let mut begin = None;
    let mut offset = 0;
    let mut result = Vec::new();
    for line in body.split_inclusive('\n') {
        let mark = line.trim_end_matches(['\r', '\n', ' ', '\t']);
        if mark == start || mark == end {
            if let Some(i) = begin {
                let data = &body[i..offset];
                result.push(part(
                    data.strip_suffix("\r\n")
                        .or_else(|| data.strip_suffix('\n'))
                        .unwrap_or(data),
                )?);
                if result.len() > limit {
                    return Ok(result);
                }
            }
            if mark == end {
                return Ok(result);
            }
            begin = Some(offset + line.len());
        }
        offset += line.len();
    }
    Err(BATCH)
}

fn execute(
    tx: &Transaction<'_>,
    host: &dyn Host,
    outer: &Input,
    p: &Part<'_>,
    changes: Option<&mut Changes>,
) -> Result<Reply> {
    if !media(&p.headers)?
        .split(';')
        .next()
        .unwrap_or("")
        .trim()
        .eq_ignore_ascii_case("application/http")
    {
        return Err(PART);
    }
    let (line, raw) = p.body.split_once('\n').unwrap_or((p.body, ""));
    let line = line.trim_end_matches('\r');
    if line.len() > 32768 {
        return Err(input("The address of a request in the batch is too long."));
    }
    let (method, address) = line
        .strip_suffix(" HTTP/1.1")
        .and_then(|s| s.split_once(' '))
        .ok_or(PART)?;
    if changes.is_none() && method != "GET" {
        return Err(input("A change must be in a change set."));
    }
    let authority = header(outer, "host")?.ok_or(HEADER)?;
    let target = if let Some(rest) = address
        .strip_prefix("http://")
        .or_else(|| address.strip_prefix("https://"))
    {
        let (origin, path) = rest.split_once('/').ok_or(URI)?;
        if !origin.eq_ignore_ascii_case(authority) {
            return Err(URI);
        }
        path
    } else {
        address.strip_prefix('/').unwrap_or(address)
    };
    let target = target
        .strip_prefix(&format!("_simulator/providers/azure-table/{ACCOUNT}/"))
        .or_else(|| target.strip_prefix(&format!("{ACCOUNT}/")))
        .unwrap_or(target);
    let (path, raw_query) = target.split_once('?').unwrap_or((target, ""));
    if path.contains('/') || target.contains('#') {
        return Err(URI);
    }
    let inner = part(raw)?;
    let mut req = Request::builder()
        .method(method)
        .body(inner.body.as_bytes().to_vec())
        .map_err(|_| PART)?;
    *req.headers_mut() = inner.headers;
    req.headers_mut().insert(
        "host",
        HeaderValue::from_str(authority).map_err(|_| HEADER)?,
    );
    if header(&req, "x-ms-version")?.is_some_and(|v| v != SERVICE.version) {
        return Err(VERSION);
    }
    serve(tx, host, &req, path, query(raw_query)?, changes)
}
fn write_answer(body: &mut String, boundary: &str, p: &Part<'_>, r: Reply) -> Result<()> {
    write!(body,"--{boundary}\r\nContent-Type: application/http\r\nContent-Transfer-Encoding: binary\r\n\r\nHTTP/1.1 {}\r\n",r.status()).map_err(|_|INTERNAL)?;
    if let Some(id) = p.headers.get("content-id") {
        write!(
            body,
            "Content-Id: {}\r\n",
            id.to_str().map_err(|_| INVALID)?
        )
        .map_err(|_| INTERNAL)?;
    }
    let mut names = r.headers().iter().collect::<Vec<_>>();
    names.sort_by_key(|(k, _)| k.as_str());
    for (k, v) in names {
        // The server writes its own names. These stand in the body.
        let name = k
            .as_str()
            .split('-')
            .map(|word| word[..1].to_ascii_uppercase() + &word[1..])
            .collect::<Vec<_>>()
            .join("-");
        write!(body, "{name}: {}\r\n", v.to_str().map_err(|_| INTERNAL)?).map_err(|_| INTERNAL)?;
    }
    body.push_str("\r\n");
    body.push_str(std::str::from_utf8(r.body()).map_err(|_| INTERNAL)?);
    body.push_str("\r\n");
    Ok(())
}

// The envelope is 202 even on refusal. Only the explicit commit flag allows
// the caller to persist the writes and the account's timestamp counter.
pub(super) fn run(
    tx: &Transaction<'_>,
    host: &dyn Host,
    req: &Input,
    q: Query,
) -> Result<(Reply, bool)> {
    if !q.is_empty() {
        return Err(because(
            400,
            "UnsupportedQueryParameter",
            "A batch has no query parameters.",
        ));
    }
    let raw = std::str::from_utf8(req.body()).map_err(|_| BATCH)?;
    let outer = parts(media(req.headers()).map_err(|_| BATCH)?, raw, 1)?;
    let [first] = outer.as_slice() else {
        return Err(input("A batch holds exactly one change set or one query."));
    };
    let ty = media(&first.headers)?;
    let is_set = mixed(ty);
    let entries = if is_set {
        parts(ty, first.body, 100)?
    } else {
        outer
    };
    if entries.is_empty() {
        return Err(input("The change set is empty."));
    }
    let id = tenka_sim_core::id::random_hex::<16>(host).map_err(|_| INTERNAL)?;
    let batch = format!("batchresponse_{id}");
    let inner = format!("changesetresponse_{id}");
    let boundary = if is_set { &inner } else { &batch };
    let mut changes = is_set.then(Changes::default);
    let mut body = String::new();
    let mut commit = true;
    for (i, p) in entries
        .iter()
        .enumerate()
        .skip(if entries.len() > 100 { 100 } else { 0 })
    {
        let result = if i >= 100 {
            Err(input(
                "The batch request operation exceeds the maximum 100 changes per change set.",
            ))
        } else {
            execute(tx, host, req, p, changes.as_mut())
        };
        match result {
            Ok(out) => write_answer(&mut body, boundary, p, out)?,
            Err(e) if e.status == 500 => return Err(e),
            Err(e) => {
                commit = false;
                body.clear();
                let place = if is_set {
                    format!("{i}:")
                } else {
                    String::new()
                };
                let reply = refusal(e, &place);
                write_answer(&mut body, boundary, p, reply)?;
                break;
            }
        }
    }
    write!(body, "--{boundary}--\r\n").map_err(|_| INTERNAL)?;
    if is_set {
        body = format!(
            "--{batch}\r\nContent-Type: multipart/mixed; boundary={inner}\r\n\r\n{body}\r\n--{batch}--\r\n"
        );
    }
    let answer = Response::builder()
        .status(202)
        .header("content-type", format!("multipart/mixed; boundary={batch}"))
        .body(body.into_bytes())
        .map_err(|_| INTERNAL)?;
    Ok((answer, commit))
}
