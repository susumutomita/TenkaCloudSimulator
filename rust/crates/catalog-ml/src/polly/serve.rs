//! The registered operations of Amazon Polly. Nothing is synthesized.
use super::{Attributes, Error, arn, check_token, delete, get, list, put, voices};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, Plain, refuse},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    value::{Failure, stamp},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("polly.PutLexicon.handle", Hook::Handle(serve)),
    ("polly.GetLexicon.handle", Hook::Handle(serve)),
    ("polly.ListLexicons.handle", Hook::Handle(serve)),
    ("polly.DeleteLexicon.handle", Hook::Handle(serve)),
    ("polly.DescribeVoices.handle", Hook::Handle(serve)),
];

fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    attach::plainly(q, input, run, |refusal| refusal)
}

/// None is a request that IAM denied, or a store that failed.
type Served<T> = std::result::Result<T, Option<Failure>>;

fn refused(error: Error) -> Option<Failure> {
    match error {
        Error::Database(_) => None,
        Error::Rejected(code, message) => Some(refuse(code, message)),
    }
}

fn run(call: &Plain<'_, '_>) -> Served<Value> {
    let name = call.input["Name"].as_str().unwrap_or_default();
    let token = call.input["NextToken"].as_str().unwrap_or_default();
    let action = format!("polly:{}", call.operation);
    let allow = |resource: &str| {
        if (call.allow)(&action, resource) {
            Ok(())
        } else {
            Err(None)
        }
    };
    let own = arn(call.region, call.account, name);
    match call.operation {
        "DescribeVoices" => {
            allow("*")?;
            if !token.is_empty() {
                return Err(Some(refuse(
                    "InvalidNextTokenException",
                    "The NextToken is invalid: DescribeVoices returns a single page.",
                )));
            }
            Ok(json!({"Voices": voices::describe(call.region, call.input)}))
        }
        "ListLexicons" => {
            check_token(token).map_err(refused)?;
            allow("*")?;
            let mut lexicons = Vec::new();
            for (name, attributes) in list(call.tx, call.region, token).map_err(refused)? {
                let own = arn(call.region, call.account, &name);
                lexicons.push(json!({"Name": name, "Attributes": view(&attributes, &own)?}));
            }
            Ok(json!({"Lexicons": lexicons}))
        }
        "GetLexicon" => {
            allow(&own)?;
            let (content, attributes) = get(call.tx, call.region, name).map_err(refused)?;
            Ok(json!({
                "Lexicon": {"Name": name, "Content": content},
                "LexiconAttributes": view(&attributes, &own)?,
            }))
        }
        "DeleteLexicon" => {
            allow(&own)?;
            delete(call.tx, call.region, name).map_err(refused)?;
            Ok(json!({}))
        }
        _ => {
            allow(&own)?;
            let now = OffsetDateTime::parse(call.now, &Rfc3339).map_err(|_| None)?;
            let at = (now.unix_timestamp_nanos() / 1_000_000) as i64;
            let content = call.input["Content"].as_str().unwrap_or_default();
            put(call.tx, call.region, name, content, at).map_err(refused)?;
            Ok(json!({}))
        }
    }
}

fn view(attributes: &Attributes, arn: &str) -> Served<Value> {
    let modified =
        OffsetDateTime::from_unix_timestamp_nanos(i128::from(attributes.modified_ms) * 1_000_000)
            .map_err(|_| None)?;
    Ok(json!({
        "Alphabet": attributes.alphabet, "LanguageCode": attributes.language,
        "LastModified": stamp::format(modified), "LexiconArn": arn,
        "LexemesCount": attributes.lexemes, "Size": attributes.size,
    }))
}
