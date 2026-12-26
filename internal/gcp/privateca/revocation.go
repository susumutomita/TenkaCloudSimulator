package privateca

import (
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

type revocationReason string

// reasonCodes are those of RFC 5280.
var reasonCodes = map[revocationReason]int{"KEY_COMPROMISE": 1, "CERTIFICATE_AUTHORITY_COMPROMISE": 2, "AFFILIATION_CHANGED": 3, "SUPERSEDED": 4,
	"CESSATION_OF_OPERATION": 5, "CERTIFICATE_HOLD": 6, "PRIVILEGE_WITHDRAWN": 9, "ATTRIBUTE_AUTHORITY_COMPROMISE": 10}

func (r *revocationReason) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "reason", []string{unspecified, "KEY_COMPROMISE", "CERTIFICATE_AUTHORITY_COMPROMISE", "AFFILIATION_CHANGED", "SUPERSEDED", "CESSATION_OF_OPERATION", "CERTIFICATE_HOLD", "PRIVILEGE_WITHDRAWN", "ATTRIBUTE_AUTHORITY_COMPROMISE"})
	*r = revocationReason(name)
	return err
}

const unspecified = "REVOCATION_REASON_UNSPECIFIED"

func reasonName(code int) revocationReason {
	for name, known := range reasonCodes {
		if known == code {
			return name
		}
	}
	return unspecified
}

func (e *Engine) revokeCertificate(q *rest.Request) (any, error) {
	in := struct {
		Reason revocationReason `json:"reason"`
	}{unspecified}
	if err := q.Decode("RevokeCertificateRequest", unsupported, &in); err != nil {
		return nil, err
	}
	var reply any
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		c, err := e.certificate(tx, q.IDs)
		if err != nil {
			return err
		}
		if c.revoked.Valid {
			return rest.FailedPrecondition("The certificate %s is already revoked.", c.id)
		}
		c.revoked, c.reason, c.updated = sql.NullInt64{Int64: q.Now.UnixMicro(), Valid: true}, sql.NullString{String: string(in.Reason), Valid: true}, q.Now.UnixMicro()
		if _, err := tx.Exec("UPDATE gcp_ca_certificates SET revoked=?, reason=?, updated=? WHERE seq=?", c.revoked, c.reason, c.updated, c.seq); err != nil {
			return err
		}
		reply = e.certificateReply(q.IDs, c)
		a, err := e.authority(tx, []string{q.IDs[0], q.IDs[1], c.authority})
		if err != nil || !a.publishes {
			return err
		}
		return e.issueList(tx, &a, q.Now)
	})
	return reply, err
}

// issueList signs the next revocation list of an authority.
func (e *Engine) issueList(tx *sql.Tx, a *authority, now time.Time) error {
	rows, err := tx.Query("SELECT serial, revoked, reason FROM gcp_ca_certificates WHERE authority=? AND revoked IS NOT NULL AND expires>? ORDER BY revoked, seq", a.seq, now.UnixMicro())
	if err != nil {
		return err
	}
	defer rows.Close()
	entries := []x509.RevocationListEntry{}
	for rows.Next() {
		var number, reason string
		var at int64
		if err := rows.Scan(&number, &at, &reason); err != nil {
			return err
		}
		serial, ok := new(big.Int).SetString(number, 16)
		if !ok {
			return errors.New("a stored serial number is not a number")
		}
		entries = append(entries, x509.RevocationListEntry{SerialNumber: serial, RevocationTime: time.UnixMicro(at).UTC(), ReasonCode: reasonCodes[revocationReason(reason)]})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	signer, err := a.signer(tx)
	if err != nil {
		return err
	}
	a.lastCRL++
	start := now.UTC().Truncate(time.Second)
	list, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{Number: big.NewInt(int64(a.lastCRL)), ThisUpdate: start, NextUpdate: start.Add(crlLifetime),
		RevokedCertificateEntries: entries, SignatureAlgorithm: signAlgorithms[a.spec.KeySpec.Algorithm].signature}, a.chain[0], signer)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("INSERT INTO gcp_ca_crls(authority, number, list, created) VALUES(?,?,?,?)", a.seq, a.lastCRL, list, now.UnixMicro()); err != nil {
		return err
	}
	// An authority whose current list goes here gets a new one when it is read.
	if _, err := tx.Exec("DELETE FROM gcp_ca_crls WHERE authority=? AND number<=? OR seq<=(SELECT max(seq) FROM gcp_ca_crls)-?", a.seq, a.lastCRL-keptCRLs, keptLists); err != nil {
		return err
	}
	return a.save(tx)
}

