package kms

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"hash/crc32"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// algorithm is one that the simulator has. hash is that of the digest, of OAEP
// or of the MAC. Bits is the size of an RSA modulus or of a secret.
type algorithm struct {
	number  int
	purpose string
	bits    int
	hash    crypto.Hash
}

const (
	encrypting = "ENCRYPT_DECRYPT"
	raw        = "RAW_ENCRYPT_DECRYPT"
	signing    = "ASYMMETRIC_SIGN"
	opening    = "ASYMMETRIC_DECRYPT"
	mac        = "MAC"
)

// https://docs.cloud.google.com/kms/docs/algorithms and, for the numbers, the
// enum of the published protocol buffers. The secret of a MAC is as long as its
// digest.
var algorithms = map[string]algorithm{
	"GOOGLE_SYMMETRIC_ENCRYPTION":  {1, encrypting, 256, 0},
	"AES_128_GCM":                  {41, raw, 128, 0},
	"AES_256_GCM":                  {19, raw, 256, 0},
	"RSA_SIGN_PSS_2048_SHA256":     {2, signing, 2048, crypto.SHA256},
	"RSA_SIGN_PSS_3072_SHA256":     {3, signing, 3072, crypto.SHA256},
	"RSA_SIGN_PSS_4096_SHA256":     {4, signing, 4096, crypto.SHA256},
	"RSA_SIGN_PSS_4096_SHA512":     {15, signing, 4096, crypto.SHA512},
	"RSA_SIGN_PKCS1_2048_SHA256":   {5, signing, 2048, crypto.SHA256},
	"RSA_SIGN_PKCS1_3072_SHA256":   {6, signing, 3072, crypto.SHA256},
	"RSA_SIGN_PKCS1_4096_SHA256":   {7, signing, 4096, crypto.SHA256},
	"RSA_SIGN_PKCS1_4096_SHA512":   {16, signing, 4096, crypto.SHA512},
	"RSA_SIGN_RAW_PKCS1_2048":      {28, signing, 2048, 0},
	"RSA_SIGN_RAW_PKCS1_3072":      {29, signing, 3072, 0},
	"RSA_SIGN_RAW_PKCS1_4096":      {30, signing, 4096, 0},
	"RSA_DECRYPT_OAEP_2048_SHA256": {8, opening, 2048, crypto.SHA256},
	"RSA_DECRYPT_OAEP_3072_SHA256": {9, opening, 3072, crypto.SHA256},
	"RSA_DECRYPT_OAEP_4096_SHA256": {10, opening, 4096, crypto.SHA256},
	"RSA_DECRYPT_OAEP_4096_SHA512": {17, opening, 4096, crypto.SHA512},
	"RSA_DECRYPT_OAEP_2048_SHA1":   {37, opening, 2048, crypto.SHA1},
	"RSA_DECRYPT_OAEP_3072_SHA1":   {38, opening, 3072, crypto.SHA1},
	"RSA_DECRYPT_OAEP_4096_SHA1":   {39, opening, 4096, crypto.SHA1},
	"EC_SIGN_P256_SHA256":          {12, signing, 256, crypto.SHA256},
	"EC_SIGN_P384_SHA384":          {13, signing, 384, crypto.SHA384},
	"EC_SIGN_ED25519":              {40, signing, 256, 0},
	"HMAC_SHA256":                  {32, mac, 256, crypto.SHA256},
	"HMAC_SHA1":                    {33, mac, 160, crypto.SHA1},
	"HMAC_SHA384":                  {34, mac, 384, crypto.SHA384},
	"HMAC_SHA512":                  {35, mac, 512, crypto.SHA512},
	"HMAC_SHA224":                  {36, mac, 224, crypto.SHA224},
}

const minRSABits = 2048 // more than any secret has

// generate makes the material of a new version: the secret itself, or a private
// key in PKCS #8. The size of a key tells the algorithms apart that have one.
func (a algorithm) generate() ([]byte, error) {
	var private any
	var err error
	switch {
	case a.purpose == encrypting || a.purpose == raw || a.purpose == mac:
		secret := make([]byte, a.bits/8)
		rand.Read(secret)
		return secret, nil
	case a.bits >= minRSABits:
		private, err = rsa.GenerateKey(rand.Reader, a.bits)
	case a.hash == 0:
		_, private, err = ed25519.GenerateKey(rand.Reader)
	case a.bits == 384:
		private, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	default:
		private, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}
	if err != nil {
		return nil, err
	}
	return x509.MarshalPKCS8PrivateKey(private)
}

