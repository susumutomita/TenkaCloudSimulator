use super::*;
use http::Request;

#[test]
fn local_path_and_query_use_the_sdk_encoding() {
    for (method, uri, expected) in [
        ("GET", "/", ""),
        ("GET", "/sample-bucket/region%3Dus-east-1/latest.txt", ""),
        ("GET", "/sample-bucket/a%20b%2B%E6%97%A5~%2520.txt", ""),
        (
            "GET",
            "/sample-bucket?list-type=2&prefix=a+b&delimiter=%2F",
            "delimiter=%2F&list-type=2&prefix=a%20b",
        ),
        (
            "PUT",
            "/sample-bucket?publicAccessBlock&x-id=PutPublicAccessBlock",
            "publicAccessBlock=&x-id=PutPublicAccessBlock",
        ),
        ("POST", "/sample-bucket/object?uploads", "uploads="),
        (
            "PUT",
            "/sample-bucket/object?uploadId=batch&partNumber=1",
            "partNumber=1&uploadId=batch",
        ),
    ] {
        let request = Request::builder()
            .method(method)
            .uri(uri)
            .body(Vec::new())
            .unwrap();
        assert_eq!(canonical_query(&request).unwrap(), expected);
    }
}

#[test]
fn canonical_fields_support_fixed_length_and_metadata() {
    let request = Request::put("/sample-bucket/item")
        .header("host", "localhost:8080")
        .header("content-length", "3")
        .header("x-amz-date", "20260616T120000Z")
        .header("x-amz-meta-label", "alpha  beta")
        .header("x-amz-meta-label", "gamma")
        .body(b"abc".to_vec())
        .unwrap();
    let headers = block(
        request.headers(),
        "content-length;host;x-amz-date;x-amz-meta-label",
        request.body().len(),
    )
    .unwrap();
    assert_eq!(headers,b"content-length:3\nhost:localhost:8080\nx-amz-date:20260616T120000Z\nx-amz-meta-label:alpha beta,gamma\n");
}

#[test]
fn signed_time_is_utc() {
    assert_eq!(signed_time("19700101T000003Z", "19700101").unwrap(), 3000);
}
