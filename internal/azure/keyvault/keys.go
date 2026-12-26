package keyvault

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	_ "crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"math/big"
	"slices"
	"strings"
)

// keySource is the wish for a key, which an operation returns as its error: a
// keySpec for a new key, or a jsonWebKey for the one to import.
type keySource interface {
	error
	generate() (crypto.Signer, error)
}

// keySpec is the kind of a key: an RSA key of a size, or a key on a curve.
type keySpec struct {
	curve string
	bits  int
}

func (keySpec) Error() string     { return "a new key is needed" }
func (*jsonWebKey) Error() string { return "a key must be read" }

// madeKey is a key in the forms in which it is stored.
type madeKey struct {
	source  keySource
	spec    keySpec
	private []byte
	public  map[string]any
}

func newMadeKey(source keySource, key crypto.Signer) (*madeKey, error) {
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	public, err := publicJWK(key.Public())
	return &madeKey{source, specOf(key), private, public}, err
}

var (
	rsaSizes = []int{2048, 3072, 4096}
	curves   = map[string]elliptic.Curve{"P-256": elliptic.P256(), "P-384": elliptic.P384(), "P-521": elliptic.P521()}

	errKeyType = bad("The simulator has the key types RSA with 2048, 3072 or 4096 bits and EC with the curves P-256, P-384 and P-521. It has no HSM key, no symmetric key and no curve P-256K.")
	errKey     = bad("The key is not a valid private key in the form of a JSON Web Key.")
	errUse     = bad("The value does not fit this key and algorithm.")
)

func (s keySpec) generate() (crypto.Signer, error) {
	if s.curve != "" {
		return ecdsa.GenerateKey(curves[s.curve], rand.Reader)
	}
	return rsa.GenerateKey(rand.Reader, s.bits)
}

func specOf(key crypto.Signer) keySpec {
	switch key := key.(type) {
	case *ecdsa.PrivateKey:
		return keySpec{curve: key.Curve.Params().Name}
	case *rsa.PrivateKey:
		return keySpec{bits: key.N.BitLen()}
	}
	return keySpec{}
}

// newKey is the key that was made for this request, or the wish for it.
func (q *request) newKey(spec keySpec) (*madeKey, error) {
	if q.made == nil || q.made.source != keySource(spec) {
		return nil, spec
	}
	return q.made, nil
}

// spec is the kind of a stored key.
func (e *entry) spec() keySpec {
	if curve, _ := e.public["crv"].(string); curve != "" {
		return keySpec{curve: curve}
	}
	modulus, _ := e.public["n"].(string)
	data, _ := decode(&modulus)
	return keySpec{bits: new(big.Int).SetBytes(data).BitLen()}
}

func base64URL(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

// maxEncoded bounds a value before it is decoded. The longest one is a number
// of 4096 bits.
const maxEncoded = 1024

func decode(value *string) ([]byte, bool) {
	if value == nil || len(*value) > maxEncoded {
		return nil, false
	}
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(*value, "="))
	return data, err == nil
}

func publicJWK(key crypto.PublicKey) (map[string]any, error) {
	switch key := key.(type) {
	case *rsa.PublicKey:
		return map[string]any{"kty": "RSA", "n": base64URL(key.N.Bytes()), "e": base64URL(big.NewInt(int64(key.E)).Bytes())}, nil
	case *ecdsa.PublicKey:
		point, err := key.Bytes() // 4, x and y
		if err != nil {
			return nil, err
		}
		half := len(point) / 2
		return map[string]any{"kty": "EC", "crv": key.Curve.Params().Name, "x": base64URL(point[1 : 1+half]), "y": base64URL(point[1+half:])}, nil
	}
	return nil, errors.New("a stored key has an unknown type")
}

// keyOperations checks the operations that a key may do. Without a wish they
// are all that its type can do.
func keyOperations(wanted []string, spec keySpec) ([]string, error) {
	able := []string{"encrypt", "decrypt", "sign", "verify", "wrapKey", "unwrapKey"}
	if spec.curve != "" {
		able = []string{"sign", "verify"}
	}
	if wanted == nil {
		return able, nil
	}
	for i, operation := range wanted {
		if !slices.Contains(able, operation) || slices.Contains(wanted[:i], operation) {
			return nil, bad("The operations of this key type are %s, each at most once.", strings.Join(able, ", "))
		}
	}
	return wanted, nil
}