func signer(secret []byte) (crypto.Signer, error) {
	private, err := x509.ParsePKCS8PrivateKey(secret)
	if err != nil {
		return nil, err
	}
	s, ok := private.(crypto.Signer)
	if !ok {
		return nil, errors.New("the material is not that of a private key")
	}
	return s, nil
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func sum(data []byte) jsonwire.Int64 { return jsonwire.Int64(crc32.Checksum(data, castagnoli)) }

// part is a member of a request with the checksum that came with it.
type part struct {
	member string // as in the verified members of the reply
	data   rest.Bytes
	sum    *jsonwire.Int64
}

// verify refuses data that is too long or does not have its checksum. It begins
// the reply, which says of which data the caller sent a checksum.
func verify(most int, parts ...part) (map[string]any, error) {
	reply := map[string]any{"protectionLevel": software}
	for _, p := range parts {
		field := strings.ToLower(capital.ReplaceAllString(p.member, "${1}_$2"))
		if len(p.data) > most {
			return nil, rest.Invalid("The field %s is larger than %d bytes.", field, most)
		}
		if p.sum != nil && *p.sum != sum(p.data) {
			return nil, rest.Invalid("The checksum in field %s_crc32c did not match the data in field %s.", field, field)
		}
		reply["verified"+p.member+"Crc32c"] = p.sum != nil
	}
	return reply, nil
}

var capital = regexp.MustCompile(`([a-z])([A-Z])`)

// used is an enabled version with its material.
type used struct {
	algorithm
	id      string // of the algorithm
	name    string
	number  int
	primary bool
	secret  []byte
}

// use reads the version with these IDs, or the primary version of the key if
// they name one, for a method that keys of these purposes have.
func (e *Engine) use(q *rest.Request, ids []string, purposes ...string) (used, error) {
	var u used
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		k, err := e.key(tx, ids)
		if err != nil {
			return err
		}
		if !slices.Contains(purposes, string(k.spec.Purpose)) {
			return rest.FailedPrecondition("The key has the purpose %s. This method requires %s.", k.spec.Purpose, strings.Join(purposes, " or "))
		}
		if len(ids) == 3 {
			if k.primary == 0 {
				return rest.FailedPrecondition("%s has no primary version.", e.name(ids...))
			}
			ids = append(ids[:3:3], strconv.Itoa(k.primary))
		}
		_, v, err := e.version(tx, ids)
		if err != nil {
			return err
		}
		u = used{algorithm: algorithms[v.algorithm], id: v.algorithm, name: e.name(ids...), number: v.number, primary: v.number == k.primary}
		if v.state != "ENABLED" {
			return rest.FailedPrecondition("%s is not enabled, current state is: %s.", u.name, v.state)
		}
		u.secret, err = keyMaterial.Get(tx, v.seq)
		return err
	})
	return u, err
}

func gcm(secret []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

const nonceSize, tagSize = 12, 16 // of AES-GCM

func seal(u used, data, additional []byte) (nonce, sealed []byte, err error) {
	aead, err := gcm(u.secret)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, nonceSize)
	rand.Read(nonce)
	return nonce, aead.Seal(nil, nonce, data, additional), nil
}

func open(u used, nonce, sealed, additional []byte) ([]byte, error) {
	aead, err := gcm(u.secret)
	if err != nil {
		return nil, err
	}
	data, err := aead.Open([]byte{}, nonce, sealed, additional)
	if err != nil {
		return nil, rest.Invalid("Decryption failed: the ciphertext is invalid.")
	}
	return data, nil
}

// mark begins a ciphertext of Encrypt. The format is that of this simulator:
// Cloud KMS documents none, and neither reads the other's. A tag of the key and
// the number of the version follow, then the nonce and the data.
const (
	mark    = "TCSIMGKMS1"
	keyTag  = 8
	headEnd = len(mark) + keyTag + 4
)

func head(keyName string) []byte {
	digest := sha256.Sum256([]byte(keyName))
	return append([]byte(mark), digest[:keyTag]...)
}

