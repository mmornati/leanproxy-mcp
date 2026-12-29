package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	toolQuery      = "postgresql_query"
	toolExecute    = "postgresql_execute"
	toolListTables = "postgresql_list_tables"
	toolPGDescribe = "postgresql_describe"

	maxRetries      = 3
	baseBackoff     = 50 * time.Millisecond
	DefaultPoolSize = 10

	// DefaultMaxRows and DefaultMaxResultBytes bound what one
	// postgresql_query call buffers and returns. A result cut short by
	// either carries "truncated": true.
	DefaultMaxRows        = 1000
	DefaultMaxResultBytes = 4 << 20
)

// dbPool is the part of *pgxpool.Pool the client uses. It exists so the
// retry, truncation and read-only logic can be exercised without a server.
type dbPool interface {
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Close()
}

type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type ToolHandler func(ctx context.Context, args json.RawMessage) (interface{}, error)

type PostgresClient struct {
	pool   dbPool
	logger *slog.Logger
	config Config
	tools  map[string]ToolHandler
	// queryMode is the pgx execution mode forced on every postgresql_query
	// statement; see readOnlyQueryMode. The zero value leaves the
	// connection's default in place.
	queryMode pgx.QueryExecMode
}

type Config struct {
	ConnectionString string        `json:"connection_string"`
	PoolSize         int           `json:"pool_size"`
	StatementTimeout time.Duration `json:"statement_timeout"`
	// ReadOnly disables postgresql_execute entirely and forces every
	// postgresql_query call to run inside a real "BEGIN ... READ ONLY"
	// transaction, rolled back afterwards. Defaults to true: the server
	// only becomes able to mutate data when an operator explicitly opts
	// out via LEANPROXY_POSTGRES_READ_ONLY=false.
	ReadOnly bool `json:"read_only"`
	// MaxRows caps the rows one postgresql_query call returns. 0 or negative
	// uses DefaultMaxRows.
	MaxRows int `json:"max_rows"`
	// MaxResultBytes caps the total size of the values one postgresql_query
	// call returns, measured on the wire. 0 or negative uses
	// DefaultMaxResultBytes.
	MaxResultBytes int64 `json:"max_result_bytes"`
}

func DefaultConfig() Config {
	return Config{
		PoolSize:         DefaultPoolSize,
		StatementTimeout: 30 * time.Second,
		ReadOnly:         true,
		MaxRows:          DefaultMaxRows,
		MaxResultBytes:   DefaultMaxResultBytes,
	}
}

// readOnlyQueryMode picks the pgx execution mode for postgresql_query.
//
// The read-only guarantee rests on the query running inside a READ ONLY
// transaction, and that only holds if the query is a single statement. With
// the extended protocol the server enforces this itself ("cannot insert
// multiple commands into a prepared statement"). With the simple protocol,
// which a DSN selects through default_query_exec_mode=simple_protocol, the
// whole string is sent as one multi-statement Query message, so
//
//	SELECT 1; COMMIT; DROP TABLE users
//
// ends the read-only transaction and runs the DROP outside it. Queries are
// therefore never sent in simple-protocol mode: when that is the configured
// default they use QueryExecModeExec instead, which is the extended protocol
// with an unnamed statement and no server-side statement cache, so it keeps
// working behind the transaction-pooling proxies that are the usual reason
// for choosing the simple protocol. Every other mode already uses the
// extended protocol and is kept as configured.
func readOnlyQueryMode(configured pgx.QueryExecMode) pgx.QueryExecMode {
	if configured == pgx.QueryExecModeSimpleProtocol {
		return pgx.QueryExecModeExec
	}
	return configured
}

func NewPostgresClient(logger *slog.Logger, cfg Config) (*PostgresClient, error) {
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = DefaultPoolSize
	}
	if cfg.StatementTimeout <= 0 {
		cfg.StatementTimeout = 30 * time.Second
	}
	if cfg.MaxRows <= 0 {
		cfg.MaxRows = DefaultMaxRows
	}
	if cfg.MaxResultBytes <= 0 {
		cfg.MaxResultBytes = DefaultMaxResultBytes
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.ConnectionString)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	if cfg.PoolSize > math.MaxInt32 {
		return nil, fmt.Errorf("pool size %d exceeds maximum", cfg.PoolSize)
	}
	poolCfg.MaxConns = int32(cfg.PoolSize)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	client := &PostgresClient{
		pool:      pool,
		logger:    logger,
		config:    cfg,
		queryMode: readOnlyQueryMode(poolCfg.ConnConfig.DefaultQueryExecMode),
	}
	if poolCfg.ConnConfig.DefaultQueryExecMode == pgx.QueryExecModeSimpleProtocol {
		logger.Warn("default_query_exec_mode=simple_protocol is not used for postgresql_query: it would let a multi-statement string leave the read-only transaction; queries use the extended protocol (exec mode) instead")
	}

	client.tools = map[string]ToolHandler{
		toolQuery:      client.handleQuery,
		toolListTables: client.handleListTables,
		toolPGDescribe: client.handleDescribe,
	}
	if !cfg.ReadOnly {
		client.tools[toolExecute] = client.handleExecute
	}

	logger.Info("postgres client initialized",
		"pool_size", cfg.PoolSize,
		"statement_timeout", cfg.StatementTimeout,
		"read_only", cfg.ReadOnly,
	)
	return client, nil
}

