use super::*;

#[test]
fn a_site_is_authorized_as_it_was_named() {
    let outpost = "arn:aws:outposts:us-east-1:123456789012:outpost/op-1";
    assert_eq!(
        named_site("os-1", outpost),
        "arn:aws:outposts:us-east-1:123456789012:site/os-1"
    );
    let other = "arn:aws:outposts:eu-west-1:999999999999:site/os-1";
    assert_eq!(named_site(other, outpost), other);
}

#[test]
fn a_page_token_is_read_only_in_the_form_that_was_issued() {
    let digest = "0123456789abcdef";
    assert_eq!(list::token(digest, 12), "12##0123456789abcdef");
    assert_eq!(list::after("12##0123456789abcdef", digest), Some(12));
    for wrong in [
        "+12##0123456789abcdef",
        "012##0123456789abcdef",
        "-1##0123456789abcdef",
        "12##0123456789abcdee",
        "12#0123456789abcdef",
        "9223372036854775808##0123456789abcdef",
    ] {
        assert_eq!(list::after(wrong, digest), None, "{wrong}");
    }
}
