package aws

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"net/http"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	s3FullObject = "FULL_OBJECT"
	s3Composite  = "COMPOSITE"
	s3CRC64NVME  = "CRC64NVME"
)

var (
	s3Castagnoli = crc32.MakeTable(crc32.Castagnoli)
	// The reversed form of the CRC-64/NVME polynomial 0xad93d23594c93659.
	s3NVMe = crc64.MakeTable(0x9a6c9329ac4bc9b5)
)

// s3ChecksumAlgorithm is one object checksum this simulator can verify. Its
// header is x-amz-checksum-<name> and its XML member is Checksum<NAME>.
type s3ChecksumAlgorithm struct {
	name string
	new  func() hash.Hash
}

var s3ChecksumAlgorithms = []s3ChecksumAlgorithm{
	{"CRC32", func() hash.Hash { return crc32.NewIEEE() }},
	{"CRC32C", func() hash.Hash { return crc32.New(s3Castagnoli) }},
	{s3CRC64NVME, func() hash.Hash { return crc64.New(s3NVMe) }},
	{"SHA1", sha1.New},
	{"SHA256", sha256.New},
}

func s3FindAlgorithm(name string) (s3ChecksumAlgorithm, bool) {
	for _, a := range s3ChecksumAlgorithms {
		if a.name == name {
			return a, true
		}
	}
	return s3ChecksumAlgorithm{}, false
}
func (a s3ChecksumAlgorithm) header() string {
	return "x-amz-checksum-" + strings.ToLower(a.name)
}
func (a s3ChecksumAlgorithm) digest(data []byte) []byte {
	h := a.new()
	h.Write(data)
	return h.Sum(nil)
}

// s3Checksum is the checksum saved with an object version. An upload saves the
// algorithm and type its parts and its completed object use, without a value.
type s3Checksum struct {
	Algorithm string `json:"algorithm"`
	Type      string `json:"type,omitempty"`
	Value     string `json:"value,omitempty"`
}

func (c *s3Checksum) writeHeaders(h http.Header) {
	if c != nil {
		h.Set("x-amz-checksum-"+strings.ToLower(c.Algorithm), c.Value)
		h.Set("x-amz-checksum-type", c.Type)
	}
}

// s3ChecksumFields are the XML members which name one checksum by algorithm.
type s3ChecksumFields struct {
	ChecksumCRC32     string `xml:",omitempty"`
	ChecksumCRC32C    string `xml:",omitempty"`
	ChecksumCRC64NVME string `xml:",omitempty"`
	ChecksumSHA1      string `xml:",omitempty"`
	ChecksumSHA256    string `xml:",omitempty"`
}

func (f *s3ChecksumFields) value(algorithm string) *string {
	switch algorithm {
	case "CRC32":
		return &f.ChecksumCRC32
	case "CRC32C":
		return &f.ChecksumCRC32C
	case s3CRC64NVME:
		return &f.ChecksumCRC64NVME
	case "SHA1":
		return &f.ChecksumSHA1
	default:
		return &f.ChecksumSHA256
	}
}
func s3ChecksumXML(c *s3Checksum) s3ChecksumFields {
	var f s3ChecksumFields
	if c != nil {
		*f.value(c.Algorithm) = c.Value
	}
	return f
}

// s3FullChecksum computes the checksum of a complete body.
func s3FullChecksum(algorithm string, data []byte) (*s3Checksum, error) {
	a, ok := s3FindAlgorithm(algorithm)
	if !ok {
		return nil, core.Fail("InternalError", "Saved S3 checksum algorithm is invalid.")
	}
	return &s3Checksum{Algorithm: a.name, Type: s3FullObject, Value: base64.StdEncoding.EncodeToString(a.digest(data))}, nil
}

func s3ContentMD5(h http.Header, data []byte) error {
	sum := md5.Sum(data)
	if expected := h.Get("Content-MD5"); expected != "" && expected != base64.StdEncoding.EncodeToString(sum[:]) {
		return fmt.Errorf("The Content-MD5 checksum does not match the object body.")
	}
	return nil
}