// store adds a version with the key.
func (q *request) store(object int64, e *entry, key *madeKey) (*response, error) {
	e.public = key.public
	if err := q.add(object, e, key.private); err != nil {
		return nil, err
	}
	return q.bundle(e), nil
}

func (q *request) createKey() (*response, error) {
	var body struct {
		Kty, Crv      *string
		Size          *int     `json:"key_size"`
		Exponent      *int     `json:"public_exponent"`
		KeyOps        []string `json:"key_ops"`
		ReleasePolicy any      `json:"release_policy"`
		Attributes    *attributes
		Tags          map[string]*string
	}
	if err := q.read(&body); err != nil {
		return nil, err
	}
	if body.Kty == nil {
		return nil, bad("The key type kty is missing.")
	}
	spec := keySpec{bits: 2048}
	switch {
	case *body.Kty == "RSA" && body.Crv == nil:
		if body.Size != nil {
			spec.bits = *body.Size
		}
	case *body.Kty == "EC" && body.Size == nil && body.Exponent == nil:
		if spec = (keySpec{curve: "P-256"}); body.Crv != nil {
			spec.curve = *body.Crv
		}
	default:
		return nil, errKeyType
	}
	if curves[spec.curve] == nil && !slices.Contains(rsaSizes, spec.bits) {
		return nil, errKeyType
	}
	if body.Exponent != nil && *body.Exponent != 65537 {
		return nil, bad("The simulator makes RSA keys with the public exponent 65537 only.")
	}
	if body.ReleasePolicy != nil {
		return nil, bad("The simulator has no exportable keys and no release policy.")
	}
	operations, err := keyOperations(body.KeyOps, spec)
	if err != nil {
		return nil, err
	}
	e := &entry{enabled: true, operations: operations, tags: map[string]*string{}}
	if err := q.apply(e, body.Attributes, body.Tags); err != nil {
		return nil, err
	}
	object, err := q.room()
	if err != nil {
		return nil, err
	}
	key, err := q.newKey(spec)
	if err != nil {
		return nil, err
	}
	return q.store(object, e, key)
}

// rotate adds a version with a new key of the same kind. It keeps the tags and
// the operations. The times nbf and exp belong to the old key.
func (q *request) rotate() (*response, error) {
	old, err := q.find(false)
	if err != nil {
		return nil, err
	}
	object, err := q.room()
	if err != nil {
		return nil, err
	}
	key, err := q.newKey(old.spec())
	if err != nil {
		return nil, err
	}
	return q.store(object, &entry{enabled: true, operations: old.operations, tags: old.tags}, key)
}

// jsonWebKey is a private key as RFC 7517 writes it.
type jsonWebKey struct {
	Kid, Kty, Crv *string
	KeyOps        []string `json:"key_ops"`
	N, E, D, X, Y *string
	P, Q          *string
	Dp, Dq, Qi    *string
	K             *string
	Hsm           *string `json:"key_hsm"`
}

func (q *request) importKey() (*response, error) {
	var body struct {
		Key           *jsonWebKey
		Hsm           *bool
		ReleasePolicy any `json:"release_policy"`
		Attributes    *attributes
		Tags          map[string]*string
	}
	if err := q.read(&body); err != nil {
		return nil, err
	}
	if body.Key == nil {
		return nil, bad("The key is missing.")
	}
	if body.Hsm != nil && *body.Hsm || body.ReleasePolicy != nil || body.Key.K != nil || body.Key.Hsm != nil {
		return nil, errKeyType
	}
	e := &entry{enabled: true, tags: map[string]*string{}}
	if err := q.apply(e, body.Attributes, body.Tags); err != nil {
		return nil, err
	}
	object, err := q.room()
	if err != nil {
		return nil, err
	}
	if q.made == nil {
		return nil, body.Key
	}
	if e.operations, err = keyOperations(body.Key.KeyOps, q.made.spec); err != nil {
		return nil, err
	}
	return q.store(object, e, q.made)
}

