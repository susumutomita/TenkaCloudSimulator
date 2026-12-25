package binaryauthorization

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	_ "crypto/sha512" // SHA-384 and SHA-512 of the algorithms
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// algorithm is a SignatureAlgorithm by its first name.
type algorithm string

// scheme is what an algorithm verifies. curve or bits is the size of its key.
type scheme struct {
	name        algorithm
	bits, curve int
	pss         bool
	hash        crypto.Hash
}

// schemes are in the order of the numbers of the enum, from 1. ML_DSA_65 is
// missing: the standard library of Go has no ML-DSA yet.
var schemes = []scheme{
	{"RSA_PSS_2048_SHA256", 2048, 0, true, crypto.SHA256}, {"RSA_PSS_3072_SHA256", 3072, 0, true, crypto.SHA256},
	{"RSA_PSS_4096_SHA256", 4096, 0, true, crypto.SHA256}, {"RSA_PSS_4096_SHA512", 4096, 0, true, crypto.SHA512},
	{"RSA_SIGN_PKCS1_2048_SHA256", 2048, 0, false, crypto.SHA256}, {"RSA_SIGN_PKCS1_3072_SHA256", 3072, 0, false, crypto.SHA256},
	{"RSA_SIGN_PKCS1_4096_SHA256", 4096, 0, false, crypto.SHA256}, {"RSA_SIGN_PKCS1_4096_SHA512", 4096, 0, false, crypto.SHA512},
	{"ECDSA_P256_SHA256", 0, 256, false, crypto.SHA256}, {"ECDSA_P384_SHA384", 0, 384, false, crypto.SHA384}, {"ECDSA_P521_SHA512", 0, 521, false, crypto.SHA512},
}

// second replaces the beginning of the second names that some numbers have.
var second = strings.NewReplacer("EC_SIGN_", "ECDSA_", "RSA_SIGN_PSS_", "RSA_PSS_")

func (a *algorithm) UnmarshalJSON(raw []byte) error {
	if len(raw) > 64 {
		return jsonwire.Refusal("A signatureAlgorithm is not one of the API.")
	}
	names := []string{"SIGNATURE_ALGORITHM_UNSPECIFIED"}
	for _, s := range schemes {
		names = append(names, string(s.name))
	}
	// A guide of Google writes them in lower case.
	name, err := rest.Enum(json.RawMessage(second.Replace(strings.ToUpper(string(raw)))), "A signatureAlgorithm", names)
	*a = algorithm(name)
	return err
}

type publicKey struct {
	PEM       string    `json:"publicKeyPem,omitempty"`
	Algorithm algorithm `json:"signatureAlgorithm,omitempty"`
	KeyID     string    `json:"keyId,omitempty"`
}

// verifier is a public key with the way to use it.
type verifier struct {
	scheme
	key crypto.PublicKey
}

// parse checks a key that a request or the table has, and returns its default
// ID too: the digest of its DER form as an RFC 6920 URI.
func (k *publicKey) parse(where string) (v verifier, id string, err error) {
	if k == nil || len(k.PEM) > maxKeyText {
		return v, "", rest.Invalid("%s requires a publicKeyPem of at most %d bytes.", where, maxKeyText)
	}
	block, after := pem.Decode([]byte(k.PEM))
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(after)) > 0 {
		return v, "", rest.Invalid("%s.publicKeyPem must be one public key in PEM with the label PUBLIC KEY.", where)
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return v, "", rest.Invalid("%s.publicKeyPem does not hold a public key that can be read.", where)
	}
	i := slices.IndexFunc(schemes, func(s scheme) bool { return s.name == k.Algorithm })
	if i < 0 {
		return v, "", rest.Invalid("%s requires a signatureAlgorithm.", where)
	}
	v = verifier{schemes[i], key}
	fits := false
	switch key := key.(type) {
	case *rsa.PublicKey:
		fits = key.N.BitLen() == v.bits
	case *ecdsa.PublicKey:
		fits = key.Curve.Params().BitSize == v.curve
	}
	if !fits {
		return v, "", rest.Invalid("%s.publicKeyPem holds a key that is not one of %s.", where, k.Algorithm)
	}
	sum := sha256.Sum256(block.Bytes)
	return v, "ni:///sha-256;" + base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

func (v verifier) verify(message, signature []byte) bool {
	h := v.hash.New()
	h.Write(message)
	digest := h.Sum(nil)
	switch key := v.key.(type) {
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(key, digest, signature)
	case *rsa.PublicKey:
		if v.pss {
			return rsa.VerifyPSS(key, v.hash, digest, signature, nil) == nil // with a salt of any length
		}
		return rsa.VerifyPKCS1v15(key, v.hash, digest, signature) == nil
	}
	return false
}