// checksums verifies every body checksum which the request carries.
func checksums(r *http.Request, data []byte) error {
	if err := s3ContentMD5(r.Header, data); err != nil {
		return err
	}
	for _, a := range s3ChecksumAlgorithms {
		if expected := r.Header.Get(a.header()); expected != "" && expected != base64.StdEncoding.EncodeToString(a.digest(data)) {
			return fmt.Errorf("The %s checksum does not match the object body.", a.header())
		}
	}
	return nil
}

// s3HasChecksum reports whether the request names one of the body checksums
// that checksums verifies, for operations whose AWS model requires one.
func s3HasChecksum(r *http.Request) bool {
	sent, _ := s3SentChecksum(r.Header)
	return r.Header.Get("Content-MD5") != "" || sent != nil
}

// s3SentChecksum returns the one x-amz-checksum value of a request, which the
// caller verifies and may save. AWS accepts at most one of these headers.
func s3SentChecksum(h http.Header) (*s3Checksum, error) {
	var sent *s3Checksum
	for _, a := range s3ChecksumAlgorithms {
		if value := h.Get(a.header()); value != "" {
			if sent != nil {
				return sent, core.Fail("InvalidRequest", "Expecting a single x-amz-checksum- header. Multiple checksum Types are not allowed.")
			}
			sent = &s3Checksum{Algorithm: a.name, Type: s3FullObject, Value: value}
		}
	}
	return sent, nil
}

// s3BodyChecksum verifies the checksums of an uploaded body and returns the
// one to save. The SDK header only names an algorithm, so it needs its value.
func s3BodyChecksum(r *http.Request, data []byte) (*s3Checksum, error) {
	sent, err := s3SentChecksum(r.Header)
	if err != nil {
		return nil, err
	}
	if named := r.Header.Get("x-amz-sdk-checksum-algorithm"); named != "" {
		if _, ok := s3FindAlgorithm(named); !ok {
			return nil, core.Fail("NotImplemented", "Unsupported checksum algorithm: use CRC32, CRC32C, CRC64NVME, SHA1 or SHA256.")
		}
		if sent == nil {
			return nil, core.Fail("InvalidRequest", "x-amz-sdk-checksum-algorithm specified, but no corresponding x-amz-checksum-* header was found.")
		}
		if sent.Algorithm != named {
			return nil, core.Fail("BadDigest", "The x-amz-sdk-checksum-algorithm and the x-amz-checksum- header name different algorithms.")
		}
	}
	if err = checksums(r, data); err != nil {
		return nil, core.Fail("BadDigest", err.Error())
	}
	return sent, nil
}

// s3UploadChecksum reads the algorithm and type a multipart upload declares.
func s3UploadChecksum(h http.Header) (*s3Checksum, error) {
	name, kind := h.Get("x-amz-checksum-algorithm"), h.Get("x-amz-checksum-type")
	if kind != "" && kind != s3FullObject && kind != s3Composite {
		return nil, core.Fail("InvalidRequest", "Value for x-amz-checksum-type header is invalid.")
	}
	if name == "" {
		if kind != "" {
			return nil, core.Fail("InvalidRequest", "The x-amz-checksum-type header can only be used with the x-amz-checksum-algorithm header.")
		}
		return nil, nil
	}
	if _, ok := s3FindAlgorithm(name); !ok {
		return nil, core.Fail("NotImplemented", "Unsupported checksum algorithm: use CRC32, CRC32C, CRC64NVME, SHA1 or SHA256.")
	}
	if kind == "" {
		kind = s3Composite
		if name == s3CRC64NVME {
			kind = s3FullObject
		}
	}
	if name == s3CRC64NVME && kind == s3Composite || strings.HasPrefix(name, "SHA") && kind == s3FullObject {
		return nil, core.Fail("InvalidRequest", "The "+kind+" checksum type cannot be used with the "+strings.ToLower(name)+" checksum algorithm.")
	}
	return &s3Checksum{Algorithm: name, Type: kind}, nil
}

// s3PartChecksum decides the checksum of one part. An upload without a declared
// algorithm accepts a verified part checksum, but saves none with the part.
func s3PartChecksum(upload, sent *s3Checksum, data []byte) (*s3Checksum, error) {
	if upload == nil || sent == nil && upload.Type == s3FullObject {
		if upload == nil {
			return sent, nil
		}
		return s3FullChecksum(upload.Algorithm, data)
	}
	actual := "null"
	if sent != nil {
		actual = strings.ToLower(sent.Algorithm)
	}
	if sent == nil || sent.Algorithm != upload.Algorithm {
		return nil, core.Fail("InvalidRequest", "Checksum Type mismatch occurred, expected checksum Type: "+strings.ToLower(upload.Algorithm)+", actual checksum Type: "+actual)
	}
	return sent, nil
}

