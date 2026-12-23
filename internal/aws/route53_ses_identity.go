package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// r53acmToken is the first label of the CNAME records that AWS Certificate
// Manager validates a domain with, in the record name and in its target.
var r53acmToken = regexp.MustCompile(`^_[0-9a-fA-F]{32}\.`)

// r53acmName canonicalizes a name that starts with r53acmToken.
func r53acmName(raw string) (string, error) {
	const token = 34
	domain, err := r53name(raw[token:])
	if err != nil {
		return "", err
	}
	if token+len(domain) > 254 {
		return "", r53invalid("Name must be a bounded ASCII DNS name.")
	}
	return strings.ToLower(raw[:token]) + domain, nil
}

// Route 53 permits these verification records as CNAME owners, not as zone
// names or owners of arbitrary record types.
func r53recordName(raw, kind string) (string, error) {
	if !strings.Contains(raw, "_") || (kind != "" && kind != "CNAME") {
		return r53name(raw)
	}
	if r53acmToken.MatchString(raw) {
		return r53acmName(raw)
	}
	for i := range len(raw) {
		if raw[i] >= 128 {
			return "", r53invalid("Only ASCII DNS names are supported.")
		}
	}
	name := strings.TrimSuffix(strings.ToLower(raw), ".")
	selector, domain, ok := strings.Cut(name, "._domainkey.")
	if !ok || len(name) > 253 || len(selector) != 32 || !strings.HasSuffix(domain, ".test") {
		return "", r53invalid("Unsupported DNS record owner.")
	}
	for _, c := range selector {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return "", r53invalid("Invalid local DKIM selector.")
		}
	}
	if _, err := r53name(domain); err != nil {
		return "", err
	}
	return name + ".", nil
}

// LocalSESDomainDNS inspects native records inside the caller's transaction.
// Route 53 allows duplicate public zone names; none can establish authority
// for this local protocol while a same-name alternative exists.
func LocalSESDomainDNS(ctx context.Context, tx *sql.Tx, domain string, selectors []string) (string, bool, error) {
	id, count, err := r53zoneNamed(ctx, tx, domain+".")
	if err != nil {
		return "", false, err
	}
	if count != 1 {
		return "", false, nil
	}
	if len(selectors) == 0 {
		return id, false, nil
	}
	if len(selectors) != 3 {
		return "", false, errors.New("invalid saved SES domain verification set")
	}
	for _, selector := range selectors {
		name := selector + "._domainkey." + domain + "."
		if _, err := r53recordName(name, "CNAME"); err != nil {
			return "", false, err
		}
		target, err := r53cname(ctx, tx, id, name)
		if err != nil {
			return "", false, err
		}
		if target != selector+".dkim.amazonses.com." {
			return id, false, nil
		}
	}
	return id, true, nil
}

// LocalPublicCNAME returns the target of the CNAME record that the public
// hosted zones hold for name, read inside the caller's transaction, or "" when
// they hold none. Every local zone is public. The zone with the longest
// matching name answers, because no zone here can delegate to another; when
// two zones have that name, neither is authoritative.
func LocalPublicCNAME(ctx context.Context, tx *sql.Tx, name string) (string, error) {
	// A CNAME cannot be at the apex of its zone, so the search starts one label up.
	for _, zone, _ := strings.Cut(name, "."); zone != ""; _, zone, _ = strings.Cut(zone, ".") {
		id, count, err := r53zoneNamed(ctx, tx, zone)
		if err != nil || count > 1 {
			return "", err
		}
		if count == 1 {
			return r53cname(ctx, tx, id, name)
		}
	}
	return "", nil
}

// r53zoneNamed counts the zones of a name and returns the first one.
func r53zoneNamed(ctx context.Context, tx *sql.Tx, name string) (id string, count int, err error) {
	err = tx.QueryRowContext(ctx, "SELECT count(*),COALESCE(min(id),'') FROM aws_route53_zones WHERE name=?", name).Scan(&count, &id)
	return id, count, err
}

// r53cname returns the target of the CNAME record a zone holds for name, or "".
func r53cname(ctx context.Context, tx *sql.Tx, zone, name string) (string, error) {
	var doc string
	err := tx.QueryRowContext(ctx, "SELECT document FROM aws_route53_records WHERE zone=? AND name=? AND type='CNAME'", zone, name).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var rr Route53Record
	if err = json.Unmarshal([]byte(doc), &rr); err != nil {
		return "", err
	}
	if rr.Name != name || rr.Type != "CNAME" || rr.TTL == nil || *rr.TTL < 0 || *rr.TTL > 2147483647 || len(rr.Values) != 1 {
		return "", errors.New("invalid saved local DNS verification record")
	}
	return rr.Values[0], nil
}