// bound is the additional data that ties a ciphertext to its version too.
func bound(name string, additional []byte) []byte {
	return append(append([]byte(name), 0), additional...)
}

type encryptRequest struct {
	Plaintext         rest.Bytes      `json:"plaintext"`
	PlaintextSum      *jsonwire.Int64 `json:"plaintextCrc32c"`
	AdditionalData    rest.Bytes      `json:"additionalAuthenticatedData"`
	AdditionalDataSum *jsonwire.Int64 `json:"additionalAuthenticatedDataCrc32c"`
}

func (in *encryptRequest) read(q *rest.Request, name, why string) (map[string]any, error) {
	if err := q.Decode(name, why, in); err != nil {
		return nil, err
	}
	return verify(maxData, part{"Plaintext", in.Plaintext, in.PlaintextSum}, part{"AdditionalAuthenticatedData", in.AdditionalData, in.AdditionalDataSum})
}

func (e *Engine) encrypt(q *rest.Request) (any, error) {
	var in encryptRequest
	reply, err := in.read(q, "EncryptRequest", noMembers)
	if err != nil {
		return nil, err
	}
	u, err := e.use(q, q.IDs, encrypting)
	if err != nil {
		return nil, err
	}
	nonce, sealed, err := seal(u, in.Plaintext, bound(u.name, in.AdditionalData))
	if err != nil {
		return nil, err
	}
	text := binary.BigEndian.AppendUint32(head(e.name(q.IDs[:3]...)), uint32(u.number))
	text = append(append(text, nonce...), sealed...)
	reply["name"], reply["ciphertext"], reply["ciphertextCrc32c"] = u.name, text, sum(text)
	return reply, nil
}

func (e *Engine) decrypt(q *rest.Request) (any, error) {
	var in struct {
		Ciphertext        rest.Bytes      `json:"ciphertext"`
		CiphertextSum     *jsonwire.Int64 `json:"ciphertextCrc32c"`
		AdditionalData    rest.Bytes      `json:"additionalAuthenticatedData"`
		AdditionalDataSum *jsonwire.Int64 `json:"additionalAuthenticatedDataCrc32c"`
	}
	if err := q.Decode("DecryptRequest", noMembers, &in); err != nil {
		return nil, err
	}
	if _, err := verify(headEnd+nonceSize+maxData+tagSize, part{"Ciphertext", in.Ciphertext, in.CiphertextSum}, part{"AdditionalAuthenticatedData", in.AdditionalData, in.AdditionalDataSum}); err != nil {
		return nil, err
	}
	version := uint32(0) // which no key has
	if len(in.Ciphertext) >= headEnd+nonceSize+tagSize && bytes.HasPrefix(in.Ciphertext, head(e.name(q.IDs...))) {
		version = binary.BigEndian.Uint32(in.Ciphertext[headEnd-4:])
	}
	u, err := e.use(q, append(q.IDs[:3:3], strconv.FormatUint(uint64(version), 10)), encrypting)
	if errors.Is(err, errNoVersion) {
		return nil, rest.Invalid("Decryption failed: verify that 'name' refers to the correct CryptoKey.")
	}
	if err != nil {
		return nil, err
	}
	data, err := open(u, in.Ciphertext[headEnd:headEnd+nonceSize], in.Ciphertext[headEnd+nonceSize:], bound(u.name, in.AdditionalData))
	if err != nil {
		return nil, err
	}
	return map[string]any{"plaintext": data, "plaintextCrc32c": sum(data), "usedPrimary": u.primary, "protectionLevel": software}, nil
}

func (e *Engine) rawEncrypt(q *rest.Request) (any, error) {
	var in encryptRequest
	reply, err := in.read(q, "RawEncryptRequest", "The simulator makes the initialization vector: AES-GCM is not safe with one that a caller repeats.")
	if err != nil {
		return nil, err
	}
	u, err := e.use(q, q.IDs, raw)
	if err != nil {
		return nil, err
	}
	nonce, sealed, err := seal(u, in.Plaintext, in.AdditionalData)
	if err != nil {
		return nil, err
	}
	reply["name"], reply["ciphertext"], reply["ciphertextCrc32c"], reply["tagLength"] = u.name, sealed, sum(sealed), tagSize
	reply["initializationVector"], reply["initializationVectorCrc32c"], reply["verifiedInitializationVectorCrc32c"] = nonce, sum(nonce), false
	return reply, nil
}

