//! Storage accounts, which the Blob and Queue services keep.
use super::Check;
use crate::arm::{Answer, Result, call::Call, fail};
use rusqlite::Transaction;
use serde_json::Value;

pub(super) fn rule(_: &str) -> Option<Check> {
    None
}

pub(super) fn serve(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    #[cfg(all(feature = "blob", feature = "queue"))]
    if call.request.method() == http::Method::GET
        && call.target().full == "Microsoft.Storage/storageAccounts"
    {
        use crate::arm::spec::Kind;
        match (call.bound.kind, call.bound.id.as_str()) {
            (Kind::Get, "StorageAccounts_GetProperties") => {
                let mut document = call.observed(tx, call.read(tx)?.document)?;
                account(call, tx, &mut document)?;
                return Ok((200, Some(document)));
            }
            (Kind::List, "StorageAccounts_List" | "StorageAccounts_ListByResourceGroup") => {
                let mut answer = call.list(tx)?;
                let rows = answer
                    .1
                    .as_mut()
                    .and_then(|page| page.get_mut("value"))
                    .and_then(Value::as_array_mut)
                    .ok_or_else(crate::arm::internal)?;
                for row in rows {
                    account(call, tx, row)?;
                }
                return Ok(answer);
            }
            _ => {}
        }
    }
    #[cfg(not(all(feature = "blob", feature = "queue")))]
    let _ = tx;
    Err(fail(
        501,
        "NotImplemented",
        format!(
            "The simulator runs without the data plane of {}.",
            call.target().full
        ),
    ))
}

pub(super) fn created(_: &Call<'_>, _: &Transaction<'_>) -> Result<()> {
    Ok(())
}

pub(super) fn released(_: &Transaction<'_>, _: &str, _: &str) -> Result<()> {
    Ok(())
}

pub(super) fn endpoints(_: &Call<'_>, _: &mut Value) {}

/// ARM owns the resource document. Blob and Queue share the owner-scoped
/// account registry. Never advertise an ARM row without its backing account.
#[cfg(all(feature = "blob", feature = "queue"))]
fn account(call: &Call<'_>, tx: &Transaction<'_>, document: &mut Value) -> Result<()> {
    use crate::arm::{
        internal,
        value::{assign, text},
    };
    let name = text(document, "name").to_owned();
    if !crate::blob::accounts::Account::at(tx, &name)
        .exists()
        .map_err(|_| internal())?
    {
        return Err(fail(
            501,
            "NotImplemented",
            "The storage account has no local data plane.",
        ));
    }
    let origin = call.origin();
    for (service, path) in [("blob", "azure"), ("queue", "azure-queue")] {
        assign(
            document,
            &format!("properties.primaryEndpoints.{service}"),
            format!("{origin}/_simulator/providers/{path}/{name}/"),
        );
    }
    Ok(())
}
