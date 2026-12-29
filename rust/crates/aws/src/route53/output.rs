use super::{input::Query, *};
use crate::roles::xml::escape;
pub(super) fn response(status: u16, root: &str, body: String) -> Reply {
    let doc = format!(
        "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<{root} xmlns=\"{NAMESPACE}\">{body}</{root}>"
    );
    Response::builder()
        .status(status)
        .header("content-type", "text/xml; charset=utf-8")
        .body(doc.into_bytes())
        .expect("constant Route53 response fields")
}
pub(super) fn failure(Error(code, message): Error) -> Reply {
    let status = match code {
        "InternalFailure" => 500,
        "NoSuchHostedZone" | "NoSuchChange" => 404,
        "AccessDenied" => 403,
        "NotImplemented" => 501,
        "HostedZoneAlreadyExists" => 409,
        _ => 400,
    };
    response(
        status,
        "ErrorResponse",
        format!(
            "<Error><Type>Sender</Type><Code>{code}</Code><Message>{}</Message></Error><RequestId>simulator</RequestId>",
            escape(&message)
        ),
    )
}
pub(super) fn delegation() -> String {
    format!(
        "<DelegationSet><NameServers><NameServer>{NS}</NameServer></NameServers></DelegationSet>"
    )
}
fn optional(tag: &str, text: &str) -> String {
    if text.is_empty() {
        String::new()
    } else {
        format!("<{tag}>{}</{tag}>", escape(text))
    }
}
impl Zone {
    pub(super) fn xml(&self) -> String {
        format!(
            "<HostedZone><Id>/hostedzone/{}</Id><Name>{}</Name><CallerReference>{}</CallerReference><Config>{}<PrivateZone>false</PrivateZone></Config><ResourceRecordSetCount>{}</ResourceRecordSetCount></HostedZone>",
            escape(&self.id),
            escape(&self.name),
            escape(&self.reference),
            optional("Comment", &self.comment),
            self.count
        )
    }
}
impl Receipt {
    pub(super) fn xml(&self) -> String {
        format!(
            "<ChangeInfo><Id>{}</Id><Status>{}</Status><SubmittedAt>{}</SubmittedAt>{}</ChangeInfo>",
            escape(&self.id),
            escape(&self.status),
            escape(&self.submitted_at),
            optional("Comment", &self.comment)
        )
    }
}
impl Record {
    fn write(&self, out: &mut String) {
        // Go encoding/xml groups repeated Value elements in one ResourceRecord.
        let _ = write!(
            out,
            "<ResourceRecordSet><Name>{}</Name><Type>{}</Type><TTL>{}</TTL><ResourceRecords><ResourceRecord>",
            escape(&self.name),
            self.kind,
            self.ttl.unwrap_or_default()
        );
        for value in &self.values {
            let _ = write!(out, "<Value>{}</Value>", escape(value));
        }
        out.push_str("</ResourceRecord></ResourceRecords></ResourceRecordSet>");
    }
}
pub(super) fn records(tx: &Transaction<'_>, id: &str, q: &Query) -> Result<String> {
    let (_, mut rr) = store::snapshot(tx, id)?;
    let limit = q.limit()?;
    let (name, kind) = (q.get("name"), q.get("type"));
    if !kind.is_empty() && (name.is_empty() || dns::number(kind) == 0) {
        return Err(invalid("type requires name and a supported DNS type."));
    }
    rr.sort_by_cached_key(Record::order);
    let offset = if name.is_empty() {
        0
    } else {
        let start = dns::order(&dns::owner(name, kind)?, kind);
        rr.partition_point(|r| r.order() < start)
    };
    let mut out = String::from("<ResourceRecordSets>");
    for r in rr.iter().skip(offset).take(limit) {
        r.write(&mut out);
    }
    let next = rr.get(offset + limit);
    let _ = write!(
        out,
        "</ResourceRecordSets><IsTruncated>{}</IsTruncated><MaxItems>{limit}</MaxItems>",
        next.is_some()
    );
    if let Some(r) = next {
        let _ = write!(
            out,
            "<NextRecordName>{}</NextRecordName><NextRecordType>{}</NextRecordType>",
            escape(&r.name),
            r.kind
        );
    }
    Ok(out)
}
pub(super) fn zones(tx: &Transaction<'_>, q: &Query) -> Result<String> {
    let limit = q.limit()?;
    let marker = q.get("marker");
    if !marker.is_empty() && !input::path_id(marker, 'Z') {
        return Err(invalid("Invalid zone marker."));
    }
    let mut stmt = tx.prepare("SELECT id FROM aws_route53_zones ORDER BY id")?;
    let ids = stmt
        .query_map([], |r| r.get::<_, String>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let offset = if marker.is_empty() {
        0
    } else {
        ids.binary_search_by(|s| s.as_str().cmp(marker))
            .map_err(|_| invalid("Unknown or stale zone marker."))?
    };
    let mut out = String::from("<HostedZones>");
    for id in ids.iter().skip(offset).take(limit) {
        out.push_str(&store::zone(tx, id)?.xml());
    }
    let next = ids.get(offset + limit);
    let _ = write!(
        out,
        "</HostedZones><Marker>{marker}</Marker><IsTruncated>{}</IsTruncated>",
        next.is_some()
    );
    if let Some(id) = next {
        out.push_str(&optional("NextMarker", id));
    }
    let _ = write!(out, "<MaxItems>{limit}</MaxItems>");
    Ok(out)
}
pub(super) fn answer(tx: &Transaction<'_>, q: &Query) -> Result<String> {
    let raw = q.get("hostedzoneid");
    let id = raw.strip_prefix("/hostedzone/").unwrap_or(raw);
    if !input::path_id(id, 'Z') {
        return Err(invalid("A hostedzoneid is required."));
    }
    let (label, kind) = (q.get("recordname"), q.get("recordtype"));
    let name = dns::owner(label, kind)?;
    if dns::number(kind) == 0 {
        return Err(invalid("Unsupported recordtype."));
    }
    let (zone, records) = store::snapshot(tx, id)?;
    let (code, data) = dns::resolve(&zone.name, &records, &name, kind)?;
    let mut out = format!(
        "<Nameserver>{NS}</Nameserver><RecordName>{}</RecordName><RecordType>{kind}</RecordType><RecordData>",
        escape(label)
    );
    for value in data {
        let _ = write!(out, "<RecordDataEntry>{}</RecordDataEntry>", escape(value));
    }
    let _ = write!(
        out,
        "</RecordData><ResponseCode>{code}</ResponseCode><Protocol>UDP</Protocol>"
    );
    Ok(out)
}
