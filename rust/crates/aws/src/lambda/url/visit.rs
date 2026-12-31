//! Local Lambda function URL traffic. The URL identifies a function, but its
//! resource policy must grant both invocation actions before code can run.
use crate::lambda::{Context, Error, Mode, Prepared, Result, policy, respond, store};
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension};
use serde_json::json;
use tenka_sim_rules::aws::REGIONS;
mod event;
mod response;
#[cfg(test)]
mod tests;

const LIMIT: usize = 256 << 10;
type Input = Request<Vec<u8>>;
type Output = Response<Vec<u8>>;

struct Target<'a> {
    region: &'a str,
    id: &'a str,
    path: &'a str,
}

fn target(r: &Input) -> Option<Target<'_>> {
    let rest = r.uri().path().strip_prefix("/_lambda-url/")?;
    let (region, rest) = rest.split_once('/')?;
    let (id, path) = rest.split_once('/').unwrap_or((rest, ""));
    (REGIONS.contains(&region)
        && id.len() == 32
        && id
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
        && matches!(
            r.method().as_str(),
            "GET" | "POST" | "PUT" | "PATCH" | "DELETE" | "HEAD" | "OPTIONS"
        ))
    .then_some(Target { region, id, path })
}

fn lookup(db: &Connection, t: &Target<'_>) -> Result<String> {
    db.query_row(
        "SELECT function_name FROM aws_lambda_urls WHERE region=? AND id=?",
        [t.region, t.id],
        |row| row.get(0),
    )
    .optional()?
    .ok_or_else(super::missing)
}

fn permitted(db: &mut Connection, t: &Target<'_>, name: &str) -> Result<store::Function> {
    let tx = db.transaction()?;
    if lookup(&tx, t)? != name {
        return Err(super::missing());
    }
    let (permissions, _) = policy::read(&tx, t.region, name)?;
    if !policy::allows_url(&permissions, t.region, name) {
        return Err(Error(
            "AccessDeniedException",
            concat!(
                "Forbidden. The resource policy of the function must allow both ",
                "lambda:InvokeFunctionUrl and lambda:InvokeFunction."
            )
            .into(),
        ));
    }
    let f = store::get(&tx, t.region, name)?;
    store::execution_role(&tx, &f.role)?;
    tx.commit()?;
    Ok(f)
}

fn refuse(status: u16, message: &str) -> Output {
    respond(status, Some(json!({"Message":message})))
}

fn invoke(context: &Context<'_>, r: &Input, t: &Target<'_>) -> Result<Prepared> {
    let name = {
        let db = context.db()?;
        lookup(&db, t)?
    };
    if r.body().len() > LIMIT {
        return Ok(Prepared::Ready(refuse(
            413,
            "A request to a local function URL may have at most 256 KiB.",
        )));
    }
    let event = match event::build(r, t, context.host.unix_millis(), context.sequence) {
        Ok(bytes) => bytes,
        Err(reason) => {
            return Ok(Prepared::Ready(refuse(
                400,
                &format!("The request cannot form a local Lambda event: {reason}."),
            )));
        }
    };
    // Recheck ownership and policy together after event construction. Release
    // the lock before the guest runs so it can use SDK clients in this process.
    let f = {
        let mut db = context.db()?;
        permitted(&mut db, t, &name)?
    };
    Ok(Prepared::run(f, event, Mode::Url))
}

pub(in crate::lambda) fn render(result: Result<tenka_sim_python::Execution>) -> Output {
    let Ok(result) = result else {
        return refuse(500, "Internal Server Error");
    };
    if !result.function_error
        && result.stopped.is_none()
        && let Some(reply) = response::parse(&result.payload)
    {
        return reply;
    }
    refuse(502, "Internal Server Error")
}

pub(in crate::lambda) fn handle(context: &Context<'_>, r: &Input) -> Prepared {
    let Some(t) = target(r) else {
        return Prepared::Ready(refuse(
            400,
            "Use an HTTP method and /_lambda-url/{region}/{url-id}/{path}.",
        ));
    };
    Prepared::Ready(match invoke(context, r, &t) {
        Ok(reply) => return reply,
        Err(Error("ResourceNotFoundException", _)) => {
            refuse(404, "This simulator has no such function URL.")
        }
        Err(Error("AccessDeniedException", message)) => {
            let mut reply = refuse(403, &message);
            reply.headers_mut().insert(
                "x-amzn-errortype",
                http::HeaderValue::from_static("AccessDeniedException"),
            );
            reply
        }
        Err(Error("ServiceException", _)) => refuse(500, "Internal Server Error"),
        Err(_) => refuse(502, "Internal Server Error"),
    })
}
