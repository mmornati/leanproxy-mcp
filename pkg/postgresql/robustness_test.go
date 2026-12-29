package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Fakes. There is no PostgreSQL behind these tests: they cover the client's
// own decisions (what it sends, how often, how much it keeps), not the
// server's behavior.
// ---------------------------------------------------------------------------

type fakePool struct {
	execCalls int
	execSQL   []string
	execErr   error

	beginCalls   int
	beginOptions []pgx.TxOptions
	tx           *fakeTx

	queryCalls int
	querySQL   []string
	queryArgs  [][]any
	queryErr   error
	queryRows  func() pgx.Rows
}

func (p *fakePool) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	p.beginCalls++
	p.beginOptions = append(p.beginOptions, opts)
	return p.tx, nil
}

func (p *fakePool) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	p.execCalls++
	p.execSQL = append(p.execSQL, sql)
	if p.execErr != nil {
		return pgconn.CommandTag{}, p.execErr
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (p *fakePool) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.queryCalls++
	p.querySQL = append(p.querySQL, sql)
	p.queryArgs = append(p.queryArgs, args)
	if p.queryErr != nil {
		return nil, p.queryErr
	}
	return p.queryRows(), nil
}

func (p *fakePool) Close() {}

// fakeTx implements the three pgx.Tx methods runReadOnlyQuery uses; any other
// call would hit the nil embedded interface and panic, which is the point.
type fakeTx struct {
	pgx.Tx
	execSQL    []string
	querySQL   []string
	queryArgs  [][]any
	queryErr   error
	rows       func() pgx.Rows
	rolledBack int
}

func (tx *fakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	tx.execSQL = append(tx.execSQL, sql)
	return pgconn.NewCommandTag("SET"), nil
}

func (tx *fakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.querySQL = append(tx.querySQL, sql)
	tx.queryArgs = append(tx.queryArgs, args)
	if tx.queryErr != nil {
		return nil, tx.queryErr
	}
	return tx.rows(), nil
}

func (tx *fakeTx) Rollback(context.Context) error {
	tx.rolledBack++
	return nil
}

// fakeRows serves rowCount rows of one text column, each rowSize bytes on
// the wire, generating them lazily so a "huge" result costs nothing unless
// the code under test actually reads it.
type fakeRows struct {
	pgx.Rows
	columns  []string
	rowCount int
	rowSize  int

	next        int // rows handed out by Next
	decoded     int // rows materialized through Values
	closed      bool
	errAfterAll error
}

func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription {
	fds := make([]pgconn.FieldDescription, len(r.columns))
	for i, name := range r.columns {
		fds[i] = pgconn.FieldDescription{Name: name}
	}
	return fds
}

func (r *fakeRows) Next() bool {
	if r.next >= r.rowCount {
		return false
	}
	r.next++
	return true
}

func (r *fakeRows) RawValues() [][]byte {
	raw := make([][]byte, len(r.columns))
	for i := range raw {
		raw[i] = make([]byte, r.rowSize/len(r.columns))
	}
	return raw
}

func (r *fakeRows) Values() ([]any, error) {
	r.decoded++
	values := make([]any, len(r.columns))
	for i := range values {
		values[i] = fmt.Sprintf("r%d", r.next)
	}
	return values, nil
}

func (r *fakeRows) Err() error {
	if r.next >= r.rowCount {
		return r.errAfterAll
	}
	return nil
}

func (r *fakeRows) Close() { r.closed = true }

func clientWithPool(pool dbPool, mutate func(cfg *Config)) *PostgresClient {
	c := testClientWithConfig(mutate)
	c.pool = pool
	return c
}

// ---------------------------------------------------------------------------
// Result caps
// ---------------------------------------------------------------------------

func TestCollectRows_RowCap(t *testing.T) {
	rows := &fakeRows{columns: []string{"id"}, rowCount: 1_000_000, rowSize: 8}
	var result QueryResult

	require.NoError(t, collectRows(rows, 100, 1<<30, &result))
	assert.Len(t, result.Rows, 100)
	assert.Equal(t, int64(100), result.RowCount)
	assert.True(t, result.Truncated)
	assert.Equal(t, []string{"id"}, result.Columns)
	assert.Equal(t, 100, rows.decoded, "rows past the cap must not be decoded")
	assert.LessOrEqual(t, rows.next, 101, "the cursor must stop right after the cap, not drain a million rows into memory")
}

func TestCollectRows_ByteCap(t *testing.T) {
	rows := &fakeRows{columns: []string{"blob"}, rowCount: 1000, rowSize: 1 << 20} // 1000 x 1 MiB
	var result QueryResult

	require.NoError(t, collectRows(rows, 1_000_000, 4<<20, &result))
	assert.Len(t, result.Rows, 4, "4 MiB of 1 MiB rows is four rows")
	assert.True(t, result.Truncated)
	assert.Equal(t, 4, rows.decoded, "the row that breaks the budget must not be decoded")
}

