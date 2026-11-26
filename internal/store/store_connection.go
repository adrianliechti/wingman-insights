package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"log"
	"strings"

	"github.com/duckdb/duckdb-go/v2"
)

type duckDBConnector struct {
	*duckdb.Connector
}

func (c duckDBConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &duckDBConn{Conn: conn.(*duckdb.Conn)}, nil
}

// database/sql calls IsValid before returning a connection to the pool. Keep
// the original operation error so it is reported and writes are never replayed
// by database/sql as a side effect of discarding a connection.
type duckDBConn struct {
	*duckdb.Conn
	discard bool
}

func (c *duckDBConn) IsValid() bool {
	return !c.discard
}

func (c *duckDBConn) checkTransactionError(err error) {
	if err == nil {
		return
	}
	var dbErr *duckdb.Error
	if errors.As(err, &dbErr) && dbErr.Type == duckdb.ErrorTypeTransaction &&
		strings.Contains(dbErr.Msg, "Current transaction is aborted") {
		c.discard = true
	}
}

func (c *duckDBConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.QueryContext(ctx, query, args)
	c.checkTransactionError(err)
	return rows, err
}

func (c *duckDBConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.Conn.ExecContext(ctx, query, args)
	c.checkTransactionError(err)
	return result, err
}

func (c *duckDBConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *duckDBConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		c.discard = true
		return nil, err
	}
	return &duckDBTx{Tx: tx, conn: c}, nil
}

type duckDBTx struct {
	driver.Tx
	conn *duckDBConn
}

func (tx *duckDBTx) Commit() error {
	err := tx.Tx.Commit()
	if err != nil {
		tx.conn.discard = true
	}
	return err
}

func (tx *duckDBTx) Rollback() error {
	err := tx.Tx.Rollback()
	if err != nil {
		tx.conn.discard = true
		log.Printf("store: DuckDB rollback failed, discarding connection: %v", err)
	}
	return err
}
