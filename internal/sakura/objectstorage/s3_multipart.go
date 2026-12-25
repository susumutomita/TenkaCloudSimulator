package objectstorage

import (
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/objectstorage/objectkey"
)

const (
	maxPartNumber = 10000
	minPartBytes  = 5 << 20
	// maxJoinedBytes bounds the memory that completing one upload takes.
	maxJoinedBytes = 32 << 20
)

type upload struct {
	name                            objectkey.Key
	id, headers, tags, acl, created string
}

// order sorts the uploads of a key: by time, and by ID within the same instant.
func (u upload) order() string { return u.created + u.id }

func (q *request) uploads() ([]upload, error) {
	rows, err := q.tx.QueryContext(q.Context(), "SELECT id,name,created FROM sakura_os_uploads WHERE bucket=? ORDER BY name,created,id", q.name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []upload{}
	for rows.Next() {
		var u upload
		if err = rows.Scan(&u.id, &u.name, &u.created); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (q *request) findUpload() (upload, error) {
	u := upload{id: q.query.Get("uploadId"), name: q.key}
	err := q.tx.QueryRowContext(q.Context(), "SELECT headers,tags,acl,created FROM sakura_os_uploads WHERE id=? AND bucket=? AND name=?", u.id, q.name, q.key).Scan(&u.headers, &u.tags, &u.acl, &u.created)
	if err == sql.ErrNoRows {
		err = fail("NoSuchUpload", "The specified upload does not exist. The upload ID may be invalid, or the upload may have been aborted or completed.")
	}
	return u, err
}

func (q *request) createUpload() (answer, error) {
	o, err := q.describe()
	if err != nil {
		return answer{}, err
	}
	headers, _ := json.Marshal(o.headers)
	tags, _ := json.Marshal(o.tags)
	id := rand.Text() + rand.Text()
	return answer{status: 200, document: struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
		Bucket, Key, UploadId string
	}{Bucket: q.name, Key: q.key.String(), UploadId: id}}, q.exec("INSERT INTO sakura_os_uploads VALUES(?,?,?,?,?,?,?,?)", id, q.name, q.key, string(headers), string(tags), o.acl, q.h.stamp(), len(q.key.String())+len(headers)+len(tags))
}

// putPart saves a part, in place of an earlier one of the number.
func (q *request) putPart(data []byte) (etag, modified string, err error) {
	number, err := strconv.Atoi(q.query.Get("partNumber"))
	if err != nil || number < 1 || number > maxPartNumber {
		return "", "", fail("InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive")
	}
	u, err := q.findUpload()
	if err != nil {
		return "", "", err
	}
	if err = q.exec("DELETE FROM sakura_os_parts WHERE upload=? AND number=?", u.id, number); err != nil {
		return "", "", err
	}
	etag, modified = etagOf(data), q.h.now().UTC().Format(time.RFC3339)
	return etag, modified, q.exec("INSERT INTO sakura_os_parts VALUES(?,?,?,?,?,?)", u.id, number, etag, len(data), modified, data)
}

func (q *request) uploadPart() (answer, error) {
	etag, _, err := q.putPart(q.body)
	return answer{status: 200, header: map[string]string{"ETag": quote(etag)}}, err
}

func (q *request) uploadPartCopy() (answer, error) {
	source, err := q.copySource()
	if err != nil {
		return answer{}, err
	}
	start, end := int64(0), source.size
	if text := q.Header.Get("X-Amz-Copy-Source-Range"); text != "" {
		var ok bool
		start, end, ok = byteRange(text, source.size)
		// Unlike a read, a copy takes only a full range inside the source.
		if !ok || end < 0 || "bytes="+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end-1, 10) != text {
			return answer{}, fail("InvalidArgument", "The x-amz-copy-source-range value must be of the form bytes=first-last inside the source object")
		}
	}
	if end-start > maxObjectBytes {
		return answer{}, fail("EntityTooLarge", "The simulator accepts at most 8 MiB in one part; name a range of the source.")
	}
	if err = q.load(&source, start, end); err != nil {
		return answer{}, err
	}
	etag, modified, err := q.putPart(source.data)
	return answer{status: 200, document: struct {
		XMLName            xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyPartResult"`
		LastModified, ETag string
	}{LastModified: modified, ETag: quote(etag)}}, err
}

func (q *request) completeUpload() (answer, error) {
	var in struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []struct {
			PartNumber int
			ETag       string
			// Checksums of parts are accepted and not compared.
			CRC32     string `xml:"ChecksumCRC32"`
			CRC32C    string `xml:"ChecksumCRC32C"`
			CRC64NVME string `xml:"ChecksumCRC64NVME"`
			SHA1      string `xml:"ChecksumSHA1"`
			SHA256    string `xml:"ChecksumSHA256"`
			Unknown   extra  `xml:",any"`
		} `xml:"Part"`
		Unknown extra `xml:",any"`
	}
	err := parse(q.body, &in, func() int {
		n := len(in.Unknown)
		for _, part := range in.Parts {
			n += len(part.Unknown)
		}
		return n
	})
	if err != nil {
		return answer{}, err
	}
	u, err := q.findUpload()
	if err != nil {
		return answer{}, err
	}
	if len(in.Parts) == 0 {
		return answer{}, fail("MalformedXML", "You must specify at least one part")
	}
	o := object{name: u.name, acl: u.acl}
	if err = json.Unmarshal([]byte(u.headers), &o.headers); err == nil {
		err = json.Unmarshal([]byte(u.tags), &o.tags)
	}
	if err != nil {
		return answer{}, err
	}
	sums, previous, total := md5.New(), 0, int64(0)
	for i, part := range in.Parts {
		if part.PartNumber <= previous {
			return answer{}, fail("InvalidPartOrder", "The list of parts was not in ascending order. Parts must be ordered by part number.")
		}
		previous = part.PartNumber
		var etag string
		var size int64
		err = q.tx.QueryRowContext(q.Context(), "SELECT etag,size FROM sakura_os_parts WHERE upload=? AND number=?", u.id, part.PartNumber).Scan(&etag, &size)
		if err != nil && err != sql.ErrNoRows {
			return answer{}, err
		}
		switch {
		case err != nil || strings.Trim(part.ETag, `"`) != etag:
			return answer{}, fail("InvalidPart", "One or more of the specified parts could not be found. The part may not have been uploaded, or the specified entity tag may not match the part's entity tag.")
		case size < minPartBytes && i < len(in.Parts)-1:
			return answer{}, fail("EntityTooSmall", "Your proposed upload is smaller than the minimum allowed size")
		case total+size > maxJoinedBytes:
			return answer{}, fail("EntityTooLarge", "The simulator joins at most 32 MiB into one object.")
		}
		total += size
		sum, _ := hex.DecodeString(etag)
		_, _ = sums.Write(sum)
	}
	o.etag = hex.EncodeToString(sums.Sum(nil)) + "-" + strconv.Itoa(len(in.Parts))
	// One part is in memory twice while it is joined.
	if err = q.held.take(total + maxObjectBytes); err != nil {
		return answer{}, err
	}
	o.data = make([]byte, 0, total)
	for _, part := range in.Parts {
		var data []byte
		if err = q.tx.QueryRowContext(q.Context(), "SELECT data FROM sakura_os_parts WHERE upload=? AND number=?", u.id, part.PartNumber).Scan(&data); err != nil {
			return answer{}, err
		}
		o.data = append(o.data, data...)
	}
	if err = q.exec("DELETE FROM sakura_os_uploads WHERE id=?", u.id); err != nil {
		return answer{}, err
	}
	if err = q.store(&o); err != nil {
		return answer{}, err
	}
	path, _, _ := strings.Cut(q.RequestURI, "?")
	return answer{status: 200, header: q.versionHeader(o), document: struct {
		XMLName                     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
		Location, Bucket, Key, ETag string
	}{Location: "http://" + q.Host + path, Bucket: q.name, Key: q.key.String(), ETag: quote(o.etag)}}, nil
}