func TestCollectRows_SingleRowOverByteCap(t *testing.T) {
	rows := &fakeRows{columns: []string{"blob"}, rowCount: 1, rowSize: 8 << 20}
	var result QueryResult

	require.NoError(t, collectRows(rows, 10, 1<<20, &result))
	assert.Empty(t, result.Rows)
	assert.True(t, result.Truncated)
	assert.Zero(t, rows.decoded)
}

func TestCollectRows_ExactFitIsNotTruncated(t *testing.T) {
	rows := &fakeRows{columns: []string{"a", "b"}, rowCount: 100, rowSize: 10}
	var result QueryResult

	require.NoError(t, collectRows(rows, 100, 1000, &result))
	assert.Len(t, result.Rows, 100)
	assert.False(t, result.Truncated, "a result that fits exactly is complete")
	assert.Equal(t, map[string]interface{}{"a": "r1", "b": "r1"}, result.Rows[0])
}

func TestCollectRows_ErrorAfterCompleteReadIsReported(t *testing.T) {
	boom := errors.New("connection lost mid-result")
	rows := &fakeRows{columns: []string{"a"}, rowCount: 3, rowSize: 1, errAfterAll: boom}
	var result QueryResult

	assert.ErrorIs(t, collectRows(rows, 100, 1000, &result), boom)
}

func TestCollectRows_NonPositiveLimitsFallBackToDefaults(t *testing.T) {
	rows := &fakeRows{columns: []string{"id"}, rowCount: DefaultMaxRows + 50, rowSize: 1}
	var result QueryResult

	require.NoError(t, collectRows(rows, 0, 0, &result))
	assert.Len(t, result.Rows, DefaultMaxRows)
	assert.True(t, result.Truncated)
}

func TestHandleQuery_TruncatedFlagOnTheWire(t *testing.T) {
	rows := &fakeRows{columns: []string{"n"}, rowCount: 50, rowSize: 4}
	tx := &fakeTx{rows: func() pgx.Rows { return rows }}
	client := clientWithPool(&fakePool{tx: tx}, func(cfg *Config) { cfg.MaxRows = 10 })

	args, _ := json.Marshal(map[string]string{"query": "SELECT n FROM big"})
	out, err := client.CallTool(context.Background(), toolQuery, args)
	require.NoError(t, err)

	encoded, err := json.Marshal(out)
	require.NoError(t, err)
	var decoded struct {
		Rows      []map[string]string `json:"rows"`
		RowCount  int                 `json:"row_count"`
		Truncated *bool               `json:"truncated"`
	}
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Len(t, decoded.Rows, 10)
	assert.Equal(t, 10, decoded.RowCount)
	require.NotNil(t, decoded.Truncated, "truncated must always be present")
	assert.True(t, *decoded.Truncated)
	assert.True(t, rows.closed, "the rows must be closed")
	assert.Equal(t, 1, tx.rolledBack, "the read-only transaction must be rolled back")
}

func TestDefaultConfig_ResultCaps(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, DefaultMaxRows, cfg.MaxRows)
	assert.Equal(t, int64(DefaultMaxResultBytes), cfg.MaxResultBytes)
}

// ---------------------------------------------------------------------------
// Retries
// ---------------------------------------------------------------------------

func TestExecute_IsNeverRetried(t *testing.T) {
	failures := map[string]error{
		"transient connection error": errors.New("connection refused"),
		"deadline":                   fmt.Errorf("execute: %w", context.DeadlineExceeded),
		"serialization failure":      &pgconn.PgError{Code: "40001", Message: "could not serialize access"},
		"connection exception":       &pgconn.PgError{Code: "08006", Message: "connection failure"},
	}
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			pool := &fakePool{execErr: failure}
			client := clientWithPool(pool, func(cfg *Config) { cfg.ReadOnly = false })

			args, _ := json.Marshal(map[string]string{"statement": "INSERT INTO payments (amount) VALUES (100)"})
			_, err := client.CallTool(context.Background(), toolExecute, args)

			require.Error(t, err)
			assert.ErrorIs(t, err, failure)
			assert.Equal(t, 1, pool.execCalls, "a non-idempotent statement must be sent exactly once")
			assert.NotContains(t, err.Error(), "retries")
		})
	}
}

