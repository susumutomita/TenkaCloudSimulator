//! The uploaded files of the workspaces. Nobody can download an upload.
use super::*;
use rusqlite::{Row, params};

/// Local limits. The service allows 500 MB for a file and 1 TB for an organization.
pub(super) const FILE_BYTES: usize = 8 << 20;
pub(super) const STORED_BYTES: i64 = 256 << 20;
pub(super) const FILES: i64 = 1000;
/// Documented: the bytes of an expired file go at once, its metadata stays for
/// up to 30 days.
const METADATA_MS: i64 = 30 * 24 * 60 * 60 * 1000;

#[derive(Serialize)]
pub(super) struct File {
    r#type: &'static str,
    id: String,
    created_at: String,
    filename: String,
    mime_type: String,
    size_bytes: i64,
    /// Always false: only files that Claude creates can be downloaded.
    downloadable: bool,
    expires_at: Option<String>,
    #[serde(skip)]
    expires_ms: Option<i64>,
}

#[derive(Serialize)]
pub(super) struct FilePage {
    data: Vec<File>,
    next_page: Option<String>,
}

#[derive(Serialize)]
pub(super) struct Deleted<'a> {
    id: &'a str,
    r#type: &'static str,
}

#[derive(Debug, PartialEq)]
pub(super) struct Upload {
    pub(super) filename: String,
    pub(super) mime: String,
    pub(super) content: Vec<u8>,
    /// None keeps the file until it is deleted.
    pub(super) seconds: Option<i64>,
}

/// The workspace and the caller of a file operation.
pub(super) struct Place<'a, 'b> {
    pub(super) region: &'a str,
    pub(super) workspace: &'a str,
    pub(super) access: &'a mut Access<'b>,
}