func (k *jsonWebKey) generate() (crypto.Signer, error) {
	if k.Kty == nil {
		return nil, errKeyType
	}
	switch *k.Kty {
	case "RSA":
		return k.rsa()
	case "EC":
		return k.ec()
	}
	return nil, errKeyType
}

func (k *jsonWebKey) rsa() (crypto.Signer, error) {
	numbers := [8]*big.Int{}
	for i, text := range []*string{k.N, k.E, k.D, k.P, k.Q, k.Dp, k.Dq, k.Qi} {
		if text == nil && i > 4 {
			continue // the last three follow from the others
		}
		data, ok := decode(text)
		if !ok {
			return nil, errKey
		}
		numbers[i] = new(big.Int).SetBytes(data)
	}
	if k.Crv != nil || k.X != nil || k.Y != nil || numbers[1].BitLen() > 31 {
		return nil, errKey
	}
	if !slices.Contains(rsaSizes, numbers[0].BitLen()) {
		return nil, errKeyType
	}
	key := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: numbers[0], E: int(numbers[1].Int64())}, D: numbers[2], Primes: numbers[3:5],
		Precomputed: rsa.PrecomputedValues{Dp: numbers[5], Dq: numbers[6], Qinv: numbers[7]}}
	if key.Precompute(); key.Validate() != nil {
		return nil, errKey
	}
	return key, nil
}

func (k *jsonWebKey) ec() (crypto.Signer, error) {
	if k.Crv == nil || curves[*k.Crv] == nil {
		return nil, errKeyType
	}
	curve := curves[*k.Crv]
	size := (curve.Params().BitSize + 7) / 8
	point := []byte{4}
	var secret []byte
	for _, text := range []*string{k.X, k.Y, k.D} {
		data, ok := decode(text)
		if !ok || len(data) > size {
			return nil, errKey
		}
		// Some libraries leave out the zeros at the start.
		if secret = append(make([]byte, size-len(data)), data...); text != k.D {
			point = append(point, secret...)
		}
	}
	key, err := ecdsa.ParseRawPrivateKey(curve, secret)
	if err != nil || k.N != nil || k.E != nil || k.P != nil || k.Q != nil || k.Dp != nil || k.Dq != nil || k.Qi != nil {
		return nil, errKey
	}
	if public, err := key.PublicKey.Bytes(); err != nil || !slices.Equal(public, point) {
		return nil, errKey
	}
	return key, nil
}

func (q *request) getKey() (*response, error) {
	e, err := q.find(false)
	if err != nil {
		return nil, err
	}
	return q.bundle(e), nil
}

// use does a cryptographic operation. The names of the operations are those in
// key_ops, which can forbid them.
func (q *request) use() (*response, error) {
	var body struct{ Alg, Value, Digest, IV, AAD, Tag *string }
	if err := q.read(&body); err != nil {
		return nil, err
	}
	if body.IV != nil || body.AAD != nil || body.Tag != nil || (body.Digest != nil) != (q.ID == "verify") || body.Alg == nil {
		return nil, bad("The operation %s needs alg and value, verify also digest. The members iv, aad and tag are for symmetric keys.", q.ID)
	}
	value, ok := decode(body.Value)
	digest, digested := []byte(nil), true
	if body.Digest != nil {
		digest, digested = decode(body.Digest)
	}
	if !ok || !digested {
		return nil, bad("A value is not base64url or is too long.")
	}
	e, err := q.find(false)
	if err != nil {
		return nil, err
	}
	if err := e.usable(q.ID, q.now); err != nil {
		return nil, err
	}
	material, err := q.material(e)
	if err != nil {
		return nil, err
	}
	return &response{status: 200, finish: func() (map[string]any, error) {
		stored, err := x509.ParsePKCS8PrivateKey(material)
		key, ok := stored.(crypto.Signer)
		if err != nil || !ok {
			return nil, errors.New("a stored key cannot be read")
		}
		var out []byte
		switch q.ID {
		case "sign":
			out, err = sign(key, *body.Alg, value)
		case "verify":
			valid, err := verify(key.Public(), *body.Alg, digest, value)
			return map[string]any{"value": valid}, err
		default:
			out, err = cipher(key, *body.Alg, value, q.ID == "encrypt" || q.ID == "wrapKey")
		}
		return map[string]any{"kid": q.describe(e, true)["kid"], "value": base64URL(out)}, err
	}}, nil
}