func (q *request) abortUpload() (answer, error) {
	u, err := q.findUpload()
	if err != nil {
		return answer{}, err
	}
	return answer{status: http.StatusNoContent}, q.exec("DELETE FROM sakura_os_uploads WHERE id=?", u.id)
}

func (q *request) listUploads() (answer, error) {
	p, err := q.page("max-uploads")
	if err != nil {
		return answer{}, err
	}
	keyMarker, idMarker := q.query.Get("key-marker"), q.query.Get("upload-id-marker")
	if keyMarker == "" {
		idMarker = "" // S3 documents that it is ignored then.
	}
	all, err := q.uploads()
	if err != nil {
		return answer{}, err
	}
	reached, err := mark(keyMarker, idMarker, all, func(u upload) (objectkey.Key, string, string) { return u.name, u.id, u.order() })
	if err != nil {
		return answer{}, err
	}
	// Without an upload marker every upload of the marker key was listed.
	kept, last := cut(&p, all, func(u upload) string { return u.name.String() }, keyMarker, func(u upload) bool { return reached == "" || u.order() <= reached })
	type entry struct {
		Key, UploadId    string
		Initiator, Owner *owner
		StorageClass     string
		Initiated        string
	}
	entries := make([]entry, len(kept))
	for i, u := range kept {
		entries[i] = entry{p.encode(u.name.String()), u.id, q.owner(), q.owner(), "STANDARD", u.created}
	}
	nextKey, nextID := "", ""
	if p.truncated {
		if nextKey = p.next(last.name.String()); nextKey == last.name.String() {
			nextID = last.id + "." + last.order()
		}
	}
	return answer{status: 200, document: struct {
		XMLName            xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
		Bucket             string
		KeyMarker          string
		UploadIdMarker     string
		NextKeyMarker      string `xml:",omitempty"`
		NextUploadIdMarker string `xml:",omitempty"`
		Prefix             string
		Delimiter          string `xml:",omitempty"`
		MaxUploads         int
		EncodingType       string `xml:",omitempty"`
		IsTruncated        bool
		Upload             []entry
		CommonPrefixes     []prefixEntry
	}{Bucket: q.name, KeyMarker: p.encode(keyMarker), UploadIdMarker: idMarker, NextKeyMarker: p.encode(nextKey), NextUploadIdMarker: nextID, Prefix: p.encode(p.prefix), Delimiter: p.encode(p.delimiter), MaxUploads: p.limit, EncodingType: p.encoding, IsTruncated: p.truncated, Upload: entries, CommonPrefixes: p.prefixes}}, nil
}

