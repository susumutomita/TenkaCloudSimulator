package aws

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// The S3 generation identifies a produced artifact even after its definition is
// deleted. Direct S3 writes or masks do not inherit ownership from its key.
const curArtifactsSchema = `CREATE TABLE IF NOT EXISTS aws_cur_artifacts(
	bucket TEXT NOT NULL REFERENCES buckets(name) ON DELETE CASCADE,
	key TEXT NOT NULL,definition_seq INTEGER NOT NULL,
	version_seq INTEGER NOT NULL REFERENCES aws_s3_versions(seq) ON DELETE CASCADE,
	PRIMARY KEY(bucket,key,version_seq))`

type curUsage struct {
	bucket, region string
	size           int64
}

func curInvalid(message string) error { return catalog.Failure("ValidationException", message) }

func curUsageRows(ctx context.Context, tx *sql.Tx, d catalog.CURDelivery) ([]curUsage, error) {
	// The current-object view omits delete markers and old native versions.
	// LENGTH on BLOB uses its stored size without loading the object's body.
	rows, err := tx.QueryContext(ctx, `SELECT b.name,b.region,sum(length(o.data)) FROM buckets b JOIN objects o ON o.bucket=b.name
		WHERE b.name<>? AND NOT EXISTS(SELECT 1 FROM aws_cur_artifacts a WHERE a.bucket=o.bucket AND a.key=o.key
		AND a.version_seq=(SELECT max(v.seq) FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))
		GROUP BY b.name,b.region ORDER BY b.region,b.name`, d.Bucket)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var usage []curUsage
	for rows.Next() {
		var u curUsage
		if err = rows.Scan(&u.bucket, &u.region, &u.size); err != nil {
			return nil, err
		}
		if err = d.Authorize("s3:ListBucket", "arn:aws:s3:::"+u.bucket); err != nil {
			return nil, err
		}
		if !d.IncludeResources && len(usage) > 0 && usage[len(usage)-1].region == u.region {
			usage[len(usage)-1].size += u.size
		} else {
			usage = append(usage, u)
		}
	}
	return usage, rows.Err()
}

func curInterval(t time.Time, unit string) (time.Time, time.Time) {
	y, m, day := t.Date()
	switch unit {
	case "MONTHLY":
		start := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0)
	case "DAILY":
		start := time.Date(y, m, day, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 0, 1)
	default:
		start := t.Truncate(time.Hour)
		return start, start.Add(time.Hour)
	}
}

type curArtifact struct {
	key, contentType string
	data             []byte
}

func compressedCUR(name, compression string, raw []byte) ([]byte, string, error) {
	var b bytes.Buffer
	if compression == "ZIP" {
		z := zip.NewWriter(&b)
		w, err := z.Create(name)
		if err != nil {
			return nil, "", err
		}
		if _, err = w.Write(raw); err != nil {
			return nil, "", err
		}
		if err = z.Close(); err != nil {
			return nil, "", err
		}
		return b.Bytes(), "application/zip", nil
	}
	g := gzip.NewWriter(&b)
	if _, err := g.Write(raw); err != nil {
		return nil, "", err
	}
	if err := g.Close(); err != nil {
		return nil, "", err
	}
	return b.Bytes(), "application/gzip", nil
}