func TestExecute_SucceedsOnce(t *testing.T) {
	pool := &fakePool{}
	client := clientWithPool(pool, func(cfg *Config) { cfg.ReadOnly = false })

	args, _ := json.Marshal(map[string]string{"statement": "INSERT INTO t VALUES (1)"})
	out, err := client.CallTool(context.Background(), toolExecute, args)
	require.NoError(t, err)
	assert.Equal(t, ExecuteResult{CommandTag: "INSERT 0 1", RowsAffected: 1}, out)
	assert.Equal(t, 1, pool.execCalls)
}

func TestExecute_RunsUnderStatementTimeout(t *testing.T) {
	client := clientWithPool(nil, func(cfg *Config) { cfg.StatementTimeout = 3 * time.Second })
	err := client.runOnce(context.Background(), func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("no deadline")
		}
		if remaining := time.Until(deadline); remaining > 3*time.Second || remaining < 2*time.Second {
			return fmt.Errorf("deadline in %v, want about 3s", remaining)
		}
		return nil
	})
	assert.NoError(t, err)
}

func TestWithRetry_NeverRetriesTimeoutsOrCancellation(t *testing.T) {
	failures := map[string]error{
		"deadline exceeded":         context.DeadlineExceeded,
		"wrapped deadline exceeded": fmt.Errorf("query: %w", context.DeadlineExceeded),
		"canceled":                  fmt.Errorf("query: %w", context.Canceled),
		"statement_timeout (57014)": &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"},
		"deadline as plain text":    errors.New("timeout: context deadline exceeded"),
	}
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			client := testClient()
			attempts := 0
			err := client.withRetry(context.Background(), func(context.Context) error {
				attempts++
				return failure
			})
			require.Error(t, err)
			assert.Equal(t, 1, attempts, "a timeout must not be retried")
			assert.NotContains(t, err.Error(), "retries")
		})
	}
}

