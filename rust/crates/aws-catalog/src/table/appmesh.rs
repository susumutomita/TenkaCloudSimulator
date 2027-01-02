//! App Mesh virtual service metadata. Provider-backed routing is unsupported.
use super::{Failure, Fields, Service, Validator, Value, text};
use crate::raw::{Fault, Raw};

impl Service {
    pub fn with_service_checks(mut self) -> Self {
        if self.definition().model == "appmesh" {
            self.input_check = Some(resolve);
        }
        let own = crate::attach::own(&self.definition().model);
        self.attach(&own)
            .expect("the sites of this crate's functions")
    }
}

fn resolve(name: &str, spec: &Value) -> Option<Validator> {
    if text(spec, "Resource") != "virtualService" || text(spec, "Parent") != "meshName" {
        return None;
    }
    match (name, text(spec, "Kind"), text(spec, "Check")) {
        ("CreateVirtualService", "create", "appmesh.CreateVirtualService.check")
        | ("UpdateVirtualService", "update", "appmesh.UpdateVirtualService.check") => {
            Some(virtual_service)
        }
        _ => None,
    }
}

fn virtual_service(input: &Fields) -> Result<(), Failure> {
    if let Some(Raw::Object(spec)) = input.get("spec")
        && !matches!(spec.get("provider"), None | Some(Raw::Null))
    {
        return Err(Failure {
            fault: Fault::invalid(
                "The simulator does not support virtual service providers; create the virtual service without spec.provider.",
            ),
            code: Some("BadRequestException".into()),
            fields: Fields::new(),
        });
    }
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-appmesh")))]
#[test]
fn virtual_service_checks_are_registered_for_both_writes() {
    let service = crate::load("appmesh").unwrap().with_service_checks();
    for name in ["CreateVirtualService", "UpdateVirtualService"] {
        assert!(super::supported(&service, name));
        let crate::Route::Declared { spec, .. } = service.route(name) else {
            panic!()
        };
        let validate = super::validator(&service, spec).unwrap();
        for input in ["{}", r#"{"spec":{}}"#, r#"{"spec":{"provider":null}}"#] {
            validate(&crate::raw::json_object(input.as_bytes()).unwrap()).unwrap();
        }
        for input in [
            r#"{"spec":{"provider":{}}}"#,
            r#"{"spec":{"provider":{"virtualNode":{"virtualNodeName":"web"}}}}"#,
        ] {
            let err = validate(&crate::raw::json_object(input.as_bytes()).unwrap()).unwrap_err();
            assert_eq!(err.code.as_deref(), Some("BadRequestException"));
            assert_eq!(err.fault.kind, "validation");
            assert_eq!(
                err.fault.message,
                "The simulator does not support virtual service providers; create the virtual service without spec.provider."
            );
        }
    }
}
