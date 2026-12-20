package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"

	"github.com/kaixin1995/AITool/go/internal/secretcodec"
)

var (
	baseDriverOnce sync.Once
	baseDriver     driver.Driver
	baseDriverErr  error
)

func getBaseSQLiteDriver() (driver.Driver, error) {
	baseDriverOnce.Do(func() {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			baseDriverErr = err
			return
		}
		baseDriver = db.Driver()
		_ = db.Close()
	})
	return baseDriver, baseDriverErr
}

type unsealingConnector struct {
	dsn        string
	base       driver.Driver
	inner      driver.Connector
	codec      secretcodec.SecretCodec
	secretPfx  string
	secretByte []byte
}

func newUnsealingConnector(dsn string, codec secretcodec.SecretCodec) (*unsealingConnector, error) {
	drv, err := getBaseSQLiteDriver()
	if err != nil {
		return nil, err
	}
	var inner driver.Connector
	if dc, ok := drv.(driver.DriverContext); ok {
		inner, err = dc.OpenConnector(dsn)
		if err != nil {
			return nil, err
		}
	}
	return &unsealingConnector{
		dsn:        dsn,
		base:       drv,
		inner:      inner,
		codec:      codec,
		secretPfx:  secretcodec.DBSecretPrefix,
		secretByte: []byte(secretcodec.DBSecretPrefix),
	}, nil
}

func (c *unsealingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	var raw driver.Conn
	var err error
	if c.inner != nil {
		raw, err = c.inner.Connect(ctx)
	} else {
		raw, err = c.base.Open(c.dsn)
	}
	if err != nil {
		return nil, err
	}
	return &unsealingConn{inner: raw, parent: c}, nil
}

func (c *unsealingConnector) Driver() driver.Driver {
	return c.base
}

type unsealingConn struct {
	inner  driver.Conn
	parent *unsealingConnector
}

func (c *unsealingConn) Prepare(query string) (driver.Stmt, error) {
	st, err := c.inner.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &unsealingStmt{inner: st, parent: c.parent}, nil
}

func (c *unsealingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if pc, ok := c.inner.(driver.ConnPrepareContext); ok {
		st, err := pc.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		return &unsealingStmt{inner: st, parent: c.parent, rawRead: secretcodec.IsRawRead(ctx)}, nil
	}
	return c.Prepare(query)
}

func (c *unsealingConn) Close() error { return c.inner.Close() }

func (c *unsealingConn) Begin() (driver.Tx, error) {
	return c.inner.Begin() //nolint:staticcheck
}

func (c *unsealingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.inner.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.inner.Begin() //nolint:staticcheck
}

func (c *unsealingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := c.inner.(driver.ExecerContext); ok {
		return ec.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *unsealingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := qc.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if secretcodec.IsRawRead(ctx) {
		return rows, nil
	}
	return &unsealingRows{inner: rows, parent: c.parent}, nil
}

func (c *unsealingConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *unsealingConn) ResetSession(ctx context.Context) error {
	if rs, ok := c.inner.(driver.SessionResetter); ok {
		return rs.ResetSession(ctx)
	}
	return nil
}

func (c *unsealingConn) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type unsealingStmt struct {
	inner   driver.Stmt
	parent  *unsealingConnector
	rawRead bool
}

func (s *unsealingStmt) Close() error  { return s.inner.Close() }
func (s *unsealingStmt) NumInput() int { return s.inner.NumInput() }

func (s *unsealingStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.inner.Exec(args) //nolint:staticcheck
}

func (s *unsealingStmt) Query(args []driver.Value) (driver.Rows, error) {
	rows, err := s.inner.Query(args) //nolint:staticcheck
	if err != nil {
		return nil, err
	}
	if s.rawRead {
		return rows, nil
	}
	return &unsealingRows{inner: rows, parent: s.parent}, nil
}

func (s *unsealingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if ec, ok := s.inner.(driver.StmtExecContext); ok {
		return ec.ExecContext(ctx, args)
	}
	dvals := namedToDriverValues(args)
	return s.inner.Exec(dvals) //nolint:staticcheck
}

func (s *unsealingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	var rows driver.Rows
	var err error
	if qc, ok := s.inner.(driver.StmtQueryContext); ok {
		rows, err = qc.QueryContext(ctx, args)
	} else {
		rows, err = s.inner.Query(namedToDriverValues(args)) //nolint:staticcheck
	}
	if err != nil {
		return nil, err
	}
	if s.rawRead || secretcodec.IsRawRead(ctx) {
		return rows, nil
	}
	return &unsealingRows{inner: rows, parent: s.parent}, nil
}

func namedToDriverValues(args []driver.NamedValue) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, a := range args {
		out[i] = a.Value
	}
	return out
}

type unsealingRows struct {
	inner  driver.Rows
	parent *unsealingConnector
}

func (r *unsealingRows) Columns() []string { return r.inner.Columns() }
func (r *unsealingRows) Close() error      { return r.inner.Close() }

const minSealedSecretLen = len(secretcodec.DBSecretPrefix) + 54

func (r *unsealingRows) Next(dest []driver.Value) error {
	if err := r.inner.Next(dest); err != nil {
		return err
	}
	for i, v := range dest {
		switch tv := v.(type) {
		case string:
			if len(tv) >= minSealedSecretLen && tv[0] == 'a' && strings.HasPrefix(tv, r.parent.secretPfx) {
				pt, err := r.parent.codec.UnsealDBSecret(tv)
				if err != nil {
					return err
				}
				dest[i] = pt
			}
		case []byte:
			if len(tv) >= minSealedSecretLen && tv[0] == 'a' && bytes.HasPrefix(tv, r.parent.secretByte) {
				pt, err := r.parent.codec.UnsealDBSecret(string(tv))
				if err != nil {
					return err
				}
				dest[i] = []byte(pt)
			}
		}
	}
	return nil
}

func (r *unsealingRows) HasNextResultSet() bool {
	if nr, ok := r.inner.(driver.RowsNextResultSet); ok {
		return nr.HasNextResultSet()
	}
	return false
}

func (r *unsealingRows) NextResultSet() error {
	if nr, ok := r.inner.(driver.RowsNextResultSet); ok {
		return nr.NextResultSet()
	}
	return io.EOF
}

func (r *unsealingRows) ColumnTypeScanType(index int) reflect.Type {
	if st, ok := r.inner.(driver.RowsColumnTypeScanType); ok {
		return st.ColumnTypeScanType(index)
	}
	return reflect.TypeOf(new(any)).Elem()
}

func (r *unsealingRows) ColumnTypeDatabaseTypeName(index int) string {
	if dt, ok := r.inner.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return dt.ColumnTypeDatabaseTypeName(index)
	}
	return ""
}

func (r *unsealingRows) ColumnTypeNullable(index int) (nullable, ok bool) {
	if tn, ok2 := r.inner.(driver.RowsColumnTypeNullable); ok2 {
		return tn.ColumnTypeNullable(index)
	}
	return false, false
}

func (r *unsealingRows) ColumnTypeLength(index int) (length int64, ok bool) {
	if tl, ok2 := r.inner.(driver.RowsColumnTypeLength); ok2 {
		return tl.ColumnTypeLength(index)
	}
	return 0, false
}

func (r *unsealingRows) ColumnTypePrecisionScale(index int) (precision, scale int64, ok bool) {
	if tp, ok2 := r.inner.(driver.RowsColumnTypePrecisionScale); ok2 {
		return tp.ColumnTypePrecisionScale(index)
	}
	return 0, 0, false
}

var _ = errors.Is
