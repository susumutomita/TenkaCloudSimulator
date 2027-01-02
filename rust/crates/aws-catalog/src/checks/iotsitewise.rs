//! SiteWise gateway metadata. Platform references do not contact devices.
use super::{Failure, Fault, Fields};
use crate::raw::Raw;

pub(super) fn gateway_platform(input: &Fields) -> Result<(), Failure> {
    // Shape validation handles member names. Go checks the number of choices.
    if matches!(input.get("gatewayPlatform"), Some(Raw::Object(platform)) if platform.len() == 1) {
        return Ok(());
    }
    Err(Failure {
        fault: Fault::invalid(
            "gatewayPlatform must name exactly one of greengrass, greengrassV2 or siemensIE.",
        ),
        code: Some("InvalidRequestException".into()),
        fields: Fields::new(),
    })
}

#[cfg(all(test, any(feature = "service-iotsitewise", feature = "all-services")))]
#[test]
fn gateway_registration_uses_the_sitewise_platform_check() {
    let service = crate::load("iotsitewise").unwrap();
    for name in ["CreateGateway", "DescribeGateway", "ListGateways"] {
        assert!(super::supported(&service, name), "{name}");
    }
    let crate::Route::Declared { spec, .. } = service.route("CreateGateway") else {
        panic!()
    };
    let validate = super::validator(&service, spec).unwrap();
    let fields = crate::raw::json_object(
        br#"{
        "gatewayName":"plant-edge",
        "gatewayPlatform":{"greengrassV2":{"coreDeviceThingName":"plant-core"}},
        "tags":{"team":"a"}
    }"#,
    )
    .unwrap();
    validate(&fields).unwrap();
}
