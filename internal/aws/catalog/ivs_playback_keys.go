package catalog

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5" // Only the 16-byte fingerprint form of the documentation, not a security control.
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
)

// ivsRealtimeTypes are the ARN resource types that the service authorization
// reference and the ivs-realtime model give to real-time streaming.
var ivsRealtimeTypes = []string{"composition", "encoder-configuration", "ingest-configuration", "public-key", "stage", "storage-configuration"}

// ivsForeignTag reports whether a tag request on arn belongs to the other of
// the ivs and ivs-realtime models. They share the signing name and the tag
// routes, so the resource type of the ARN decides which of them answers; ivs
// answers for a type that neither has.
func ivsForeignTag(model, arn string) bool {
	if arn == "" || model != "ivs" && model != "ivs-realtime" {
		return false
	}
	kind := ""
	if parts := strings.SplitN(arn, ":", 6); len(parts) == 6 {
		kind, _, _ = strings.Cut(parts[5], "/")
	}
	return slices.Contains(ivsRealtimeTypes, kind) != (model == "ivs-realtime")
}

// relaxIVSResourceARN corrects the resourceArn pattern of the tag operations.
// The three official models write the resource type as [a-z-], one character,
// which refuses every IVS ARN. The AWS CLI examples of these operations tag a
// channel and a room, and the reference names the taggable resources.
func relaxIVSResourceARN(model *Model) {
	if shape := model.Shapes["ResourceArn"]; shape != nil {
		shape.Pattern = strings.Replace(shape.Pattern, ":[a-z-]/", ":[a-z-]+/", 1)
	}
}

// ivsPublicKey reads the public half of a playback key pair: one PEM block
// with an EC key on P-384, the curve of the documented openssl commands and of
// the ES384 signature that viewer tokens must have.
func ivsPublicKey(material string) (*pem.Block, error) {
	// Decode skips what it cannot read before the first good block, a cut off
	// private key included, so the material may begin only once.
	block, rest := pem.Decode([]byte(material))
	if block == nil || strings.TrimSpace(string(rest)) != "" || strings.Count(material, "-----BEGIN") != 1 || !strings.HasPrefix(strings.TrimSpace(material), "-----BEGIN ") {
		return nil, ivsInvalid("publicKeyMaterial must be one public key in PEM format.")
	}
	if block.Type != "PUBLIC KEY" || len(block.Headers) != 0 {
		return nil, ivsInvalid("publicKeyMaterial must hold a PUBLIC KEY block; never send the private key.")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, ivsInvalid("publicKeyMaterial does not hold a readable public key.")
	}
	if ec, ok := key.(*ecdsa.PublicKey); !ok || ec.Curve != elliptic.P384() {
		return nil, ivsInvalid("publicKeyMaterial must be an ECDSA key on the P-384 curve (secp384r1).")
	}
	return block, nil
}

// ivsPlaybackKey is the Check of ImportPlaybackKeyPair.
func ivsPlaybackKey(input map[string]any) error {
	material, _ := input["publicKeyMaterial"].(string)
	if _, err := ivsPublicKey(material); err != nil {
		return err
	}
	return ivsReservedTags(input)
}

// ivsFingerprint replaces the checked key material, which no operation returns
// and nothing here verifies tokens with, by its fingerprint: 16 bytes in the
// documented form. AWS does not publish how it is computed; the simulator uses
// the MD5 digest of the DER public key, as Amazon EC2 documents for key pairs.
func ivsFingerprint(document map[string]any) {
	material, _ := document["fingerprint"].(string)
	delete(document, "fingerprint")
	block, err := ivsPublicKey(material)
	if err != nil {
		return
	}
	sum := md5.Sum(block.Bytes)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02x", b)
	}
	document["fingerprint"] = strings.Join(parts, ":")
}
