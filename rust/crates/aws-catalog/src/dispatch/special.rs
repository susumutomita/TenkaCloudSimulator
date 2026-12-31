use super::*;

pub(super) fn cbor(s: &Service) -> Reply {
    let mut bytes = vec![0xa2];
    let message = format!(
        "The simulator reads {} requests only in the AWS JSON protocol.",
        s.definition().title
    );
    for text in ["__type", "UnknownOperationException", "message", &message] {
        bytes.extend([
            0x78,
            u8::try_from(text.len()).expect("bounded catalog title"),
        ]);
        bytes.extend(text.as_bytes());
    }
    Response::builder()
        .status(501)
        .header("smithy-protocol", "rpc-v2-cbor")
        .header("content-type", "application/cbor")
        .body(bytes)
        .unwrap()
}

pub(super) fn too_large(s: &Service, r: &Request<Vec<u8>>) -> Reply {
    let mut body = Fields::from([
        (
            "Message".into(),
            Raw::String("The configuration exceeds the simulator's 256 KiB request limit.".into()),
        ),
        ("Measure".into(), Raw::String("KILOBYTES".into())),
        ("Limit".into(), Raw::Number("256".into())),
    ]);
    let size = header(r, "content-length")
        .parse::<u64>()
        .unwrap_or_else(|_| {
            if r.headers().contains_key("transfer-encoding") {
                0
            } else {
                r.body().len() as u64
            }
        });
    if size > 0 {
        body.insert(
            "Size".into(),
            Raw::Number((size as f64 / 1024.).to_string()),
        );
    }
    Response::builder()
        .status(413)
        .header("x-amzn-errortype", "PayloadTooLargeException")
        .header("content-type", response::content_type(Some(s.model())))
        .body(raw::encode(&Raw::Object(body)).expect("valid size error"))
        .unwrap()
}