var printable = regexp.MustCompile(`^[!-~]+$`)

// checkKeyID accepts a URI, also one without a scheme that begins with the host,
// as the names of the keys of Cloud KMS do.
func checkKeyID(where, id string) error {
	if len(id) <= 512 && printable.MatchString(id) {
		if u, err := url.Parse(id); err == nil && (u.Scheme != "" || strings.HasPrefix(id, "//")) {
			return nil
		}
	}
	return rest.Invalid("%s must be a URI of at most 512 characters.", where)
}

// keyring has the keys that may have made a signature, by the ID in it.
type keyring map[string][]verifier

type signature struct {
	Signature   rest.Bytes `json:"signature,omitempty"`
	PublicKeyID string     `json:"publicKeyId,omitempty"`
}

type attestation struct {
	Payload    rest.Bytes  `json:"serializedPayload,omitempty"`
	Signatures []signature `json:"signatures,omitempty"`
}

func (a *attestation) check(where string) error {
	if a == nil || len(a.Payload) == 0 || len(a.Payload) > maxPayload {
		return rest.Invalid("%s requires a serializedPayload of at most %d bytes.", where, maxPayload)
	}
	if len(a.Signatures) == 0 || len(a.Signatures) > maxSignatures {
		return rest.Invalid("%s requires 1 to %d signatures.", where, maxSignatures)
	}
	for i, s := range a.Signatures {
		if len(s.Signature) == 0 || len(s.Signature) > maxSignature {
			return rest.Invalid("%s.signatures[%d] requires a signature of at most %d bytes.", where, i, maxSignature)
		}
		if err := checkKeyID(fmt.Sprintf("%s.signatures[%d].publicKeyId", where, i), s.PublicKeyID); err != nil {
			return err
		}
	}
	return nil
}

// imageDigest is the end of the name of one image, whatever its tag.
var imageDigest = regexp.MustCompile(`@(sha256:[0-9a-f]{64})$`)

func digestOf(uri string) string {
	if found := imageDigest.FindStringSubmatch(uri); found != nil {
		return found[1]
	}
	return ""
}

// payloadType is in the payloads of the guides, in more than one letter case.
const payloadType = "Google cloud binauthz container signature"

// preAuthenticated is what a DSSE signature covers instead of the payload
// alone, with the default type of gcloud, which has an option for this form.
func preAuthenticated(payload []byte) []byte {
	const kind = "application/vnd.dev.cosign.simplesigning.v1+json"
	return fmt.Appendf(nil, "DSSEv1 %d %s %d %s", len(kind), kind, len(payload), payload)
}

// work counts what a request costs.
type work struct {
	context.Context
	verified, bytes int
}

func (w *work) spend(verified, bytes int) error {
	w.verified, w.bytes = w.verified+verified, w.bytes+bytes
	switch err := w.Err(); {
	case errors.Is(err, context.DeadlineExceeded):
		return &rest.Error{Code: 504, Status: "DEADLINE_EXCEEDED", Message: fmt.Sprintf("The evaluation takes longer than %s.", maxEvaluation)}
	case err != nil:
		return err
	case w.verified > maxVerified || w.bytes > maxBytes:
		return rest.Exhausted("One request verifies at most %d signatures and looks at or makes at most %d bytes of attestations, keys and results.", maxVerified, maxBytes)
	}
	return nil
}

// refuses says why a does not show that the owner of a key of the ring signed
// the image with this digest. An empty reason means that it does. As documented,
// only the digest of the image counts, not its place.
func (w *work) refuses(a *attestation, digest string, ring keyring) (string, error) {
	var payload struct {
		Critical struct {
			Image struct {
				Digest string `json:"docker-manifest-digest"`
			} `json:"image"`
			Type string `json:"type"`
		} `json:"critical"`
	}
	if err := w.spend(0, len(a.Payload)); err != nil {
		return "", err
	}
	switch err := json.Unmarshal(a.Payload, &payload); {
	case err != nil || !strings.EqualFold(payload.Critical.Type, payloadType):
		return "The payload is not a container signature in the format of Binary Authorization.", nil
	case digest == "":
		return "The image has no sha256 digest.", nil
	case payload.Critical.Image.Digest != digest:
		return "The payload is about an image with another digest.", nil
	}
	reason := "No signature has the ID of one of the public keys."
	for _, s := range a.Signatures {
		for _, key := range ring[s.PublicKeyID] {
			for _, message := range [][]byte{a.Payload, preAuthenticated(a.Payload)} {
				if err := w.spend(1, 0); err != nil {
					return "", err
				}
				if key.verify(message, s.Signature) {
					return "", nil
				}
			}
			reason = "A signature is not one of its public key over this payload."
		}
	}
	return reason, nil
}