// s3Expected is what a CompleteMultipartUpload request says about the object.
type s3Expected struct {
	Checksum *s3Checksum
	Type     string
	Size     string
}

// s3Completion checks the parts and the object of one completion.
type s3Completion struct {
	upload   *s3Checksum
	expected s3Expected
	parts    int
	digests  []byte
}

func s3NewCompletion(upload *s3Checksum, parts []S3Part, expected s3Expected) (*s3Completion, error) {
	c := &s3Completion{upload: upload, expected: expected, parts: len(parts)}
	// AWS stores a CRC64NVME of the whole object even if the upload declared no
	// algorithm. It documents that it accepts any other object checksum of such
	// an upload without validating or saving it.
	if sent := expected.Checksum; upload == nil && sent != nil {
		if sent.Algorithm == s3CRC64NVME {
			c.upload = &s3Checksum{Algorithm: s3CRC64NVME, Type: s3FullObject}
		} else {
			c.expected.Checksum = nil
		}
	}
	kind := s3FullObject
	if c.upload != nil {
		kind = c.upload.Type
	}
	if expected.Type != "" && expected.Type != kind {
		return nil, core.Fail("BadDigest", "The x-amz-checksum-type does not match the checksum type of the multipart upload.")
	}
	if c.upload == nil {
		return c, nil
	}
	if sent := c.expected.Checksum; sent != nil && sent.Algorithm != c.upload.Algorithm {
		return nil, core.Fail("InvalidRequest", "Checksum Type mismatch occurred, expected checksum Type: "+strings.ToLower(c.upload.Algorithm)+", actual checksum Type: "+strings.ToLower(sent.Algorithm))
	}
	if c.upload.Type == s3Composite {
		for i, p := range parts {
			if *p.value(c.upload.Algorithm) == "" {
				return nil, core.Fail("InvalidRequest", fmt.Sprintf("The upload was created using a %s checksum. The complete request must include the checksum for each part. It was missing for part %d in the request.", strings.ToLower(c.upload.Algorithm), p.Number))
			}
			if p.Number != i+1 {
				return nil, core.Fail("InvalidPartOrder", "Parts of an upload with a composite checksum must use consecutive part numbers that begin with 1.")
			}
		}
	}
	return c, nil
}

// part verifies the checksums the request repeats for one part.
func (c *s3Completion) part(p S3Part, data []byte) error {
	for _, a := range s3ChecksumAlgorithms {
		composite := c.upload != nil && c.upload.Type == s3Composite && c.upload.Algorithm == a.name
		sent := *p.value(a.name)
		if sent == "" && !composite {
			continue
		}
		digest := a.digest(data)
		if sent != base64.StdEncoding.EncodeToString(digest) {
			return core.Fail("InvalidPart", "A requested part or its checksum does not match.")
		}
		if composite {
			c.digests = append(c.digests, digest...)
		}
	}
	return nil
}

// object verifies the completed object and returns the checksum to save.
func (c *s3Completion) object(data []byte) (*s3Checksum, error) {
	if c.expected.Size != "" && c.expected.Size != strconv.Itoa(len(data)) {
		return nil, core.Fail("InvalidRequest", "The provided x-amz-mp-object-size does not match the size of the completed object.")
	}
	if c.upload == nil {
		return nil, nil
	}
	body, suffix := data, ""
	if c.upload.Type == s3Composite {
		body, suffix = c.digests, "-"+strconv.Itoa(c.parts)
	}
	saved, err := s3FullChecksum(c.upload.Algorithm, body)
	if err != nil {
		return nil, err
	}
	if sent := c.expected.Checksum; sent != nil && sent.Value != saved.Value && sent.Value != saved.Value+suffix {
		return nil, core.Fail("BadDigest", "The "+strings.ToLower(sent.Algorithm)+" you specified did not match the calculated checksum.")
	}
	saved.Type, saved.Value = c.upload.Type, saved.Value+suffix
	return saved, nil
}
