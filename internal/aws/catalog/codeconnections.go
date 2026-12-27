package catalog

import (
	"database/sql"
	"errors"
	"strings"
)

// addCodeStar serves AWS CodeConnections under its earlier name as well. Both
// endpoints work on the same connections. What is created through the earlier
// one has the earlier name in its ARN, and its requests need permissions for
// the earlier action names.
func (e *Engine) addCodeStar(b *binding) error {
	spec := *b.spec
	spec.IAMPrefix = codeStarPrefix
	spec.Resources = make([]*Resource, len(b.spec.Resources))
	for i, resource := range b.spec.Resources {
		earlier := *resource
		earlier.ARN = strings.Replace(earlier.ARN, ":codeconnections:", ":"+codeStarPrefix+":", 1)
		spec.Resources[i] = &earlier
	}
	legacy := *b
	legacy.spec = &spec
	for _, prefix := range []string{"com.amazonaws.codestar.connections.CodeStar_connections_20191201", "CodeStar_connections_20191201"} {
		if err := e.addTarget(&legacy, prefix); err != nil {
			return err
		}
	}
	return nil
}

// connectionHandshake completes the handshake of a new connection that the
// operator allowed at the start.
func connectionHandshake(q *request, _ *sql.Tx, r *row) error {
	if q.e.cfg.Repositories != nil && q.e.cfg.Repositories.Connected(r.Name, dataText(r.Document["ProviderType"])) {
		r.Document["ConnectionStatus"] = "AVAILABLE"
	}
	return nil
}

// completeHandshakes does the same for the connections of an earlier start.
func (e *Engine) completeHandshakes() error {
	if e.cfg.Repositories == nil {
		return nil
	}
	connections, err := listKind(e.store.db, "codeconnections", "connection")
	if err != nil {
		return err
	}
	for _, connection := range connections {
		if connection.Document["ConnectionStatus"] != "PENDING" || !e.cfg.Repositories.Connected(connection.Name, dataText(connection.Document["ProviderType"])) {
			continue
		}
		connection.Document["ConnectionStatus"] = "AVAILABLE"
		tx, err := e.store.db.Begin()
		if err != nil {
			return err
		}
		if err := errors.Join(updateRow(tx, connection), tx.Commit()); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return nil
}
