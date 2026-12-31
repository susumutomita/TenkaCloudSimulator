//! Authenticated native REST operations. The gateway validates the caller and
//! signing scope before passing its selected identity, never a body field.
use super::{Connection, Error, NS, Result, run};
use http::{Request, Response};
use tenka_sim_core::policy::{Decision, Identities};

const ROOT: &str = "/2020-05-31/distribution/";
pub(super) const DECL: &str = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n";
const ROUTE: &str = "Unsupported CloudFront distribution route, method or parameters.";

pub(super) fn fault(error: Error, invalid: &str) -> (u16, String) {
    let (status, code, message) = match error {
        Error::InvalidArgument => (400, "InvalidArgument", invalid),
        Error::AccessDenied => (
            403,
            "AccessDenied",
            "The selected identity cannot perform this CloudFront operation.",
        ),
        Error::NoSuchDistribution => (
            404,
            "NoSuchDistribution",
            "The distribution does not exist.",
        ),
        Error::NoSuchInvalidation => (
            404,
            "NoSuchInvalidation",
            "The invalidation does not exist.",
        ),
        Error::InvalidationBatchAlreadyExists => (
            400,
            "InvalidationBatchAlreadyExists",
            "That caller reference was used with different paths.",
        ),
        Error::TooManyInvalidationsInProgress => (
            400,
            "TooManyInvalidationsInProgress",
            "The local retained invalidation limit is 1000.",
        ),
        Error::Distribution(status, code, message) => (status, code, message),
        Error::Internal => (
            500,
            "InternalError",
            "CloudFront state could not be accessed.",
        ),
    };
    (
        status,
        format!(
            "<ErrorResponse xmlns=\"{NS}\"><Error><Code>{code}</Code><Message>{message}</Message></Error></ErrorResponse>"
        ),
    )
}

pub fn serve(
    db: &mut Connection,
    request: &Request<Vec<u8>>,
    selected: &str,
    fresh: impl FnOnce() -> Result<(String, String)>,
) -> Response<Vec<u8>> {
    let mut builder = Response::builder().header("content-type", "application/xml");
    let mut decision = None;
    let mut invalid = ROUTE;
    let result = (|| {
        if selected.is_empty() {
            return Err(Error::AccessDenied);
        }
        let policy = Identities::snapshot_in(db, selected).map_err(|_| Error::Internal)?;
        let uri = request.uri();
        if uri.query().is_some() || request.headers().contains_key("x-amz-target") {
            return Err(Error::InvalidArgument);
        }
        let path = uri
            .path()
            .strip_prefix(ROOT)
            .ok_or(Error::InvalidArgument)?;
        let mut parts = path.split('/');
        let id = parts.next().ok_or(Error::InvalidArgument)?;
        if parts.next() != Some("invalidation") {
            return Err(Error::InvalidArgument);
        }
        let get = match (request.method().as_str(), parts.next(), parts.next()) {
            ("POST", None, None) => None,
            ("GET", Some(key), None) => Some(key),
            _ => return Err(Error::InvalidArgument),
        };
        let item = run(
            db,
            id,
            get,
            request.body(),
            |action, arn| {
                let d = policy.decision(action, arn);
                decision = Some(d.as_str());
                invalid = if request.body().len() > 32768 {
                    "The request exceeds 32 KiB or is unreadable."
                } else if get.is_some() {
                    "This operation does not accept a body."
                } else {
                    "Invalid invalidation values."
                };
                d == Decision::Allowed
            },
            fresh,
        )?;
        Ok((get.is_none(), item))
    })();
    if let Some(value) = decision {
        builder = builder.header("x-simulator-iam-decision", value)
    }
    let (status, xml) = match result {
        Ok((created, item)) => {
            if created {
                builder =
                    builder.header("location", format!("{}/{}", request.uri().path(), item.id));
            }
            (if created { 201 } else { 200 }, item.xml())
        }
        Err(e) => fault(e, invalid),
    };
    builder
        .status(status)
        .body(format!("{DECL}{xml}").into_bytes())
        .expect("validated CloudFront header values")
}
