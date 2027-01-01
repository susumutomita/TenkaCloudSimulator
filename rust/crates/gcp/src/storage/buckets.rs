//! Buckets, and the pages of both lists.
use super::*;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Row};
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};

pub struct Bucket {
    pub name: String,
    project: String,
    location: String,
    created: String,
}

impl Bucket {
    fn read(row: &Row) -> rusqlite::Result<Self> {
        Ok(Self {
            name: row.get(0)?,
            project: row.get(1)?,
            location: row.get(2)?,
            created: row.get(3)?,
        })
    }

    fn document(&self) -> Value {
        json!({
            "kind": "storage#bucket", "id": self.name, "name": self.name, "projectNumber": NUMBER,
            "location": self.location, "storageClass": "STANDARD", "metageneration": "1",
            "timeCreated": self.created, "updated": self.created
        })
    }
}

impl Call<'_> {
    fn find(&self, name: &str) -> Result<Option<Bucket>> {
        Ok(self
            .tx
            .query_row(
                "SELECT name,project,location,created FROM gcp_storage_buckets
                 WHERE environment=? AND name=?",
                [ENV, name],
                Bucket::read,
            )
            .optional()?)
    }

    /// A bucket that the caller may use. Only the owner of the project learns that
    /// nobody has a name.
    pub fn bucket(&self, permission: &str, name: &str) -> Result<Bucket> {
        self.permit(permission)?;
        let bucket = self.find(name)?.ok_or_else(absent)?;
        if bucket.project != PROJECT {
            return Err(denied(permission).into());
        }
        Ok(bucket)
    }

    /// The configured project.
    fn project(&self, permission: &str, project: &str) -> Result {
        self.permit(permission)?;
        if project != PROJECT {
            return Err(denied(permission).into());
        }
        Ok(())
    }
}

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct Wish {
    name: String,
    location: String,
    storage_class: String,
}

/// Requests on /b.
pub fn collection(call: &Call, request: &Input, query: &Query, door: Door) -> Result<Reply> {
    if door == Door::Download {
        return Err(absent().into());
    }
    let create = match request.method().as_str() {
        "GET" => false,
        "POST" => true,
        _ => return Err(wrong_method("Use GET or POST on the bucket collection.").into()),
    };
    if door == Door::Upload {
        return Err(invalid("Bucket operations do not use the upload endpoint.").into());
    }
    query.allow(&["project", "prefix", "maxResults", "pageToken"])?;
    if !create {
        return query.reply(list(call, query)?);
    }
    if ["prefix", "maxResults", "pageToken"]
        .iter()
        .any(|name| query.has(name))
    {
        return Err(invalid("Listing parameters cannot be used for bucket creation.").into());
    }
    let members = strict::read(
        body(request, DOCUMENT)?,
        &strict::Rules {
            members: &["name", "location", "storageClass"],
            ..Default::default()
        },
    )?;
    query.reply(insert(call, query.get("project"), strict::typed(members)?)?)
}

fn insert(call: &Call, project: &str, wish: Wish) -> Result<Value> {
    if !bucket_name(&wish.name) {
        return Err(invalid("Invalid or unsupported bucket name.").into());
    }
    storage_class(&wish.storage_class)?;
    let bucket = Bucket {
        location: location(&wish.location)?,
        name: wish.name,
        project: project.into(),
        created: call.now(),
    };
    call.project("storage.buckets.create", project)?;
    if let Some(held) = call.find(&bucket.name)? {
        // Who has the name of a bucket of another project stays unsaid.
        call.project("storage.buckets.get", &held.project)?;
        return Err(conflict("The globally named bucket already exists.").into());
    }
    let count: i64 = call.tx.query_row(
        "SELECT count(*) FROM gcp_storage_buckets WHERE environment=?",
        [ENV],
        |r| r.get(0),
    )?;
    if count >= BUCKETS {
        return Err(quota().into());
    }
    one(call.tx.execute(
        "INSERT INTO gcp_storage_buckets(environment,name,project,location,created) VALUES(?,?,?,?,?)",
        [ENV, &bucket.name, &bucket.project, &bucket.location, &bucket.created],
    ))?;
    Ok(bucket.document())
}

