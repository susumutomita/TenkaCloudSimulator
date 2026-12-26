package claudeplatform

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Local limits. The service allows 500 MB for a file and 1 TB for an organization.
const (
	MaxFileBytes   = 8 << 20
	MaxStoredBytes = 256 << 20
	MaxFiles       = 1000
	// metadataRetention is documented: the bytes of an expired file go at once,
	// its metadata stays for up to 30 days.
	metadataRetention = 30 * 24 * time.Hour
)

type File struct {
	Type         string     `json:"type"`
	ID           string     `json:"id"`
	CreatedAt    time.Time  `json:"created_at"`
	Filename     string     `json:"filename"`
	MIMEType     string     `json:"mime_type"`
	SizeBytes    int64      `json:"size_bytes"`
	Downloadable bool       `json:"downloadable"` // Always false: only files that Claude creates can be downloaded.
	ExpiresAt    *time.Time `json:"expires_at"`
}

type FilePage struct {
	Data     []File  `json:"data"`
	NextPage *string `json:"next_page"`
}

type Upload struct {
	Filename, MIMEType string
	Content            []byte
	ExpiresIn          time.Duration // Zero keeps the file until it is deleted.
}

// files runs one file operation in a workspace that the caller may use. Expired
// bytes go first, so no operation can see or count them.
func (s *Store) files(ctx context.Context, region, id, action string, allow Authorize, run func(*sql.Tx) error) error {
	return s.transact(ctx, func(tx *sql.Tx) error {
		if err := admit(ctx, tx, region, id, action, allow); err != nil {
			return err
		}
		now := time.Now()
		if _, err := tx.ExecContext(ctx, "UPDATE aws_claude_files SET content=NULL WHERE expires_ms<=? AND content IS NOT NULL", now.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM aws_claude_files WHERE expires_ms<=?", now.Add(-metadataRetention).UnixMilli()); err != nil {
			return err
		}
		return run(tx)
	})
}

const fileColumns = "SELECT seq,id,filename,mime,size,created_ms,expires_ms FROM aws_claude_files "

func scanFile(row interface{ Scan(...any) error }) (f File, seq int64, err error) {
	var created int64
	var expires sql.NullInt64
	if err = row.Scan(&seq, &f.ID, &f.Filename, &f.MIMEType, &f.SizeBytes, &created, &expires); err != nil {
		return File{}, 0, err
	}
	f.Type, f.CreatedAt = "file", *moment(created)
	if expires.Valid {
		f.ExpiresAt = moment(expires.Int64)
	}
	return f, seq, nil
}

func (s *Store) CreateFile(ctx context.Context, region, id string, in Upload, allow Authorize) (File, error) {
	now := time.Now()
	f := File{Type: "file", ID: newID("file"), CreatedAt: *moment(now.UnixMilli()), Filename: in.Filename, MIMEType: in.MIMEType, SizeBytes: int64(len(in.Content))}
	var expires any
	if in.ExpiresIn > 0 {
		f.ExpiresAt = moment(now.Add(in.ExpiresIn).UnixMilli())
		expires = f.ExpiresAt.UnixMilli()
	}
	err := s.files(ctx, region, id, "CreateFile", allow, func(tx *sql.Tx) error {
		var count, stored int64
		if err := tx.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(length(content)),0) FROM aws_claude_files").Scan(&count, &stored); err != nil {
			return err
		}
		if count >= MaxFiles || stored+f.SizeBytes > MaxStoredBytes {
			return Fault{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "storage_quota_exceeded",
				Message: "The simulator keeps at most " + strconv.Itoa(MaxFiles) + " files and " + strconv.Itoa(MaxStoredBytes>>20) + " MiB for a team. Delete files, then upload again."}
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO aws_claude_files(id,workspace,filename,mime,size,content,created_ms,expires_ms) VALUES(?,?,?,?,?,?,?,?)",
			f.ID, id, f.Filename, f.MIMEType, f.SizeBytes, append([]byte{}, in.Content...), f.CreatedAt.UnixMilli(), expires)
		return err
	})
	return f, err
}

func missingFile(id string) error { return Missing("File %s was not found in this workspace.", id) }

func (s *Store) GetFile(ctx context.Context, region, id, file string, allow Authorize) (f File, err error) {
	err = s.files(ctx, region, id, "GetFile", allow, func(tx *sql.Tx) error {
		f, _, err = scanFile(tx.QueryRowContext(ctx, fileColumns+"WHERE id=? AND workspace=?", file, id))
		if errors.Is(err, sql.ErrNoRows) {
			return missingFile(file)
		}
		return err
	})
	return f, err
}

// GetFileContent always refuses: the service returns only the bytes of files
// that Claude created, and the simulator creates none.
func (s *Store) GetFileContent(ctx context.Context, region, id, file string, allow Authorize) error {
	f, err := s.GetFile(ctx, region, id, file, allow)
	if err != nil {
		return err
	}
	if f.ExpiresAt != nil && !time.Now().Before(*f.ExpiresAt) {
		return Fault{Status: http.StatusNotFound, Type: "not_found_error", Code: "file_expired", Message: "File " + file + " has expired."}
	}
	return Fault{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "file_not_downloadable", Message: "File " + file + " was uploaded, so it cannot be downloaded."}
}

func (s *Store) DeleteFile(ctx context.Context, region, id, file string, allow Authorize) error {
	return s.files(ctx, region, id, "DeleteFile", allow, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "DELETE FROM aws_claude_files WHERE id=? AND workspace=?", file, id)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n > 0 {
			return err
		}
		return missingFile(file)
	})
}

// ListFiles lists the newest file first. A page names the last file before it.
func (s *Store) ListFiles(ctx context.Context, region, id, page string, limit int, ids []string, allow Authorize) (FilePage, error) {
	out, before := FilePage{Data: []File{}}, int64(1<<62)
	if page != "" {
		seq, ok := strings.CutPrefix(page, "page_")
		var err error
		if before, err = strconv.ParseInt(seq, 36, 64); !ok || err != nil {
			return out, Invalid("page must be a next_page value of this list.")
		}
	}
	wanted, err := json.Marshal(ids)
	if err != nil {
		return out, err
	}
	err = s.files(ctx, region, id, "ListFiles", allow, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, fileColumns+"WHERE workspace=? AND seq<? AND (? OR id IN (SELECT value FROM json_each(?))) ORDER BY seq DESC LIMIT ?",
			id, before, len(ids) == 0, string(wanted), limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		var last int64
		for rows.Next() {
			f, seq, err := scanFile(rows)
			if err != nil {
				return err
			}
			if len(out.Data) == limit {
				next := "page_" + strconv.FormatInt(last, 36)
				out.NextPage = &next
				break
			}
			out.Data, last = append(out.Data, f), seq
		}
		return rows.Err()
	})
	return out, err
}
