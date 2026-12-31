//! Network Manager device inventory has no site reference tracking.
use crate::{Service, dispatch::Fields, raw::Fault, value::Failure};
use serde_json::Value;

pub(super) fn device_check(service: &Service, name: &str, spec: &Value) -> bool {
    if service.definition().model != "networkmanager"
        || spec["Resource"] != "device"
        || spec["Parent"] != "GlobalNetworkId"
    {
        return false;
    }
    let check = match name {
        "CreateDevice" if spec["Kind"] == "create" => "networkmanager.CreateDevice.check",
        "UpdateDevice" if spec["Kind"] == "update" && spec["Lookup"] == "DeviceId" => {
            "networkmanager.UpdateDevice.check"
        }
        _ => return false,
    };
    spec["Check"] == check
        && spec.as_object().is_some_and(|fields| {
            fields
                .iter()
                .all(|(key, value)| key == "Check" || !service.is_callback(value))
        })
}

pub(super) fn validate(input: &Fields) -> Result<(), Failure> {
    if input.contains_key("SiteId") {
        return Err(Failure {
            fault: Fault::invalid("The simulator does not place devices at sites; omit SiteId."),
            code: Some("ValidationException".into()),
            fields: Fields::new(),
        });
    }
    Ok(())
}

#[cfg(all(
    test,
    any(feature = "all-services", feature = "service-networkmanager")
))]
#[test]
fn device_configuration_uses_only_the_two_declared_checks() {
    use crate::{Route, raw::Raw};
    let service = crate::load("networkmanager").unwrap();
    for name in ["CreateDevice", "UpdateDevice", "GetDevices"] {
        let Route::Declared { spec, .. } = service.route(name) else {
            panic!("missing {name}");
        };
        assert!(super::supported(&service, name), "{name}");
        assert_eq!(device_check(&service, name, spec), name != "GetDevices");
    }
    let fields = Fields::from([
        (
            "GlobalNetworkId".into(),
            Raw::String("global-network-0123456789abcdef0".into()),
        ),
        ("Model".into(), Raw::String("r2".into())),
    ]);
    validate(&fields).unwrap();
}
