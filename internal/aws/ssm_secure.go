package aws

import (
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"unicode/utf8"
)

// Non-exportable service-owned default key only. Bind the exact storage
// name as well as its ARN: x and /x have distinct identities in this store.
func parameterAAD(region, name string, version int64) []byte {
	return []byte(fmt.Sprintf("TCSIM-SSM-1\x00arn:aws:ssm:%s:000000000000:parameter/%s\x00%s\x00%d", region, trimParameterSlash(name), name, version))
}

func sealParameter(aead cipher.AEAD, region, name string, version int64, value string) (string, error) {
	if aead == nil || !kmsRegion(region) || !validParameterName(name) || version < 1 || len(value) < 1 || len(value) > 4096 || !utf8.ValidString(value) {
		return "", ssmFailure{"ValidationException", "SecureString requires an enabled local key and a valid Standard parameter."}
	}
	blob := aead.Seal(nil, nil, []byte(value), parameterAAD(region, name, version))
	return base64.StdEncoding.EncodeToString(blob), nil
}

var errParameterKey = errors.New("secure parameter state requires its original private SSM key")

func (s *ParameterStore) reveal(region string, p *Parameter) error {
	if p.Type != "SecureString" {
		return nil
	}
	if s.secure == nil || len(p.Value) > base64.StdEncoding.EncodedLen(4096+s.secure.Overhead()) {
		return errParameterKey
	}
	blob, err := base64.StdEncoding.Strict().DecodeString(p.Value)
	if err != nil || len(blob) <= s.secure.Overhead() {
		return errParameterKey
	}
	cleartext, err := s.secure.Open(nil, nil, blob, parameterAAD(region, p.Name, p.Version))
	if err != nil {
		return errParameterKey
	}
	p.Value = string(cleartext)
	return nil
}

// Refuse to mix keys after a restart. A missing or replaced key cannot
// silently turn an existing parameter database into an empty environment.
func (s *ParameterStore) checkParameterKey() error {
	rows, err := s.db.Query("SELECT region,name,version,value FROM aws_ssm_parameters WHERE type='SecureString'")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var region string
		p := Parameter{Type: "SecureString"}
		if err := rows.Scan(&region, &p.Name, &p.Version, &p.Value); err != nil {
			return err
		}
		if err := s.reveal(region, &p); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *ParameterStore) Types() []string {
	types := []string{"String", "StringList"}
	if s.secure != nil {
		types = append(types, "SecureString")
	}
	return types
}