func (e *Engine) rawDecrypt(q *rest.Request) (any, error) {
	var in struct {
		Ciphertext        rest.Bytes      `json:"ciphertext"`
		CiphertextSum     *jsonwire.Int64 `json:"ciphertextCrc32c"`
		AdditionalData    rest.Bytes      `json:"additionalAuthenticatedData"`
		AdditionalDataSum *jsonwire.Int64 `json:"additionalAuthenticatedDataCrc32c"`
		Vector            rest.Bytes      `json:"initializationVector"`
		VectorSum         *jsonwire.Int64 `json:"initializationVectorCrc32c"`
		TagLength         int             `json:"tagLength"`
	}
	if err := q.Decode("RawDecryptRequest", noMembers, &in); err != nil {
		return nil, err
	}
	reply, err := verify(maxData+tagSize, part{"Ciphertext", in.Ciphertext, in.CiphertextSum}, part{"AdditionalAuthenticatedData", in.AdditionalData, in.AdditionalDataSum},
		part{"InitializationVector", in.Vector, in.VectorSum})
	if err != nil {
		return nil, err
	}
	if len(in.Vector) != nonceSize || in.TagLength != 0 && in.TagLength != tagSize {
		return nil, rest.Invalid("An initialization vector has %d bytes and the tag %d.", nonceSize, tagSize)
	}
	u, err := e.use(q, q.IDs, raw)
	if err != nil {
		return nil, err
	}
	data, err := open(u, in.Vector, in.Ciphertext, in.AdditionalData)
	reply["plaintext"], reply["plaintextCrc32c"] = data, sum(data)
	return reply, err
}

func (e *Engine) getPublicKey(q *rest.Request) (any, error) {
	format := q.Query.Get("publicKeyFormat")
	switch format {
	case "", "0", "PUBLIC_KEY_FORMAT_UNSPECIFIED":
		format = ""
	case "1", "PEM":
		format = "PEM"
	case "2", "DER":
		format = "DER"
	default:
		return nil, rest.Invalid("publicKeyFormat must be PEM or DER for the algorithms of the simulator.")
	}
	u, err := e.use(q, q.IDs, signing, opening)
	if err != nil {
		return nil, err
	}
	private, err := signer(u.secret)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(private.Public())
	if err != nil {
		return nil, err
	}
	reply := map[string]any{"name": u.name, "algorithm": u.id, "protectionLevel": software}
	text := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	switch format {
	case "":
		reply["pem"], reply["pemCrc32c"] = string(text), sum(text)
	case "PEM":
		der = text
		fallthrough
	default:
		reply["publicKeyFormat"], reply["publicKey"] = format, map[string]any{"data": der, "crc32cChecksum": sum(der)}
	}
	return reply, nil
}

