//! The registered operations of AWS Service Catalog. Provisioning a product
//! needs the local stacks and is not served yet.
use super::{Error, LocalTemplates, Request, plain};
use rusqlite::Transaction;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, Platform, fault, refuse, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::Failure,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "servicecatalog.CreatePortfolio.check",
        Hook::Check(portfolio),
    ),
    (
        "servicecatalog.DescribePortfolio.check",
        Hook::Check(english),
    ),
    ("servicecatalog.ListPortfolios.check", Hook::Check(english)),
    (
        "servicecatalog.UpdatePortfolio.check",
        Hook::Check(portfolio),
    ),
    ("servicecatalog.DeletePortfolio.handle", Hook::Handle(serve)),
    ("servicecatalog.CreateProduct.handle", Hook::Handle(serve)),
    (
        "servicecatalog.DescribeProductAsAdmin.handle",
        Hook::Handle(serve),
    ),
    ("servicecatalog.DescribeProduct.handle", Hook::Handle(serve)),
    ("servicecatalog.UpdateProduct.handle", Hook::Handle(serve)),
    ("servicecatalog.DeleteProduct.handle", Hook::Handle(serve)),
    (
        "servicecatalog.SearchProductsAsAdmin.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.CreateProvisioningArtifact.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.DescribeProvisioningArtifact.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.ListProvisioningArtifacts.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.UpdateProvisioningArtifact.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.DeleteProvisioningArtifact.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.AssociatePrincipalWithPortfolio.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.DisassociatePrincipalFromPortfolio.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.ListPrincipalsForPortfolio.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.AssociateProductWithPortfolio.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.DisassociateProductFromPortfolio.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.ListPortfoliosForProduct.handle",
        Hook::Handle(serve),
    ),
    ("servicecatalog.ListLaunchPaths.handle", Hook::Handle(serve)),
    (
        "servicecatalog.DescribeProvisionedProduct.handle",
        Hook::Handle(serve),
    ),
    (
        "servicecatalog.ScanProvisionedProducts.handle",
        Hook::Handle(serve),
    ),
    ("servicecatalog.DescribeRecord.handle", Hook::Handle(serve)),
];

struct Local<'a>(&'a dyn Platform);
impl LocalTemplates for Local<'_> {
    fn object(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        limit: usize,
    ) -> super::Result<String> {
        let data = self
            .0
            .object(tx, region, bucket, key, limit as i64)
            .map_err(|_| Error::Internal)?
            .ok_or_else(|| {
                Error::Refused("The template must be an existing object of at most 51,200 bytes in a local bucket of this Region.".into())
            })?;
        String::from_utf8(data)
            .map_err(|_| Error::Refused("The template is not valid: it is not UTF-8 text.".into()))
    }
    fn validate(&self, body: &str) -> super::Result<()> {
        self.0.template(body).map_err(|reason| {
            let reason: String = reason.chars().take(400).collect();
            Error::Refused(format!("The template is not valid: {reason}"))
        })
    }
}

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let operation = q.call.name;
    attach::plainly(
        q,
        input,
        |call| {
            let now = OffsetDateTime::parse(call.now, &Rfc3339).map_err(|_| Error::Internal)?;
            Request {
                region: call.region,
                account: call.account,
                principal: call.principal,
                // No provisioning runs in this process.
                busy: &|_, _| false,
                now_ms: (now.unix_timestamp_nanos() / 1_000_000) as i64,
                random: &mut || {
                    let mut bytes = [0; 13];
                    if (call.random)(&mut bytes) {
                        Ok(bytes)
                    } else {
                        Err(Error::Internal)
                    }
                },
                allowed: call.allow,
                templates: &Local(call.platform),
            }
            .run(call.tx, call.operation, call.input)
        },
        |error| refusal(operation, error),
    )
}

const INVALID: &str = "InvalidParametersException";

fn english(input: &mut Fields) -> Checked {
    if input.contains_key("AcceptLanguage") && text(input, "AcceptLanguage") != "en" {
        return Err(refuse(
            INVALID,
            "The simulator returns messages in English only (AcceptLanguage en).",
        ));
    }
    Ok(())
}

fn portfolio(input: &mut Fields) -> Checked {
    english(input)?;
    for member in ["DisplayName", "ProviderName", "Description"] {
        plain(text(input, member))
            .map_err(|_| refuse(INVALID, format!("{member} contains a control character.")))?;
    }
    Ok(())
}

fn refusal(operation: &str, error: Error) -> Option<Failure> {
    Some(match error {
        Error::AccessDeniedException | Error::Internal => return None,
        Error::Refused(reason) => refuse(INVALID, reason),
        Error::InvalidParametersException => refuse(
            INVALID,
            "One or more parameters have a value that AWS Service Catalog does not accept together.",
        ),
        Error::ResourceNotFoundException => fault(
            "notfound",
            "ResourceNotFoundException",
            "The portfolio, product, version or record was not found.",
        ),
        Error::LimitExceededException => refuse(
            "LimitExceededException",
            "The request passes a limit of AWS Service Catalog in this Region.",
        ),
        Error::ResourceInUseException => fault(
            "dependents",
            "ResourceInUseException",
            if operation == "DeletePortfolio" {
                "The portfolio has products or principals; disassociate them first."
            } else {
                "The product is associated with a portfolio; disassociate it first."
            },
        ),
        Error::UnknownOperationException => fault(
            "unsupported",
            "",
            "The simulator does not implement this operation.",
        ),
    })
}
