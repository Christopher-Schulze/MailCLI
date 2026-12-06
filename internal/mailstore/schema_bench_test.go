package mailstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// BenchmarkValidateSchema measures the Envelope Index schema check on the
// generated fixture schema through the production read-only connection, and
// reports how many SQL statements one check prepares.
func BenchmarkValidateSchema(b *testing.B) {
	ctx := context.Background()
	path := filepath.Join(b.TempDir(), "Envelope Index")
	writer := openTestWriter(b, path)
	createTestSchema(b, writer, "")
	if err := writer.Close(); err != nil {
		b.Fatalf("close writer: %v", err)
	}
	statements := countValidateSchemaStatements(b, path)
	reader, err := openReadOnlyDatabase(ctx, path)
	if err != nil {
		b.Fatalf("openReadOnlyDatabase() error = %v", err)
	}
	closeTestResource(b, reader, "read-only database")
	b.ReportAllocs()
	for b.Loop() {
		if capability, err := validateSchema(ctx, reader); err != nil || capability.Fingerprint == "" {
			b.Fatalf("validateSchema() = %+v, %v", capability, err)
		}
	}
	b.ReportMetric(float64(statements), "statements/op")
}

// countValidateSchemaStatements runs one schema check through a connector
// that hides the driver's direct query path, so database/sql prepares every
// statement and each preparation is counted.
func countValidateSchemaStatements(b testing.TB, path string) int64 {
	b.Helper()
	var statements atomic.Int64
	uri := &url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"mode": {"ro"}}.Encode()}
	database := sql.OpenDB(statementCountingConnector{
		inner:      &sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: uri.String()},
		statements: &statements,
	})
	defer closeTestResourceNow(b, database, "statement-counting database")
	if capability, err := validateSchema(context.Background(), database); err != nil || capability.Fingerprint == "" {
		b.Fatalf("validateSchema() = %+v, %v", capability, err)
	}
	if statements.Load() == 0 {
		b.Fatal("schema check prepared no counted statement")
	}
	return statements.Load()
}

type statementCountingConnector struct {
	inner      driver.Connector
	statements *atomic.Int64
}

func (c statementCountingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connection, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return statementCountingConn{Conn: connection, statements: c.statements}, nil
}

func (c statementCountingConnector) Driver() driver.Driver { return c.inner.Driver() }

// statementCountingConn embeds only driver.Conn, so the wrapped connection's
// QueryerContext and ExecerContext stay hidden and every statement is prepared.
type statementCountingConn struct {
	driver.Conn
	statements *atomic.Int64
}

func (c statementCountingConn) Prepare(query string) (driver.Stmt, error) {
	c.statements.Add(1)
	return c.Conn.Prepare(query)
}

func (c statementCountingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.statements.Add(1)
	if preparer, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return preparer.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}