// revocationList is a stored list.
type revocationList struct {
	number  int
	created int64
	raw     []byte
}

// id is the number with a fixed length, so that the IDs sort as the numbers do.
// The API names no form for either.
func (l revocationList) id() string { return fmt.Sprintf("%08x", l.number) }

// readLists returns the lists of the authority in the path, the oldest first, and
// how to show one. It makes the one that is due since the last request.
func (e *Engine) readLists(q *rest.Request) (found []revocationList, show func(revocationList) (any, error), err error) {
	var a authority
	var names map[string]string
	err = e.transact(q.Context, func(tx *sql.Tx) (err error) {
		if a, err = e.authority(tx, q.IDs[:3]); err != nil || a.state == deleted {
			return err
		}
		if a.publishes && slices.Contains([]string{enabled, disabled, staged}, a.state) {
			var last sql.NullInt64
			if err := tx.QueryRow("SELECT max(created) FROM gcp_ca_crls WHERE authority=?", a.seq).Scan(&last); err != nil {
				return err
			}
			if last.Int64 <= q.Now.Add(-crlInterval).UnixMicro() {
				if err := e.issueList(tx, &a, q.Now); err != nil {
					return err
				}
			}
		}
		if names, err = e.serials(tx, a); err != nil {
			return err
		}
		rows, err := tx.Query("SELECT number, list, created FROM gcp_ca_crls WHERE authority=? ORDER BY number", a.seq)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l revocationList
			if err := rows.Scan(&l.number, &l.raw, &l.created); err != nil {
				return err
			}
			found = append(found, l)
		}
		return rows.Err()
	})
	return found, func(l revocationList) (any, error) {
		list, err := x509.ParseRevocationList(l.raw)
		if err != nil {
			return nil, err
		}
		state, revoked := "SUPERSEDED", []any{}
		if l.number == a.lastCRL {
			state = "ACTIVE"
		}
		for _, entry := range list.RevokedCertificateEntries {
			serial := hex.EncodeToString(entry.SerialNumber.Bytes())
			item := map[string]any{"hexSerialNumber": serial, "revocationReason": reasonName(entry.ReasonCode)}
			// An expired certificate may be gone, but not from the older lists.
			if name := names[serial]; name != "" {
				item["certificate"] = e.certificateName(a.location, a.poolID, name)
			}
			revoked = append(revoked, item)
		}
		return map[string]any{"name": e.authorityName(a.location, a.poolID, a.id) + "/certificateRevocationLists/" + l.id(),
			"sequenceNumber": strconv.Itoa(l.number), "revisionId": l.id(), "state": state, "createTime": at(l.created), "updateTime": at(l.created),
			"revokedCertificates": revoked, "pemCrl": string(pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: l.raw}))}, nil
	}, err
}

func (e *Engine) getCRL(q *rest.Request) (any, error) {
	all, show, err := e.readLists(q)
	if err != nil {
		return nil, err
	}
	for _, list := range all {
		if list.id() == q.IDs[3] {
			return show(list)
		}
	}
	return nil, rest.NotFound("Resource '%s/certificateRevocationLists/%s' was not found.", e.authorityName(q.IDs[0], q.IDs[1], q.IDs[2]), q.IDs[3])
}

func (e *Engine) listCRLs(q *rest.Request) (any, error) {
	all, show, err := e.readLists(q)
	if err != nil {
		return nil, err
	}
	return listOf(q, "certificateRevocationLists", all, revocationList.id, show)
}

// serials are the IDs of the certificates of an authority by serial number.
func (e *Engine) serials(tx *sql.Tx, a authority) (map[string]string, error) {
	rows, err := tx.Query("SELECT serial, id FROM gcp_ca_certificates WHERE authority=? AND revoked IS NOT NULL", a.seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var number, id string
		if err := rows.Scan(&number, &id); err != nil {
			return nil, err
		}
		names[number] = id
	}
	return names, rows.Err()
}