func (e *Engine) asymmetricSign(q *rest.Request) (any, error) {
	var in struct {
		Data      rest.Bytes      `json:"data"`
		DataSum   *jsonwire.Int64 `json:"dataCrc32c"`
		DigestSum *jsonwire.Int64 `json:"digestCrc32c"`
		Digest    struct {
			SHA256 rest.Bytes `json:"sha256"`
			SHA384 rest.Bytes `json:"sha384"`
			SHA512 rest.Bytes `json:"sha512"`
		} `json:"digest"`
	}
	if err := q.Decode("AsymmetricSignRequest", noMembers, &in); err != nil {
		return nil, err
	}
	digests := map[crypto.Hash]rest.Bytes{crypto.SHA256: in.Digest.SHA256, crypto.SHA384: in.Digest.SHA384, crypto.SHA512: in.Digest.SHA512}
	digest := slices.Concat(in.Digest.SHA256, in.Digest.SHA384, in.Digest.SHA512) // of which only one can be
	if (len(digest) == 0) == (in.Data == nil) {
		return nil, rest.Invalid("Exactly one of data and digest is required.")
	}
	reply, err := verify(maxData, part{"Data", in.Data, in.DataSum}, part{"Digest", digest, in.DigestSum})
	if err != nil {
		return nil, err
	}
	u, err := e.use(q, q.IDs, signing)
	if err != nil {
		return nil, err
	}
	input := []byte(in.Data)
	switch {
	case u.hash == 0 && len(digest) > 0:
		return nil, rest.Invalid("The algorithm %s signs data, not a digest.", u.id)
	case u.hash == 0 && u.bits >= 2048 && len(input) > u.bits/8-11:
		return nil, rest.Invalid("The algorithm %s signs at most %d bytes.", u.id, u.bits/8-11)
	case u.hash != 0 && len(digest) > 0:
		if input = digests[u.hash]; len(input) != u.hash.Size() || len(digest) != len(input) {
			return nil, rest.Invalid("The algorithm %s signs a digest of %s with %d bytes.", u.id, u.hash, u.hash.Size())
		}
	case u.hash != 0:
		h := u.hash.New()
		h.Write(input)
		input = h.Sum(nil)
	}
	private, err := signer(u.secret)
	if err != nil {
		return nil, err
	}
	options := crypto.SignerOpts(u.hash)
	if strings.HasPrefix(u.id, "RSA_SIGN_PSS") {
		options = &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: u.hash}
	}
	signature, err := private.Sign(rand.Reader, input, options)
	reply["name"], reply["signature"], reply["signatureCrc32c"] = u.name, signature, sum(signature)
	return reply, err
}

func (e *Engine) asymmetricDecrypt(q *rest.Request) (any, error) {
	var in struct {
		Ciphertext    rest.Bytes      `json:"ciphertext"`
		CiphertextSum *jsonwire.Int64 `json:"ciphertextCrc32c"`
	}
	if err := q.Decode("AsymmetricDecryptRequest", noMembers, &in); err != nil {
		return nil, err
	}
	reply, err := verify(maxData, part{"Ciphertext", in.Ciphertext, in.CiphertextSum})
	if err != nil {
		return nil, err
	}
	u, err := e.use(q, q.IDs, opening)
	if err != nil {
		return nil, err
	}
	private, err := signer(u.secret)
	if err != nil {
		return nil, err
	}
	key, ok := private.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the material is not that of an RSA key")
	}
	data, err := rsa.DecryptOAEP(u.hash.New(), nil, key, in.Ciphertext, nil)
	if err != nil {
		return nil, rest.Invalid("Decryption failed: the ciphertext is invalid.")
	}
	reply["plaintext"], reply["plaintextCrc32c"] = data, sum(data)
	return reply, nil
}

func (u used) tag(data []byte) []byte {
	h := hmac.New(u.hash.New, u.secret)
	h.Write(data)
	return h.Sum(nil)
}

func (e *Engine) macSign(q *rest.Request) (any, error) {
	var in struct {
		Data    rest.Bytes      `json:"data"`
		DataSum *jsonwire.Int64 `json:"dataCrc32c"`
	}
	if err := q.Decode("MacSignRequest", noMembers, &in); err != nil {
		return nil, err
	}
	reply, err := verify(maxData, part{"Data", in.Data, in.DataSum})
	if err != nil {
		return nil, err
	}
	u, err := e.use(q, q.IDs, mac)
	if err != nil {
		return nil, err
	}
	tag := u.tag(in.Data)
	reply["name"], reply["mac"], reply["macCrc32c"] = u.name, tag, sum(tag)
	return reply, nil
}

func (e *Engine) macVerify(q *rest.Request) (any, error) {
	var in struct {
		Data    rest.Bytes      `json:"data"`
		DataSum *jsonwire.Int64 `json:"dataCrc32c"`
		MAC     rest.Bytes      `json:"mac"`
		MACSum  *jsonwire.Int64 `json:"macCrc32c"`
	}
	if err := q.Decode("MacVerifyRequest", noMembers, &in); err != nil {
		return nil, err
	}
	reply, err := verify(maxData, part{"Data", in.Data, in.DataSum}, part{"Mac", in.MAC, in.MACSum})
	if err != nil {
		return nil, err
	}
	u, err := e.use(q, q.IDs, mac)
	if err != nil {
		return nil, err
	}
	same := hmac.Equal(in.MAC, u.tag(in.Data))
	reply["name"], reply["success"], reply["verifiedSuccessIntegrity"] = u.name, same, same
	return reply, nil
}