func (q *request) listParts() (answer, error) {
	p, err := q.page("max-parts")
	if err != nil {
		return answer{}, err
	}
	after := 0
	if text := q.query.Get("part-number-marker"); text != "" {
		if after, err = strconv.Atoi(text); err != nil || after < 0 {
			return answer{}, fail("InvalidArgument", "Provided part-number-marker not an integer or within integer range")
		}
	}
	u, err := q.findUpload()
	if err != nil {
		return answer{}, err
	}
	rows, err := q.tx.QueryContext(q.Context(), "SELECT number,modified,etag,size FROM sakura_os_parts WHERE upload=? AND number>? ORDER BY number LIMIT ?", u.id, after, p.limit+1)
	if err != nil {
		return answer{}, err
	}
	defer rows.Close()
	type part struct {
		PartNumber         int
		LastModified, ETag string
		Size               int64
	}
	parts, next := []part{}, after
	for rows.Next() {
		var one part
		if err = rows.Scan(&one.PartNumber, &one.LastModified, &one.ETag, &one.Size); err != nil {
			return answer{}, err
		}
		if len(parts) == p.limit {
			p.truncated = p.limit > 0
			break
		}
		one.ETag, next = quote(one.ETag), one.PartNumber
		parts = append(parts, one)
	}
	return answer{status: 200, document: struct {
		XMLName              xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListPartsResult"`
		Bucket, Key          string
		UploadId             string
		Initiator, Owner     *owner
		StorageClass         string
		PartNumberMarker     int
		NextPartNumberMarker int
		MaxParts             int
		EncodingType         string `xml:",omitempty"`
		IsTruncated          bool
		Part                 []part
	}{Bucket: q.name, Key: p.encode(q.key.String()), UploadId: u.id, Initiator: q.owner(), Owner: q.owner(), StorageClass: "STANDARD", PartNumberMarker: after, NextPartNumberMarker: next, MaxParts: p.limit, EncodingType: p.encoding, IsTruncated: p.truncated, Part: parts}}, rows.Err()
}
