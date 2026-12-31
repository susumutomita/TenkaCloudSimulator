// IAM and STS reject every ParseQuery error before checking the action or
// duplicate fields. form_urlencoded skips empty fields and tolerates bad escapes.
pub(crate) fn valid_form(bytes: &[u8]) -> bool {
    let mut fields = 1;
    bytes.iter().enumerate().all(|(i, &b)| match b {
        b'&' => {
            fields += 1;
            fields <= tenka_sim_rules::aws::MAX_QUERY_FIELDS
        }
        b';' => false,
        b'%' => bytes
            .get(i + 1..i + 3)
            .is_some_and(|pair| pair.iter().all(u8::is_ascii_hexdigit)),
        _ => true,
    })
}
