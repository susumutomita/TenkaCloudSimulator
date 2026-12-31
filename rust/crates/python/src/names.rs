pub fn package_metadata(name: &str) -> bool {
    let mut parts = name.rsplit('/');
    parts.next() == Some("requirements.txt") || parts.any(|part| part.ends_with(".dist-info"))
}

pub(crate) fn handler_path(handler: &str) -> Option<String> {
    let (module, _) = handler.rsplit_once('.')?;
    for part in handler.split('.') {
        let mut bytes = part.bytes();
        if !(bytes
            .next()
            .is_some_and(|b| b.is_ascii_alphabetic() || b == b'_')
            && bytes.all(|b| b.is_ascii_alphanumeric() || b == b'_'))
        {
            return None;
        }
    }
    Some(format!("{}.py", module.replace('.', "/")))
}