/// Requests on /b/BUCKET.
pub fn single(call: &Call, method: &str, query: &Query, name: &str, door: Door) -> Result<Reply> {
    match door {
        Door::Download => return Err(absent().into()),
        Door::Upload => return Err(invalid("Expected an object upload collection.").into()),
        Door::Api => {}
    }
    if matches!(method, "PATCH" | "PUT") {
        return Err(unserved("changes of a bucket (buckets.patch and buckets.update)").into());
    }
    query.allow(&[])?;
    match method {
        "GET" => query.reply(call.bucket("storage.buckets.get", name)?.document()),
        "DELETE" => {
            call.bucket("storage.buckets.delete", name)?;
            let used: bool = call.tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM gcp_storage_objects WHERE environment=? AND bucket=?)",
                [ENV, name],
                |r| r.get(0),
            )?;
            if used {
                return Err(conflict("Bucket is not empty.").into());
            }
            one(call.tx.execute(
                "DELETE FROM gcp_storage_buckets WHERE environment=? AND name=?",
                [ENV, name],
            ))?;
            nothing()
        }
        _ => Err(wrong_method("Bucket supports GET or DELETE.").into()),
    }
}

fn list(call: &Call, query: &Query) -> Result<Value> {
    let project = query.get("project");
    call.project("storage.buckets.list", project)?;
    let page = Page::parse(query, "buckets", project, call.actor)?;
    let mut statement = call.tx.prepare(
        "SELECT name,project,location,created FROM gcp_storage_buckets
         WHERE environment=? AND project=? ORDER BY name",
    )?;
    let all = statement
        .query_map([ENV, project], Bucket::read)?
        .filter(|b| {
            b.as_ref().map_or(true, |b| {
                b.name > page.token.cursor && b.name.starts_with(&page.token.prefix)
            })
        })
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let (shown, next) = page.cut(all, |bucket| &bucket.name)?;
    let items: Vec<Value> = shown.iter().map(Bucket::document).collect();
    let mut out = json!({"kind": "storage#buckets", "items": items});
    if let Some(next) = next {
        out["nextPageToken"] = next.into();
    }
    Ok(out)
}

/// What a page token holds. It continues only the list that gave it.
#[derive(Default, PartialEq, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Token {
    kind: String,
    scope: String,
    pub prefix: String,
    pub delimiter: String,
    actor: String,
    pub cursor: String,
}

pub struct Page {
    size: usize,
    pub token: Token,
}

impl Page {
    pub fn parse(query: &Query, kind: &str, scope: &str, actor: &str) -> Result<Self> {
        let mut size = 1000;
        if query.has("maxResults") {
            let text = query.get("maxResults");
            size = text
                .parse()
                .ok()
                .filter(|n: &usize| (1..=1000).contains(n) && n.to_string() == text)
                .ok_or_else(|| invalid("maxResults must be an integer from 1 to 1000."))?;
        }
        let mut token = Token {
            kind: kind.into(),
            scope: scope.into(),
            prefix: query.get("prefix").into(),
            delimiter: query.get("delimiter").into(),
            actor: URL_SAFE_NO_PAD.encode(Sha256::digest(format!("{ENV}\0{actor}"))),
            cursor: String::new(),
        };
        if token.prefix.len() > 1024
            || token.prefix.contains(['\0', '\r', '\n'])
            || !matches!(token.delimiter.as_str(), "" | "/")
        {
            return Err(invalid("Invalid prefix or unsupported delimiter.").into());
        }
        let raw = query.get("pageToken");
        if !raw.is_empty() {
            let broken = || Fault::from(invalid("Invalid listing token."));
            if raw.len() > 8192 || raw.contains(['=', '+', '/']) {
                return Err(broken());
            }
            let data = crate::message::bytes(raw).ok_or_else(broken)?;
            let rules = strict::Rules {
                members: &["Kind", "Scope", "Prefix", "Delimiter", "Actor", "Cursor"],
                ..Default::default()
            };
            let mut given: Token = strict::read(&data, &rules)
                .and_then(strict::typed)
                .map_err(|_| broken())?;
            let cursor = std::mem::take(&mut given.cursor);
            if given != token || cursor.is_empty() {
                return Err(
                    invalid("Listing token belongs to another scope, actor or filter.").into(),
                );
            }
            token.cursor = cursor;
        }
        Ok(Self { size, token })
    }

    /// The items of this page out of all that come after the cursor, and the token
    /// of the next page.
    pub fn cut<T>(
        mut self,
        mut items: Vec<T>,
        key: impl Fn(&T) -> &String,
    ) -> Result<(Vec<T>, Option<String>)> {
        let more = items.len() > self.size;
        items.truncate(self.size);
        let next = match items.last() {
            Some(last) if more => {
                self.token.cursor.clone_from(key(last));
                Some(URL_SAFE_NO_PAD.encode(rest::go_json(&self.token)?))
            }
            _ => None,
        };
        Ok((items, next))
    }
}
