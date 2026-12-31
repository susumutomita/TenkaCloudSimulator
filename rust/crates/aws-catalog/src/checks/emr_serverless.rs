//! CreateApplication and UpdateApplication check only the incoming fields.
//! A retained image from an earlier request does not participate.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
};

pub(super) fn image_scope(input: &Fields) -> Result<(), Fault> {
    if input.contains_key("imageConfiguration")
        && let Some(Raw::Object(workers)) = input.get("workerTypeSpecifications")
        && workers.values().any(
            |worker| matches!(worker, Raw::Object(spec) if spec.contains_key("imageConfiguration")),
        )
    {
        return Err(Fault::invalid(
            "Specify imageConfiguration for all workers or per worker type, not both in the same request.",
        ));
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn checks_every_worker_but_allows_either_scope_alone() {
        let mut workers = Fields::new();
        workers.insert("Driver".into(), Raw::Object(Fields::new()));
        let mut request = Fields::new();
        request.insert("imageConfiguration".into(), Raw::Object(Fields::new()));
        request.insert(
            "workerTypeSpecifications".into(),
            Raw::Object(workers.clone()),
        );
        image_scope(&request).unwrap();

        let mut executor = Fields::new();
        executor.insert("imageConfiguration".into(), Raw::Object(Fields::new()));
        workers.insert("Executor".into(), Raw::Object(executor));
        request.insert("workerTypeSpecifications".into(), Raw::Object(workers));
        let error = image_scope(&request).unwrap_err();
        assert_eq!(error.kind, "validation");

        request.remove("imageConfiguration");
        image_scope(&request).unwrap();
    }
}