func (c *PostgresClient) Close() {
	c.pool.Close()
}

func (c *PostgresClient) GetTools() []ToolDefinition {
	tools := []ToolDefinition{
		{
			Name:        toolQuery,
			Description: "Run a single read-only SELECT/EXPLAIN/WITH statement against the PostgreSQL database (always executed inside a read-only transaction) and return results as a JSON array of rows. Results are capped in rows and bytes; truncated: true means more rows exist.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"query": {"type": "string", "description": "SQL SELECT/EXPLAIN/WITH query to execute"}
				},
				"required": ["query"]
			}`),
		},
	}

	if !c.config.ReadOnly {
		tools = append(tools, ToolDefinition{
			Name:        toolExecute,
			Description: "Execute an INSERT, UPDATE, DELETE, or DDL statement against the PostgreSQL database. The statement is sent exactly once: it is never retried, so after a timeout or connection error check whether it was applied before sending it again.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"statement": {"type": "string", "description": "SQL statement to execute (INSERT, UPDATE, DELETE, DDL)"}
				},
				"required": ["statement"]
			}`),
		})
	}

	tools = append(tools, []ToolDefinition{
		{
			Name:        toolListTables,
			Description: "List all tables in the PostgreSQL database with schema name and row count estimates.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"schema": {"type": "string", "description": "Schema filter (default: public)"}
				},
				"required": []
			}`),
		},
		{
			Name:        toolPGDescribe,
			Description: "Describe a PostgreSQL table schema including column names, types, and nullability.",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"table": {"type": "string", "description": "Table name (can include schema, e.g. public.users)"}
				},
				"required": ["table"]
			}`),
		},
	}...)

	return tools
}