func TestWithRetry_AttemptTimeoutIsNotRetried(t *testing.T) {
	client := testClientWithConfig(func(cfg *Config) { cfg.StatementTimeout = 20 * time.Millisecond })

	attempts := 0
	start := time.Now()
	err := client.withRetry(context.Background(), func(ctx context.Context) error {
		attempts++
		<-ctx.Done() // a query that outlives the statement timeout
		return fmt.Errorf("query: %w", ctx.Err())
	})
	require.Error(t, err)
	assert.Equal(t, 1, attempts, "three attempts would hold the caller for three statement timeouts")
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestWithRetry_ServerRejectionsAreNotRetried(t *testing.T) {
	for _, code := range []string{"42601", "42501", "42P01", "25006", "22012"} {
		client := testClient()
		attempts := 0
		err := client.withRetry(context.Background(), func(context.Context) error {
			attempts++
			return fmt.Errorf("query: %w", &pgconn.PgError{Code: code, Message: "rejected"})
		})
		require.Error(t, err)
		assert.Equal(t, 1, attempts, "SQLSTATE %s is the server's verdict, not a transient failure", code)
	}
}

func TestWithRetry_TransientServerErrorsAreRetried(t *testing.T) {
	for _, code := range []string{"40001", "40P01", "08006", "08003", "53300", "57P01", "57P03"} {
		client := testClient()
		attempts := 0
		err := client.withRetry(context.Background(), func(context.Context) error {
			attempts++
			return &pgconn.PgError{Code: code, Message: "transient"}
		})
		require.Error(t, err)
		assert.Equal(t, maxRetries, attempts, "SQLSTATE %s is transient for a read", code)
	}
}

func TestReadTools_RetryTransientFailures(t *testing.T) {
	pool := &fakePool{queryErr: errors.New("connection refused")}
	client := clientWithPool(pool, nil)

	_, err := client.CallTool(context.Background(), toolListTables, nil)
	require.Error(t, err)
	assert.Equal(t, maxRetries, pool.queryCalls, "reads are idempotent and keep their retries")
}

// ---------------------------------------------------------------------------
// Read-only transaction and protocol mode
// ---------------------------------------------------------------------------

func TestReadOnlyQueryMode(t *testing.T) {
	assert.Equal(t, pgx.QueryExecModeExec, readOnlyQueryMode(pgx.QueryExecModeSimpleProtocol),
		"the simple protocol accepts multi-statement strings and must never carry a query")
	for _, mode := range []pgx.QueryExecMode{
		pgx.QueryExecModeCacheStatement,
		pgx.QueryExecModeCacheDescribe,
		pgx.QueryExecModeDescribeExec,
		pgx.QueryExecModeExec,
	} {
		assert.Equal(t, mode, readOnlyQueryMode(mode), "extended-protocol modes are kept as configured")
	}
}

// A DSN is how the simple protocol gets selected in practice; make sure that
// path ends in the override.
func TestReadOnlyQueryMode_FromDSN(t *testing.T) {
	cases := map[string]pgx.QueryExecMode{
		"postgres://u:p@127.0.0.1:1/db":                                                pgx.QueryExecModeCacheStatement,
		"postgres://u:p@127.0.0.1:1/db?default_query_exec_mode=simple_protocol":        pgx.QueryExecModeExec,
		"postgres://u:p@127.0.0.1:1/db?default_query_exec_mode=exec":                   pgx.QueryExecModeExec,
		"postgres://u:p@127.0.0.1:1/db?default_query_exec_mode=cache_describe":         pgx.QueryExecModeCacheDescribe,
		"host=127.0.0.1 port=1 dbname=db default_query_exec_mode=simple_protocol":      pgx.QueryExecModeExec,
		"postgres://u:p@127.0.0.1:1/db?default_query_exec_mode=describe_exec&x=ignore": pgx.QueryExecModeDescribeExec,
	}
	for dsn, want := range cases {
		poolCfg, err := pgxpool.ParseConfig(dsn) // parses only; nothing is dialed
		require.NoError(t, err, dsn)
		assert.Equal(t, want, readOnlyQueryMode(poolCfg.ConnConfig.DefaultQueryExecMode), dsn)
	}
}

func TestRunReadOnlyQuery_SendsQueryInReadOnlyTxWithPinnedMode(t *testing.T) {
	const hostile = "SELECT 1; COMMIT; DROP TABLE users"

	rows := &fakeRows{columns: []string{"?column?"}, rowCount: 1, rowSize: 1}
	tx := &fakeTx{rows: func() pgx.Rows { return rows }}
	pool := &fakePool{tx: tx}
	client := clientWithPool(pool, nil)
	// What NewPostgresClient computes for a simple_protocol DSN.
	client.queryMode = readOnlyQueryMode(pgx.QueryExecModeSimpleProtocol)

	args, _ := json.Marshal(map[string]string{"query": hostile})
	_, err := client.CallTool(context.Background(), toolQuery, args)
	require.NoError(t, err) // the fake accepts anything; the server is what rejects it

	require.Equal(t, 1, pool.beginCalls)
	assert.Equal(t, pgx.ReadOnly, pool.beginOptions[0].AccessMode)

	require.Len(t, tx.querySQL, 1)
	assert.Equal(t, hostile, tx.querySQL[0], "the query must reach pgx unmodified, as one string")
	require.Len(t, tx.queryArgs[0], 1, "the execution mode must be passed explicitly")
	assert.Equal(t, pgx.QueryExecModeExec, tx.queryArgs[0][0],
		"the query must be forced onto the extended protocol, which rejects multi-statement strings")

	require.Len(t, tx.execSQL, 1)
	assert.True(t, strings.HasPrefix(tx.execSQL[0], "SET LOCAL statement_timeout = "))
	assert.Equal(t, 1, tx.rolledBack)
	assert.Zero(t, pool.execCalls, "a query must never go through the pool's Exec")
}

func TestRunReadOnlyQuery_ZeroModeLeavesDefault(t *testing.T) {
	rows := &fakeRows{columns: []string{"n"}, rowCount: 1, rowSize: 1}
	tx := &fakeTx{rows: func() pgx.Rows { return rows }}
	client := clientWithPool(&fakePool{tx: tx}, nil) // queryMode left at its zero value

	var result QueryResult
	require.NoError(t, client.runReadOnlyQuery(context.Background(), "SELECT 1", &result))
	assert.Empty(t, tx.queryArgs[0], "no mode argument when none was configured")
}

// ---------------------------------------------------------------------------
// list_tables
// ---------------------------------------------------------------------------

func TestListTablesSQL_QuotesIdentifiers(t *testing.T) {
	assert.Contains(t, listTablesSQL, `format('%I.%I', schemaname, tablename)`,
		"schema and table must be quoted before being resolved")
	assert.NotContains(t, listTablesSQL, `||'.'||`,
		"bare concatenation breaks on any name that needs quoting")

	pool := &fakePool{queryRows: func() pgx.Rows { return &fakeRows{columns: []string{"x"}} }}
	client := clientWithPool(pool, nil)

	args, _ := json.Marshal(map[string]string{"schema": `My "Schema"`})
	out, err := client.CallTool(context.Background(), toolListTables, args)
	require.NoError(t, err)

	require.Equal(t, 1, pool.queryCalls)
	assert.Equal(t, listTablesSQL, pool.querySQL[0])
	assert.Equal(t, []any{`My "Schema"`}, pool.queryArgs[0], "the schema travels as a bound parameter, never inside the SQL text")
	assert.Equal(t, map[string]interface{}{"schema": `My "Schema"`, "tables": []TableInfo{}}, out)
}