/// Runs one file operation in a workspace that the caller may use. Expired bytes
/// go first, so no operation can see or count them.
fn within<T>(
    db: &State,
    host: &dyn Host,
    place: &mut Place<'_, '_>,
    action: &str,
    run: impl FnOnce(&Transaction<'_>, &str) -> Result<T>,
) -> Result<T> {
    transact(db, |tx| {
        workspaces::admit(tx, place.region, place.workspace, action, place.access)?;
        let now = host.unix_millis();
        tx.execute(
            "UPDATE aws_claude_files SET content=NULL WHERE expires_ms<=? AND content IS NOT NULL",
            [now],
        )?;
        tx.execute(
            "DELETE FROM aws_claude_files WHERE expires_ms<=?",
            [now - METADATA_MS],
        )?;
        run(tx, place.workspace)
    })
}

const COLUMNS: &str =
    "SELECT seq,id,filename,mime,size,created_ms,expires_ms FROM aws_claude_files ";

fn scan(row: &Row<'_>) -> Result<(i64, File)> {
    let expires_ms: Option<i64> = row.get(6)?;
    let file = File {
        r#type: "file",
        id: row.get(1)?,
        created_at: moment(row.get(5)?)?,
        filename: row.get(2)?,
        mime_type: row.get(3)?,
        size_bytes: row.get(4)?,
        downloadable: false,
        expires_at: expires_ms.map(moment).transpose()?,
        expires_ms,
    };
    Ok((row.get(0)?, file))
}

pub(super) fn create(
    db: &State,
    host: &dyn Host,
    place: &mut Place<'_, '_>,
    upload: Upload,
) -> Result<File> {
    let now = host.unix_millis();
    let expires_ms = upload.seconds.map(|seconds| now + seconds * 1000);
    let file = File {
        r#type: "file",
        id: new_id(host, "file")?,
        created_at: moment(now)?,
        filename: upload.filename,
        mime_type: upload.mime,
        size_bytes: upload.content.len() as i64,
        downloadable: false,
        expires_at: expires_ms.map(moment).transpose()?,
        expires_ms,
    };
    within(db, host, place, "CreateFile", |tx, workspace| {
        let (count, stored): (i64, i64) = tx.query_row(
            "SELECT count(*),coalesce(sum(length(content)),0) FROM aws_claude_files",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if count >= FILES || stored + file.size_bytes > STORED_BYTES {
            let message = format!(
                "The simulator keeps at most {FILES} files and {} MiB for a team. Delete files, then upload again.",
                STORED_BYTES >> 20
            );
            return Err(coded(
                400,
                "invalid_request_error",
                "storage_quota_exceeded",
                message,
            ));
        }
        tx.execute(
            "INSERT INTO aws_claude_files(id,workspace,filename,mime,size,content,created_ms,expires_ms) VALUES(?,?,?,?,?,?,?,?)",
            params![file.id, workspace, file.filename, file.mime_type, file.size_bytes, upload.content, now, expires_ms],
        )?;
        Ok(())
    })?;
    Ok(file)
}

fn missing_file(id: &str) -> Error {
    missing(format!("File {id} was not found in this workspace."))
}

pub(super) fn get(
    db: &State,
    host: &dyn Host,
    place: &mut Place<'_, '_>,
    id: &str,
) -> Result<File> {
    within(db, host, place, "GetFile", |tx, workspace| {
        let mut query = tx.prepare(&format!("{COLUMNS}WHERE id=? AND workspace=?"))?;
        let mut rows = query.query([id, workspace])?;
        let row = rows.next()?.ok_or_else(|| missing_file(id))?;
        Ok(scan(row)?.1)
    })
}

/// Always refuses: the service returns only the bytes of files that Claude
/// created, and the simulator creates none.
pub(super) fn content(
    db: &State,
    host: &dyn Host,
    place: &mut Place<'_, '_>,
    id: &str,
) -> Result<()> {
    let file = get(db, host, place, id)?;
    if file.expires_ms.is_some_and(|at| at <= host.unix_millis()) {
        let message = format!("File {id} has expired.");
        return Err(coded(404, "not_found_error", "file_expired", message));
    }
    let message = format!("File {id} was uploaded, so it cannot be downloaded.");
    Err(coded(
        400,
        "invalid_request_error",
        "file_not_downloadable",
        message,
    ))
}

pub(super) fn delete<'a>(
    db: &State,
    host: &dyn Host,
    place: &mut Place<'_, '_>,
    id: &'a str,
) -> Result<Deleted<'a>> {
    within(db, host, place, "DeleteFile", |tx, workspace| {
        let count = tx.execute(
            "DELETE FROM aws_claude_files WHERE id=? AND workspace=?",
            [id, workspace],
        )?;
        if count == 0 {
            return Err(missing_file(id));
        }
        Ok(Deleted {
            id,
            r#type: "file_deleted",
        })
    })
}

fn cursor(mut number: i64) -> String {
    let mut digits = Vec::new();
    while number > 0 || digits.is_empty() {
        digits.push(char::from_digit((number % 36) as u32, 36).unwrap_or('0'));
        number /= 36;
    }
    digits.iter().rev().collect()
}

/// The newest file comes first. A page names the last file before it.
pub(super) fn list(
    db: &State,
    host: &dyn Host,
    place: &mut Place<'_, '_>,
    page: &str,
    limit: usize,
    ids: &[String],
) -> Result<FilePage> {
    let before = match page {
        "" => 1 << 62,
        page => page
            .strip_prefix("page_")
            .and_then(|seq| i64::from_str_radix(seq, 36).ok())
            .ok_or_else(|| invalid("page must be a next_page value of this list."))?,
    };
    let wanted = serde_json::to_string(ids).map_err(|_| Error::State)?;
    within(db, host, place, "ListFiles", |tx, workspace| {
        let mut query = tx.prepare(&format!(
            "{COLUMNS}WHERE workspace=? AND seq<? AND (? OR id IN (SELECT value FROM json_each(?))) ORDER BY seq DESC LIMIT ?"
        ))?;
        let mut rows = query.query(params![
            workspace,
            before,
            ids.is_empty(),
            wanted,
            limit as i64 + 1
        ])?;
        let mut data = Vec::new();
        let (mut last, mut next_page) = (0, None);
        while let Some(row) = rows.next()? {
            let (seq, file) = scan(row)?;
            if data.len() == limit {
                next_page = Some(format!("page_{}", cursor(last)));
                break;
            }
            data.push(file);
            last = seq;
        }
        Ok(FilePage { data, next_page })
    })
}