func (c *PostgresClient) CallTool(ctx context.Context, name string, args json.RawMessage) (interface{}, error) {
	handler, ok := c.tools[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
	return handler(ctx, args)
}

// withRetry runs a read-only operation, retrying transient failures. It must
// never be used for postgresql_execute: see runOnce.
//
// An attempt is not repeated when its error says the caller's time is up
// (context deadline or cancellation, a network timeout, the server's own
// statement_timeout) or when the server understood the statement and
// rejected it. Retrying a timeout only multiplies the wait: three attempts at
// a 30s statement timeout used to hold a call for a minute and a half.
func (c *PostgresClient) withRetry(ctx context.Context, fn func(context.Context) error) error {
	var lastErr error
	for attempt := uint(0); attempt < maxRetries; attempt++ {
		if attempt > 0 {
			backoff := baseBackoff * (1 << (attempt - 1))
			c.logger.Debug("retrying after error", "attempt", attempt+1, "backoff", backoff, "error", lastErr)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}

		err := c.runOnce(ctx, fn)
		if err == nil {
			return nil
		}

		lastErr = err

		if !isRetryable(err) {
			return err
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return fmt.Errorf("after %d retries: %w", maxRetries, lastErr)
}

// runOnce runs fn exactly once under the statement timeout.
//
// postgresql_execute goes through here and nowhere else. A statement that
// timed out, or whose connection dropped after it was sent, may well have
// been applied; sending it again would apply a non-idempotent INSERT or
// UPDATE twice. Whether to retry is the caller's decision, with the error in
// hand.
func (c *PostgresClient) runOnce(ctx context.Context, fn func(context.Context) error) error {
	queryCtx, cancel := context.WithTimeout(ctx, c.config.StatementTimeout)
	defer cancel()
	return fn(queryCtx)
}

// isRetryable reports whether a failed read may be attempted again.
func isRetryable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || pgconn.Timeout(err) {
		return false
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "40001", // serialization_failure
			pgErr.Code == "40P01",               // deadlock_detected
			pgErr.Code == "53300",               // too_many_connections
			pgErr.Code == "57P01",               // admin_shutdown
			pgErr.Code == "57P02",               // crash_shutdown
			pgErr.Code == "57P03",               // cannot_connect_now
			strings.HasPrefix(pgErr.Code, "08"): // connection_exception
			return true
		}
		// Anything else is the server's verdict on the statement itself
		// (syntax, permissions, 57014 query_canceled on statement_timeout,
		// 25006 read_only_sql_transaction, ...): asking again changes nothing.
		return false
	}

	errStr := err.Error()
	if strings.Contains(errStr, "context deadline exceeded") ||
		strings.Contains(errStr, "context canceled") ||
		strings.Contains(errStr, "statement timeout") {
		return false
	}
	return !isFatalError(err)
}

func isFatalError(err error) bool {
	errStr := err.Error()
	return strings.Contains(errStr, "syntax error") ||
		strings.Contains(errStr, "permission denied") ||
		strings.Contains(errStr, "column") && strings.Contains(errStr, "does not exist") ||
		strings.Contains(errStr, "relation") && strings.Contains(errStr, "does not exist")
}

type QueryResult struct {
	Columns  []string                 `json:"columns"`
	Rows     []map[string]interface{} `json:"rows"`
	RowCount int64                    `json:"row_count"`
	// Truncated is true when the result was cut at the row or byte cap:
	// Rows holds only the first RowCount rows and more exist. Narrow the
	// query (LIMIT, fewer columns) to see the rest.
	Truncated bool `json:"truncated"`
}

func (c *PostgresClient) handleQuery(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Query == "" {
		return nil, fmt.Errorf("'query' is required")
	}

	// This prefix check is a UX hint only, to reject obvious misuse (INSERT,
	// UPDATE, DELETE, DDL...) with a clearer error than Postgres would give.
	// It is NOT the security boundary: a prefix like EXPLAIN or SELECT can
	// still hide a side effect (EXPLAIN ANALYZE executes the statement,
	// SELECT ... INTO creates a table, SELECT pg_terminate_backend(...) has
	// side effects, a WITH ... can wrap a DELETE ... RETURNING). The real
	// protection is that runReadOnlyQuery below always runs the query inside
	// a genuine "BEGIN ... READ ONLY" transaction, which Postgres itself
	// enforces regardless of what the query text says.
	upper := strings.TrimSpace(strings.ToUpper(params.Query))
	if !strings.HasPrefix(upper, "SELECT") && !strings.HasPrefix(upper, "EXPLAIN") && !strings.HasPrefix(upper, "WITH") {
		return nil, fmt.Errorf("only SELECT, EXPLAIN and WITH queries are allowed here; use execute for DML/DDL")
	}

	var result QueryResult
	err := c.withRetry(ctx, func(qctx context.Context) error {
		return c.runReadOnlyQuery(qctx, params.Query, &result)
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

// runReadOnlyQuery executes query inside a real read-only transaction and
// always rolls it back afterwards (a read-only transaction cannot commit any
// change, so rollback vs. commit makes no difference to the database, but
// rollback is what the story asks for and avoids leaving anything open on
// error paths).
//
// The query is sent with the extended protocol (parse/bind/execute), which
// rejects a string containing more than one SQL statement. That is what
// keeps a ";"-separated COMMIT from ending the read-only transaction early;
// c.queryMode pins it even when the DSN asks for the simple protocol. See
// readOnlyQueryMode.
func (c *PostgresClient) runReadOnlyQuery(ctx context.Context, query string, result *QueryResult) error {
	tx, err := c.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin read-only transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	if timeoutMS := c.config.StatementTimeout.Milliseconds(); timeoutMS > 0 {
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", timeoutMS)); err != nil {
			return fmt.Errorf("set statement_timeout: %w", err)
		}
	}

	var queryArgs []any
	if c.queryMode != 0 {
		queryArgs = append(queryArgs, c.queryMode)
	}
	rows, err := tx.Query(ctx, query, queryArgs...)
	if err != nil {
		return fmt.Errorf("query: %w", err)
	}
	defer rows.Close()

	return collectRows(rows, c.config.MaxRows, c.config.MaxResultBytes, result)
}

// collectRows copies rows into result, stopping at maxRows rows or maxBytes
// of row data, whichever comes first, and setting result.Truncated when it
// stops with rows left unread.
//
// The size of a row is taken from its undecoded wire values, before it is
// decoded, so a row that would break the budget is never materialized. The
// caller closes rows; pgx then discards whatever the server still sends, so
// the cap bounds this process's memory, not the server's work.
func collectRows(rows pgx.Rows, maxRows int, maxBytes int64, result *QueryResult) error {
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResultBytes
	}

	fields := rows.FieldDescriptions()
	columns := make([]string, len(fields))
	for i, fd := range fields {
		columns[i] = fd.Name
	}
	result.Columns = columns
	result.Rows = nil
	result.Truncated = false

	var size int64
	for rows.Next() {
		if len(result.Rows) >= maxRows {
			result.Truncated = true
			break
		}
		for _, raw := range rows.RawValues() {
			size += int64(len(raw))
		}
		if size > maxBytes {
			result.Truncated = true
			break
		}

		values, err := rows.Values()
		if err != nil {
			return fmt.Errorf("read row: %w", err)
		}
		row := make(map[string]interface{}, len(columns))
		for i, col := range columns {
			row[col] = values[i]
		}
		result.Rows = append(result.Rows, row)
	}

	result.RowCount = int64(len(result.Rows))
	if result.Truncated {
		// Stopping early is not a failure; rows.Err() after an early stop
		// only reflects the rows this function chose not to read.
		return nil
	}
	return rows.Err()
}

type ExecuteResult struct {
	CommandTag   string `json:"command_tag"`
	RowsAffected int64  `json:"rows_affected"`
}

func (c *PostgresClient) handleExecute(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Statement string `json:"statement"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Statement == "" {
		return nil, fmt.Errorf("'statement' is required")
	}

	upper := strings.TrimSpace(strings.ToUpper(params.Statement))
	if strings.HasPrefix(upper, "SELECT") {
		return nil, fmt.Errorf("SELECT queries should use the query tool; execute is for DML/DDL")
	}

	// Exactly once: see runOnce for why execute is never retried.
	var result ExecuteResult
	err := c.runOnce(ctx, func(qctx context.Context) error {
		tag, err := c.pool.Exec(qctx, params.Statement)
		if err != nil {
			return fmt.Errorf("execute: %w", err)
		}
		result.CommandTag = tag.String()
		result.RowsAffected = tag.RowsAffected()
		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

type TableInfo struct {
	Schema      string `json:"schema"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	RowEstimate int64  `json:"row_estimate,omitempty"`
}

// listTablesSQL resolves each table to its pg_class row through
// format('%I.%I', ...), which quotes both identifiers. Concatenating them
// bare (schemaname||'.'||tablename) and casting to regclass failed the whole
// listing as soon as one name needed quoting: mixed case ("Orders"), a
// space, a dot, or a reserved word. to_regclass also yields NULL, rather
// than an error, for a table dropped while the listing runs.
const listTablesSQL = `SELECT schemaname, tablename, tableowner,
		COALESCE((SELECT GREATEST(reltuples::bigint, 0) FROM pg_class WHERE oid = to_regclass(format('%I.%I', schemaname, tablename))), 0) AS row_estimate
 FROM pg_tables
 WHERE schemaname = $1
 ORDER BY tablename`

func (c *PostgresClient) handleListTables(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Schema string `json:"schema"`
	}
	if args != nil {
		if err := json.Unmarshal(args, &params); err != nil {
			return nil, fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if params.Schema == "" {
		params.Schema = "public"
	}

	var tables []TableInfo
	err := c.withRetry(ctx, func(qctx context.Context) error {
		rows, err := c.pool.Query(qctx, listTablesSQL, params.Schema)
		if err != nil {
			return fmt.Errorf("list tables: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var t TableInfo
			if err := rows.Scan(&t.Schema, &t.Name, &t.Type, &t.RowEstimate); err != nil {
				return fmt.Errorf("scan table: %w", err)
			}
			tables = append(tables, t)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	if tables == nil {
		tables = []TableInfo{}
	}

	return map[string]interface{}{
		"schema": params.Schema,
		"tables": tables,
	}, nil
}

type ColumnInfo struct {
	ColumnName string `json:"column_name"`
	DataType   string `json:"data_type"`
	NotNull    bool   `json:"not_null"`
	Default    string `json:"default,omitempty"`
}

func (c *PostgresClient) handleDescribe(ctx context.Context, args json.RawMessage) (interface{}, error) {
	var params struct {
		Table string `json:"table"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if params.Table == "" {
		return nil, fmt.Errorf("'table' is required")
	}

	var columns []ColumnInfo
	err := c.withRetry(ctx, func(qctx context.Context) error {
		schema, table := "public", params.Table
		if parts := strings.SplitN(params.Table, ".", 2); len(parts) == 2 {
			schema = parts[0]
			table = parts[1]
		}
		rows, err := c.pool.Query(qctx,
			`SELECT column_name, data_type, is_nullable, column_default
			 FROM information_schema.columns
			 WHERE table_schema = $1
			   AND table_name = $2
			 ORDER BY ordinal_position`,
			schema, table,
		)
		if err != nil {
			return fmt.Errorf("describe table: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			var cCol ColumnInfo
			var nullable string
			var defaultVal *string
			if err := rows.Scan(&cCol.ColumnName, &cCol.DataType, &nullable, &defaultVal); err != nil {
				return fmt.Errorf("scan column: %w", err)
			}
			cCol.NotNull = nullable == "NO"
			if defaultVal != nil {
				cCol.Default = *defaultVal
			}
			columns = append(columns, cCol)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	if columns == nil {
		columns = []ColumnInfo{}
	}

	return map[string]interface{}{
		"table":   params.Table,
		"columns": columns,
	}, nil
}
