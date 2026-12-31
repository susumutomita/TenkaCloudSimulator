//! CreateApplication and UpdateApplication pass only incoming fields here.
use tenka_sim_aws_catalog::{
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use tenka_sim_rules::aws::emr_serverless;

pub fn image_scope(input: &Fields) -> Result<(), Failure> {
    let worker_image = match input.get("workerTypeSpecifications") {
        Some(Raw::Object(workers)) => workers.values().any(
            |worker| matches!(worker, Raw::Object(spec) if spec.contains_key("imageConfiguration")),
        ),
        _ => false,
    };
    emr_serverless::image_scope(input.contains_key("imageConfiguration"), worker_image)
        .map_err(|message| Fault::invalid(message).into())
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
        assert_eq!(error.fault.kind, "validation");

        request.remove("imageConfiguration");
        image_scope(&request).unwrap();
    }
}
