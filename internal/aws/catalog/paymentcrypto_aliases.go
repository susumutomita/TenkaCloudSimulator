package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"time"
)

// pcAliasName is the official AliasName pattern.
var pcAliasName = regexp.MustCompile(`^alias/[a-zA-Z0-9/_-]+$`)

type pcAlias struct {
	seq    int64
	name   string
	keyARN sql.NullString
}

func pcLoadAlias(db querier, region, name string) (*pcAlias, error) {
	alias := pcAlias{name: name}
	err := db.QueryRow("SELECT seq, key_arn FROM aws_paymentcrypto_aliases WHERE region=? AND name=?", region, name).Scan(&alias.seq, &alias.keyARN)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &alias, err
}

// pcAliasDocument renders the official Alias structure. An alias whose key
// has been deleted is unassigned, as "About aliases" says: the association
// is checked against the key at the engine clock on every read.
func pcAliasDocument(db querier, alias *pcAlias, now time.Time) (map[string]any, error) {
	out := map[string]any{"AliasName": alias.name}
	if alias.keyARN.Valid {
		key, err := pcLoadKey(db, alias.keyARN.String, now)
		if err != nil {
			return nil, err
		}
		if key != nil {
			if state, _ := key.state(now); state != "DELETE_COMPLETE" {
				out["KeyArn"] = key.arn
			}
		}
	}
	return out, nil
}

// pcAliasKey checks the KeyArn of an alias request: it must name a key of
// this account and Region that has not been deleted.
func (q *request) pcAliasKey(db querier, arn string, now time.Time) error {
	key, err := q.pcResolve(db, q.pcParse(arn), now)
	if err != nil {
		return err
	}
	if key != nil {
		if state, _ := key.state(now); state != "DELETE_COMPLETE" {
			return nil
		}
	}
	return pcMissing(arn)
}

// pcAuthorizeAlias authorizes an alias operation on the alias ARN and, when
// the request names a key, on that key's ARN: the service authorization
// reference lists both resource types for CreateAlias, GetAlias and
// UpdateAlias, and the alias alone for DeleteAlias.
func (q *request) pcAuthorizeAlias(name string) error {
	if err := q.authorize(q.pcAliasARN(name)); err != nil {
		return err
	}
	if arn, sent := q.input["KeyArn"].(string); sent {
		return q.authorize(arn)
	}
	return nil
}

func pcCreateAlias(q *request) (map[string]any, error) {
	name := dataText(q.input["AliasName"])
	if err := q.pcAuthorizeAlias(name); err != nil {
		return nil, err
	}
	now := q.now()
	alias := &pcAlias{name: name}
	if arn, sent := q.input["KeyArn"].(string); sent {
		alias.keyARN = sql.NullString{String: arn, Valid: true}
	}
	var document map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		if alias.keyARN.Valid {
			if err := q.pcAliasKey(tx, alias.keyARN.String, now); err != nil {
				return err
			}
		}
		if existing, err := pcLoadAlias(tx, q.region, name); err != nil {
			return err
		} else if existing != nil {
			return pcConflict("The alias %s already exists.", name)
		}
		var total int
		if err := tx.QueryRow("SELECT count(*) FROM aws_paymentcrypto_aliases WHERE region=?", q.region).Scan(&total); err != nil {
			return err
		}
		if total >= pcAliasQuota {
			return pcQuota("The Region already holds %d aliases, the default quota \"Aliases\".", pcAliasQuota)
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_paymentcrypto_aliases(region, name, key_arn) VALUES(?,?,?)", q.region, name, alias.keyARN)); err != nil {
			return err
		}
		var err error
		document, err = pcAliasDocument(tx, alias, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.pcOutput(map[string]any{"Alias": document})
}

// pcStoredAlias reads the alias a request names, after its authorization. A
// write calls it inside its transaction.
func (q *request) pcStoredAlias(db querier) (*pcAlias, error) {
	name := dataText(q.input["AliasName"])
	alias, err := pcLoadAlias(db, q.region, name)
	if err != nil {
		return nil, err
	}
	if alias == nil {
		return nil, pcMissing(name)
	}
	return alias, nil
}

func pcGetAlias(q *request) (map[string]any, error) {
	if err := q.pcAuthorizeAlias(dataText(q.input["AliasName"])); err != nil {
		return nil, err
	}
	now := q.now()
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	alias, err := q.pcStoredAlias(tx)
	if err != nil {
		return nil, err
	}
	document, err := pcAliasDocument(tx, alias, now)
	if err != nil {
		return nil, err
	}
	return q.pcOutput(map[string]any{"Alias": document})
}

// pcUpdateAlias associates the alias with the key in KeyArn; without KeyArn
// it removes the association, as the member's documentation says. The alias
// is read only inside the writing transaction.
func pcUpdateAlias(q *request) (map[string]any, error) {
	if err := q.pcAuthorizeAlias(dataText(q.input["AliasName"])); err != nil {
		return nil, err
	}
	now := q.now()
	var document map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		alias, err := q.pcStoredAlias(tx)
		if err != nil {
			return err
		}
		alias.keyARN = sql.NullString{}
		if arn, sent := q.input["KeyArn"].(string); sent {
			alias.keyARN = sql.NullString{String: arn, Valid: true}
			if err := q.pcAliasKey(tx, arn, now); err != nil {
				return err
			}
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_paymentcrypto_aliases SET key_arn=? WHERE seq=?", alias.keyARN, alias.seq)); err != nil {
			return err
		}
		document, err = pcAliasDocument(tx, alias, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.pcOutput(map[string]any{"Alias": document})
}

func pcDeleteAlias(q *request) (map[string]any, error) {
	if err := q.pcAuthorizeAlias(dataText(q.input["AliasName"])); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		alias, err := q.pcStoredAlias(tx)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_paymentcrypto_aliases WHERE seq=?", alias.seq))
	})
	return map[string]any{}, err
}

func pcListAliases(q *request) (map[string]any, error) {
	wanted, filtered := q.input["KeyArn"].(string)
	limit, after, err := q.pcPage(wanted)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if filtered {
		if err := q.pcAliasKey(tx, wanted, now); err != nil {
			return nil, err
		}
	}
	rows, err := tx.Query("SELECT seq, name, key_arn FROM aws_paymentcrypto_aliases WHERE region=? AND seq>? ORDER BY seq", q.region, after)
	if err != nil {
		return nil, err
	}
	var all []*pcAlias
	for rows.Next() {
		var alias pcAlias
		if err := rows.Scan(&alias.seq, &alias.name, &alias.keyARN); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, &alias)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	aliases := []any{}
	for _, alias := range all {
		document, err := pcAliasDocument(tx, alias, now)
		if err != nil {
			return nil, err
		}
		if filtered && document["KeyArn"] != wanted {
			continue
		}
		if len(aliases) == limit {
			out["NextToken"] = pageToken(q.op.Name, q.region, wanted, after)
			break
		}
		after = alias.seq
		aliases = append(aliases, document)
	}
	out["Aliases"] = aliases
	return q.pcOutput(out)
}
