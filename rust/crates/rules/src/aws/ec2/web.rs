//! The public address of an instance. A browser or a scoring host outside AWS
//! uses `http://{public DNS name}:{port}/{path}`, which has no address here. The
//! simulator answers at `/_ec2/{region}/{instance-id}/{port}/{path}` instead.
use crate::apigateway::{EVENT_LIMIT, application_header, http_method};
use alloc::{format, string::String, vec::Vec};
use core::{net::IpAddr, time::Duration};

pub const PATH: &str = "/_ec2/";
/// One answer of the web server in the instance.
pub const ANSWER: usize = 512 << 10;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Refusal {
    Address,
    Port,
    Body,
    /// A header or the path cannot be passed on.
    Request,
    Missing,
    /// No security group lets this client in.
    Closed,
    Silent(Duration),
    /// An answer that nobody can pass back.
    Answer,
    Broken,
}
impl Refusal {
    pub fn status(self) -> u16 {
        match self {
            Self::Address | Self::Port | Self::Request => 400,
            Self::Body => 413,
            Self::Missing => 404,
            // A closed port drops packets, so in AWS the client waits in vain as well.
            Self::Closed | Self::Silent(_) => 504,
            Self::Answer | Self::Broken => 502,
        }
    }
    pub fn message(self) -> String {
        match self {
            Self::Address => {
                "Use an HTTP method and /_ec2/{region}/{instance-id}/{port}/{path}."
            }
            Self::Port => "Use a port from 1 to 65535.",
            Self::Body => "A request to a local instance may have at most 256 KiB.",
            Self::Request => "The request headers or the path cannot be passed on.",
            Self::Missing => "this simulator runs no such instance.",
            Self::Closed => "The instance does not answer: no security group of the instance opens the port to 198.51.100.2, the address of every client outside the VPC.",
            Self::Silent(limit) => {
                return format!("The instance did not answer within {limit:?}.");
            }
            Self::Answer => "The instance answered with an invalid status, wants to change the protocol, or sent more than 512 KiB or about 4,000 packets.",
            Self::Broken => "The instance refused the connection, or broke it off.",
        }
        .into()
    }
}

/// An interface in the VPC that connects to an instance, such as that of a load
/// balancer. Security groups see it instead of its client.
#[derive(Clone, Debug)]
pub struct PrivateSource {
    pub address: IpAddr,
    pub groups: Vec<String>,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Visit<'a> {
    pub region: &'a str,
    pub instance: &'a str,
    pub port: u16,
    /// Escaped, as it came, with its first slash.
    pub path: String,
}
/// No other API has this path: a request to one names its service.
pub fn matches(service: &str, path: &str) -> bool {
    service.is_empty() && path.starts_with(PATH)
}
/// Reaching a public address needs no permission of IAM.
pub fn visit<'a>(method: &str, path: &'a str, body: usize) -> Result<Visit<'a>, Refusal> {
    let mut parts = path.strip_prefix(PATH).unwrap_or_default().splitn(4, '/');
    let mut part = || parts.next().unwrap_or_default();
    let (region, instance, port) = (part(), part(), part());
    let known = instance.strip_prefix("i-").is_some_and(|id| {
        id.len() == 17 && id.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
    });
    if !crate::aws::REGIONS.contains(&region) || !known || !http_method(method) || method == "ANY" {
        return Err(Refusal::Address);
    }
    let port = port.parse().ok().filter(|p| *p > 0).ok_or(Refusal::Port)?;
    if body > EVENT_LIMIT {
        return Err(Refusal::Body);
    }
    Ok(Visit {
        region,
        instance,
        port,
        path: format!("/{}", part()),
    })
}

/// Whether a header of the client reaches the instance. The keys of this
/// simulator do not, and the connection writes its own framing.
pub fn passes(name: &str, value: &str) -> bool {
    !matches!(
        name,
        "host" | "content-length" | "transfer-encoding" | "trailer"
    ) && application_header(name, value)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_a_port_of_an_instance_has_an_address() {
        let at = "/_ec2/ap-northeast-1/i-0123456789abcdef0/";
        let visited = |method, rest: &str, body| {
            let path = format!("{at}{rest}");
            visit(method, &path, body).map(|v| (v.port, v.path))
        };
        assert_eq!(visited("GET", "80", 0), Ok((80, "/".into())));
        assert_eq!(
            visited("POST", "8080/a%2Fb//c", EVENT_LIMIT),
            Ok((8080, "/a%2Fb//c".into()))
        );
        assert_eq!(visited("TRACE", "80/", 0), Err(Refusal::Address));
        for port in ["0", "65536", "", "http"] {
            assert_eq!(visited("GET", port, 0), Err(Refusal::Port));
        }
        assert_eq!(visited("POST", "80/", EVENT_LIMIT + 1), Err(Refusal::Body));
        for path in [
            "/_ec2/nowhere/i-0123456789abcdef0/80/",
            "/_ec2/ap-northeast-1/i-0123456789ABCDEF0/80/",
            "/_ec2/ap-northeast-1/i-01234567/80/",
            "/_ec2/",
        ] {
            assert_eq!(visit("GET", path, 0), Err(Refusal::Address));
        }
    }
}