// signature is a signature algorithm: with a curve ECDSA, otherwise RSA with
// the padding PSS or PKCS #1 v1.5. RSNULL is the latter without a hash.
type signature struct {
	hash  crypto.Hash
	curve string
	pss   bool
}

var signatures = map[string]signature{
	"RS256": {hash: crypto.SHA256}, "RS384": {hash: crypto.SHA384}, "RS512": {hash: crypto.SHA512}, "RSNULL": {},
	"PS256": {hash: crypto.SHA256, pss: true}, "PS384": {hash: crypto.SHA384, pss: true}, "PS512": {hash: crypto.SHA512, pss: true},
	"ES256": {hash: crypto.SHA256, curve: "P-256"}, "ES384": {hash: crypto.SHA384, curve: "P-384"}, "ES512": {hash: crypto.SHA512, curve: "P-521"},
}

// signatureFor finds the algorithm and checks that it fits the key and the
// length of the digest.
func signatureFor(name, curve string, digest []byte) (signature, error) {
	s, known := signatures[name]
	if !known || s.curve != curve || s.hash != 0 && len(digest) != s.hash.Size() {
		return s, bad("The algorithm is unknown, or does not fit the key or the length of the digest.")
	}
	return s, nil
}

func sign(key crypto.Signer, name string, digest []byte) ([]byte, error) {
	s, err := signatureFor(name, specOf(key).curve, digest)
	if err != nil {
		return nil, err
	}
	var out []byte
	switch key := key.(type) {
	case *ecdsa.PrivateKey:
		a, b, failed := ecdsa.Sign(rand.Reader, key, digest)
		if err = failed; err == nil {
			size := (key.Curve.Params().BitSize + 7) / 8
			out = make([]byte, 2*size)
			a.FillBytes(out[:size])
			b.FillBytes(out[size:])
		}
	case *rsa.PrivateKey:
		if s.pss {
			out, err = rsa.SignPSS(rand.Reader, key, s.hash, digest, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		} else {
			out, err = rsa.SignPKCS1v15(nil, key, s.hash, digest)
		}
	}
	if err != nil {
		return nil, errUse
	}
	return out, nil
}

func verify(key crypto.PublicKey, name string, digest, signed []byte) (bool, error) {
	curve := ""
	if key, ok := key.(*ecdsa.PublicKey); ok {
		curve = key.Curve.Params().Name
	}
	s, err := signatureFor(name, curve, digest)
	if err != nil {
		return false, err
	}
	switch key := key.(type) {
	case *ecdsa.PublicKey:
		size := (key.Curve.Params().BitSize + 7) / 8
		return len(signed) == 2*size && ecdsa.Verify(key, digest, new(big.Int).SetBytes(signed[:size]), new(big.Int).SetBytes(signed[size:])), nil
	case *rsa.PublicKey:
		if s.pss {
			return rsa.VerifyPSS(key, s.hash, digest, signed, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) == nil, nil
		}
		return rsa.VerifyPKCS1v15(key, s.hash, digest, signed) == nil, nil
	}
	return false, errUse
}

// cipher encrypts or decrypts one block. Its error does not say why.
func cipher(key crypto.Signer, name string, value []byte, encrypt bool) ([]byte, error) {
	k, ok := key.(*rsa.PrivateKey)
	if !ok || !slices.Contains([]string{"RSA-OAEP-256", "RSA-OAEP", "RSA1_5"}, name) {
		return nil, bad("The algorithm is unknown or does not fit the key.")
	}
	hash := sha256.New()
	if name == "RSA-OAEP" {
		hash = sha1.New() // the algorithm is defined with it
	}
	var out []byte
	var err error
	switch {
	case name == "RSA1_5" && encrypt:
		out, err = rsa.EncryptPKCS1v15(rand.Reader, &k.PublicKey, value)
	case name == "RSA1_5":
		out, err = rsa.DecryptPKCS1v15(nil, k, value)
	case encrypt:
		out, err = rsa.EncryptOAEP(hash, rand.Reader, &k.PublicKey, value, nil)
	default:
		out, err = rsa.DecryptOAEP(hash, nil, k, value, nil)
	}
	if err != nil {
		return nil, errUse
	}
	return out, nil
}
