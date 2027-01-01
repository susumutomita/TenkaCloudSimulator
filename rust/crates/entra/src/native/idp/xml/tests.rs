use super::*;

fn read(document: &str) -> Result<Vec<Token>, Stop> {
    let mut reader = Reader::new(document.as_bytes());
    let mut tokens = Vec::new();
    loop {
        match reader.next() {
            Ok(token) => tokens.push(token),
            Err(Stop::End) => return Ok(tokens),
            Err(stop) => return Err(stop),
        }
    }
}

#[test]
fn prefixes_become_namespaces() {
    let tokens = read(
        "<a:r xmlns:a='urn:1' xmlns='urn:2' x='1' a:x='2'>\r\n<b xmlns=''/>&#x41;<![CDATA[<]]></a:r>",
    );
    let tokens = tokens.unwrap();
    let Token::Start(name, attributes) = &tokens[0] else {
        panic!("{tokens:?}")
    };
    assert_eq!(*name, Name::new("urn:1", "r"));
    assert_eq!(attributes[2].name, Name::new("", "x"));
    assert_eq!(attributes[3].name, Name::new("urn:1", "x"));
    assert_eq!(tokens[1], Token::Text("\n".into()));
    assert_eq!(
        tokens[2],
        Token::Start(
            Name::new("", "b"),
            vec![Attribute {
                name: Name::new("", "xmlns"),
                value: String::new()
            }]
        )
    );
    assert_eq!(tokens[4], Token::Text("A".into()));
    assert_eq!(tokens[5], Token::Text("<".into()));
}

#[test]
fn only_correct_documents_are_read() {
    for wrong in [
        "<a>",
        "<a></b>",
        "<a:b></c:b>",
        "</a>",
        "<a b></a>",
        "<a b=c></a>",
        "<a b='<'/>",
        "<a>&b;</a>",
        "<a>&#0;</a>",
        "<a>&lt</a>",
        "<a>]]></a>",
        "<a><!-- -- --></a>",
        "<a:b:c/>",
        "<1/>",
        "<a>\u{1}</a>",
        "<?xml version='1.1'?><a/>",
        "<?xml encoding='latin1'?><a/>",
        "<a><![CDATA[</a>",
        "<a b='c/>",
    ] {
        assert_eq!(read(wrong), Err(Stop::Invalid), "{wrong}");
    }
    assert!(
        read("<?xml version='1.0' encoding='UTF-8'?><!DOCTYPE a><é b='&#10;'/><!-- c -->").is_ok()
    );
}

#[test]
fn a_document_that_changes_when_it_is_written_is_not_stable() {
    let deep = |n: usize| "<a>".repeat(n) + &"</a>".repeat(n);
    let many: String = (0..65).map(|n| format!(" xmlns:p{n}='urn:p'")).collect();
    for right in [
        deep(64),
        "<x:a xmlns='urn:1' x:b='y' x:c='z'/>".into(),
        "text <a b c=d>& b".into(),
        "<!DOCTYPE a [<!ENTITY b '>'>]><a/>".into(),
        "<a>&#13;</a>".into(),
    ] {
        assert!(stable(right.as_bytes()), "{right}");
    }
    for wrong in [
        deep(65),
        format!("<a{many}/>"),
        "<a><![CDATA[]]></a>".into(),
        "<!DOCTYPE <!-- '".into(),
        "<a b:x='1' xmlns:b='urn:2' b:y='2' c:z='3'/>".into(),
    ] {
        assert!(!stable(wrong.as_bytes()), "{wrong}");
    }
}