func curArtifacts(d catalog.CURDelivery, usage []curUsage) ([]curArtifact, error) {
	start, end := curInterval(d.At.UTC(), d.TimeUnit)
	billStart, billEnd := curInterval(d.At.UTC(), "MONTHLY")
	timestamp := func(t time.Time) string { return t.Format(time.RFC3339) }
	header := []string{"bill/BillingPeriodStartDate", "bill/BillingPeriodEndDate", "lineItem/UsageAccountId", "lineItem/LineItemType", "lineItem/ProductCode", "lineItem/UsageStartDate", "lineItem/UsageEndDate", "lineItem/UsageType", "lineItem/UsageAmount", "pricing/unit", "product/regionCode"}
	if d.IncludeResources {
		header = append(header, "lineItem/ResourceId")
	}
	var raw bytes.Buffer
	c := csv.NewWriter(&raw)
	if err := c.Write(header); err != nil {
		return nil, err
	}
	for _, u := range usage {
		fields := []string{timestamp(billStart), timestamp(billEnd), d.Account, "Usage", "AmazonS3", timestamp(start), timestamp(end), "LocalS3CurrentBytes", strconv.FormatInt(u.size, 10), "Bytes", u.region}
		if d.IncludeResources {
			fields = append(fields, "arn:aws:s3:::"+u.bucket)
		}
		if err := c.Write(fields); err != nil {
			return nil, err
		}
	}
	c.Flush()
	if err := c.Error(); err != nil {
		return nil, err
	}
	csvName := d.Name + "-1.csv"
	data, mime, err := compressedCUR(csvName, d.Compression, raw.Bytes())
	if err != nil {
		return nil, err
	}
	// Bind a deterministic assembly to output and period even for header-only reports.
	hash := sha256.New()
	io.WriteString(hash, d.TimeUnit+"\n"+timestamp(start)+"\n"+d.Compression+"\n")
	hash.Write(data)
	assembly := hex.EncodeToString(hash.Sum(nil))
	dir := path.Join(d.Prefix, d.Name, billStart.Format("20060102")+"-"+billEnd.Format("20060102"))
	reportDir := dir
	if d.Versioning == "CREATE_NEW_REPORT" {
		reportDir = path.Join(dir, assembly)
	}
	extension := ".gz"
	if d.Compression == "ZIP" {
		extension = ".zip"
	}
	reportKey := path.Join(reportDir, csvName+extension)
	type column struct {
		Category string `json:"category"`
		Name     string `json:"name"`
	}
	columns := make([]column, 0, len(header))
	for _, s := range header {
		k, n, _ := strings.Cut(s, "/")
		columns = append(columns, column{k, n})
	}
	manifest, err := json.MarshalIndent(map[string]any{
		"assemblyId": assembly, "account": d.Account, "contentType": "text/csv",
		"compression": d.Compression, "charset": "UTF-8",
		"billingPeriod": map[string]string{"start": timestamp(billStart), "end": timestamp(billEnd)},
		"bucket":        d.Bucket, "reportName": d.Name, "reportKeys": []string{reportKey}, "columns": columns,
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	manifest = append(manifest, '\n')
	name := d.Name + "-Manifest.json"
	out := []curArtifact{{reportKey, mime, data}, {path.Join(dir, name), "application/json", manifest}}
	if reportDir != dir {
		out = append(out, curArtifact{path.Join(reportDir, name), "application/json", manifest})
	}
	return out, nil
}

func writeCURArtifact(ctx context.Context, tx *sql.Tx, d catalog.CURDelivery, a curArtifact) error {
	q := &s3RequestTx{Tx: tx, context: ctx}
	if err := s3Import(q, d.Bucket, a.key); err != nil {
		return err
	}
	v, err := s3Latest(q, d.Bucket, a.key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		var ours bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_cur_artifacts WHERE bucket=? AND key=? AND definition_seq=? AND version_seq=?)`, d.Bucket, a.key, d.DefinitionSeq, v.Sequence).Scan(&ours); err != nil {
			return err
		}
		if !ours || v.Marker {
			return curInvalid("A report output key is already owned by another S3 object or marker.")
		}
		if bytes.Equal(v.Data, a.data) && v.ContentType == a.contentType {
			return nil
		}
	}
	digest := md5.Sum(a.data)
	_, err = s3PutTx(q, d.Bucket, a.key, a.contentType, a.data, "", "", "\""+hex.EncodeToString(digest[:])+"\"")
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO aws_cur_artifacts(bucket,key,definition_seq,version_seq)
		SELECT ?,?,?,max(seq) FROM aws_s3_versions WHERE bucket=? AND key=? HAVING count(*)>0`, d.Bucket, a.key, d.DefinitionSeq, d.Bucket, a.key)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("CUR S3 generation receipt was not stored")
	}
	return nil
}

// DeliverCURReport runs only inside the catalog mutation's transaction, using
// a frozen caller policy. The output is readable over ordinary native S3.
func DeliverCURReport(ctx context.Context, tx *sql.Tx, d catalog.CURDelivery) error {
	if _, err := tx.ExecContext(ctx, curArtifactsSchema); err != nil {
		return err
	}
	var region string
	err := tx.QueryRowContext(ctx, "SELECT region FROM buckets WHERE name=?", d.Bucket).Scan(&region)
	if errors.Is(err, sql.ErrNoRows) || err == nil && region != d.BucketRegion {
		return curInvalid("The named S3 destination does not exist in its configured region.")
	}
	if err != nil {
		return err
	}
	usage, err := curUsageRows(ctx, tx, d)
	if err != nil {
		return err
	}
	files, err := curArtifacts(d, usage)
	if err != nil {
		return err
	}
	for _, f := range files {
		if len(f.key) > 1024 {
			return curInvalid("The resulting S3 report key is too long.")
		}
		if err := d.Authorize("s3:PutObject", "arn:aws:s3:::"+d.Bucket+"/"+f.key); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := writeCURArtifact(ctx, tx, d, f); err != nil {
			return err
		}
	}
	// Verify the native current view and immutable generation after the final
	// file write, including when unchanged outputs were reused.
	for _, f := range files {
		var ok bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM aws_cur_artifacts a
			JOIN aws_s3_versions v ON v.seq=a.version_seq AND v.bucket=a.bucket AND v.key=a.key
			JOIN objects o ON o.bucket=v.bucket AND o.key=v.key
			WHERE a.bucket=? AND a.key=? AND a.definition_seq=? AND v.marker=0 AND v.content_type=? AND v.data=?
			AND o.content_type=v.content_type AND o.data=v.data AND v.seq=(SELECT max(seq) FROM aws_s3_versions WHERE bucket=a.bucket AND key=a.key))`, d.Bucket, f.key, d.DefinitionSeq, f.contentType, f.data).Scan(&ok)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("CUR delivery did not persist the report and manifest")
		}
	}
	return ctx.Err()
}
