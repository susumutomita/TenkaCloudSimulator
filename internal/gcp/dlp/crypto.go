package dlp

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"math/big"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// keys are the keys of one request.
type keys struct {
	transient map[string][]byte
	stored    bool // for a template, which must not have a key
}

// read returns the key that a configuration gives. An error never has a part of
// a key in it.
func (k *keys) read(c *cryptoKey, where string, sizes ...int) ([]byte, error) {
	switch {
	case c == nil:
		return nil, rest.Invalid("%s requires a cryptoKey.", where)
	case len(c.KmsWrapped) > 0:
		return nil, rest.Invalid("%s.cryptoKey.kmsWrapped is not supported: the simulator does not unwrap keys with Cloud KMS. Use transient or unwrapped.", where)
	case (c.Transient == nil) == (c.Unwrapped == nil):
		return nil, rest.Invalid("%s.cryptoKey must have one of transient and unwrapped.", where)
	case c.Unwrapped != nil && k.stored:
		return nil, rest.Invalid("%s.cryptoKey.unwrapped cannot be in a template: the simulator does not store keys. Send the configuration with the request.", where)
	case c.Unwrapped != nil:
		for _, size := range sizes {
			if len(c.Unwrapped.Key) == size {
				return c.Unwrapped.Key, nil
			}
		}
		return nil, rest.Invalid("%s.cryptoKey.unwrapped.key must have one of these lengths in bytes: %v.", where, sizes)
	case c.Transient.Name == "":
		return nil, rest.Invalid("%s.cryptoKey.transient.name is required.", where)
	}
	key := k.transient[c.Transient.Name]
	if key == nil {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
		k.transient[c.Transient.Name] = key
	}
	return key, nil
}

func mac(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(text))
	return h.Sum(nil)
}

// siv is AES-SIV of RFC 5297 with an empty associated text, as Google uses it.
// The documentation says that a key is expanded to 64 bytes, but not how. HKDF
// with SHA-256, no salt and no info, and a first byte 1 before the result, gives
// the tokens of the example in "Field transformations example" of
// https://docs.cloud.google.com/sensitive-data-protection/docs/deidentify-sensitive-data
type siv struct{ mac, stream cipher.Block }

func newSIV(key []byte) (*siv, error) {
	long, err := hkdf.Key(sha256.New, key, nil, "", 64)
	if err != nil {
		return nil, err
	}
	s := &siv{}
	if s.mac, err = aes.NewCipher(long[:32]); err == nil {
		s.stream, err = aes.NewCipher(long[32:])
	}
	return s, err
}

const (
	sivVersion = 1
	block      = aes.BlockSize
)

func (s *siv) seal(text []byte) string {
	out := make([]byte, 1+block+len(text))
	out[0] = sivVersion
	tag := s.tag(text)
	copy(out[1:], tag[:])
	s.xor(tag, out[1+block:], text)
	return base64.StdEncoding.EncodeToString(out)
}

func (s *siv) open(token string) ([]byte, bool) {
	raw, err := base64.StdEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) < 1+block || raw[0] != sivVersion {
		return nil, false
	}
	tag := [block]byte(raw[1:])
	text := make([]byte, len(raw)-1-block)
	s.xor(tag, text, raw[1+block:])
	expected := s.tag(text)
	return text, subtle.ConstantTimeCompare(tag[:], expected[:]) == 1
}

func (s *siv) xor(tag [block]byte, to, from []byte) {
	tag[8] &= 0x7f
	tag[12] &= 0x7f
	cipher.NewCTR(s.stream, tag[:]).XORKeyStream(to, from)
}

// tag is S2V of RFC 5297 for one empty string and the text.
func (s *siv) tag(text []byte) [block]byte {
	d, none := s.cmac(make([]byte, block)), s.cmac(nil)
	double(&d)
	subtle.XORBytes(d[:], d[:], none[:])
	last := bytes.Clone(text)
	if len(text) < block {
		double(&d)
		last = append(last, 0x80)
		last = append(last, make([]byte, block-len(last))...)
	}
	end := last[len(last)-block:]
	subtle.XORBytes(end, end, d[:])
	return s.cmac(last)
}

// cmac is AES-CMAC of RFC 4493.
func (s *siv) cmac(text []byte) (sum [block]byte) {
	var sub, last [block]byte
	s.mac.Encrypt(sub[:], sub[:])
	double(&sub)
	for ; len(text) > block; text = text[block:] {
		subtle.XORBytes(sum[:], sum[:], text[:block])
		s.mac.Encrypt(sum[:], sum[:])
	}
	if copy(last[:], text) < block {
		last[len(text)] = 0x80
		double(&sub)
	}
	subtle.XORBytes(sum[:], sum[:], last[:])
	subtle.XORBytes(sum[:], sum[:], sub[:])
	s.mac.Encrypt(sum[:], sum[:])
	return sum
}

// double multiplies by x in the field of RFC 5297.
func double(b *[block]byte) {
	high, low := binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
	carry := high >> 63
	binary.BigEndian.PutUint64(b[:8], high<<1|low>>63)
	binary.BigEndian.PutUint64(b[8:], low<<1^carry*0x87)
}

// pick returns a random number from 0 to n-1.
func pick(n int) int {
	i, _ := rand.Int(rand.Reader, big.NewInt(int64(n)))
	return int(i.Int64())
}
