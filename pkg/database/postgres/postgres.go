package postgres

import (
	"context"
	"fmt"
	"log/slog" // Structured logging
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"

	"github.com/exaring/otelpgx"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Masterminds/squirrel"
)

// Postgres - Structure for Postresql instance
type Postgres struct {
	ReadPool  *pgxpool.Pool
	WritePool *pgxpool.Pool

	Builder squirrel.StatementBuilderType
	// options
	// maxDataPerWrite sets the maximum amount of data per write operation to the database
	maxDataPerWrite int
	// maxRetries defines the maximum number of retries for database operations in case of failure
	maxRetries int
	// watchBufferSize specifies the buffer size for database watch operations, impacting how many changes can be queued
	watchBufferSize int
	// maxConnectionLifeTime determines the maximum lifetime of a connection in the pool
	maxConnectionLifeTime time.Duration
	// maxConnectionIdleTime determines the maximum time a connection can remain idle before being closed
	maxConnectionIdleTime time.Duration
	// maxConnections is the maximum number of connections in the pool (maps to pgxpool MaxConns)
	maxConnections int
	// maxIdleConnections is deprecated: Use MinConnections instead. Kept for backward compatibility (maps to MinConnections if MinConnections is not set).
	maxIdleConnections int
	// minConnections is the minimum number of connections in the pool (maps to pgxpool MinConns)
	minConnections int
	// minIdleConnections is the minimum number of idle connections in the pool (maps to pgxpool MinIdleConns)
	minIdleConnections int
	// healthCheckPeriod is the period between health checks on idle connections
	healthCheckPeriod time.Duration
	// maxConnectionLifetimeJitter is jitter added to MaxConnLifetime to prevent all connections from expiring at once
	maxConnectionLifetimeJitter time.Duration
	// connectTimeout is the maximum time to wait when establishing a new connection
	connectTimeout time.Duration
}

// New -
func New(uri string, opts ...Option) (*Postgres, error) {
	return newDB(uri, uri, opts...)
}

// NewWithSeparateURIs -
func NewWithSeparateURIs(writerUri, readerUri string, opts ...Option) (*Postgres, error) {
	return newDB(writerUri, readerUri, opts...)
}

// new - Creates new postgresql db instance
func newDB(writerUri, readerUri string, opts ...Option) (*Postgres, error) {
	pg := &Postgres{
		maxConnections:              _defaultMaxConnections,
		maxIdleConnections:          _defaultMaxIdleConnections,
		minConnections:              _defaultMinConnections,
		minIdleConnections:          _defaultMinIdleConnections,
		maxDataPerWrite:             _defaultMaxDataPerWrite,
		maxRetries:                  _defaultMaxRetries,
		watchBufferSize:             _defaultWatchBufferSize,
		healthCheckPeriod:           _defaultHealthCheckPeriod,
		maxConnectionLifetimeJitter: _defaultMaxConnectionLifetimeJitter,
		connectTimeout:              _defaultConnectTimeout,
	}

	// Custom options
	for _, opt := range opts {
		opt(pg)
	}

	pg.Builder = squirrel.StatementBuilder.PlaceholderFormat(squirrel.Dollar)

	writeConfig, err := pgxpool.ParseConfig(writerUri)
	if err != nil {
		return nil, err
	}

	readConfig, err := pgxpool.ParseConfig(readerUri)
	if err != nil {
		return nil, err
	}

	// Set the default execution mode for queries using the write and read configurations.
	setDefaultQueryExecMode(writeConfig.ConnConfig)
	setDefaultQueryExecMode(readConfig.ConnConfig)

	// Set the plan cache mode for both write and read configurations to optimize query planning.
	setPlanCacheMode(writeConfig.ConnConfig)
	setPlanCacheMode(readConfig.ConnConfig)

	// Set the minimum number of connections in the pool for both write and read configurations.
	// For backward compatibility: if MinConnections is not set (0) but MaxIdleConnections is set, use MaxIdleConnections (old behavior).
	minConns := pg.minConnections
	if minConns == 0 && pg.maxIdleConnections > 0 {
		minConns = pg.maxIdleConnections
	}
	if minConns > 0 {
		writeConfig.MinConns = int32(minConns)
		readConfig.MinConns = int32(minConns)
	}

	// Set the minimum number of idle connections in the pool.
	// Note: MinIdleConnections was not set in the old code, so we only set it if explicitly configured.
	if pg.minIdleConnections > 0 {
		writeConfig.MinIdleConns = int32(pg.minIdleConnections)
		readConfig.MinIdleConns = int32(pg.minIdleConnections)
	}

	// Set the maximum number of connections in the pool for both write and read configurations.
	// pgxpool default is 0 (unlimited), so only set if explicitly configured.
	// Note: MaxOpenConnections is already mapped to MaxConnections via options.go, so no backward compatibility needed here.
	if pg.maxConnections > 0 {
		writeConfig.MaxConns = int32(pg.maxConnections)
		readConfig.MaxConns = int32(pg.maxConnections)
	}

	// Set the maximum amount of time a connection may be idle before being closed for both configurations.
	writeConfig.MaxConnIdleTime = pg.maxConnectionIdleTime
	readConfig.MaxConnIdleTime = pg.maxConnectionIdleTime

	// Set the maximum lifetime of a connection in the pool for both configurations.
	writeConfig.MaxConnLifetime = pg.maxConnectionLifeTime
	readConfig.MaxConnLifetime = pg.maxConnectionLifeTime

	// Set a jitter to the maximum connection lifetime to prevent all connections from expiring at the same time.
	if pg.maxConnectionLifetimeJitter > 0 {
		writeConfig.MaxConnLifetimeJitter = pg.maxConnectionLifetimeJitter
		readConfig.MaxConnLifetimeJitter = pg.maxConnectionLifetimeJitter
	} else {
		// Default to 20% of MaxConnLifetime if not explicitly set
		writeConfig.MaxConnLifetimeJitter = time.Duration(0.2 * float64(pg.maxConnectionLifeTime))
		readConfig.MaxConnLifetimeJitter = time.Duration(0.2 * float64(pg.maxConnectionLifeTime))
	}

	// Set the health check period for both configurations.
	if pg.healthCheckPeriod > 0 {
		writeConfig.HealthCheckPeriod = pg.healthCheckPeriod
		readConfig.HealthCheckPeriod = pg.healthCheckPeriod
	}

	// Set the connect timeout for both configurations.
	if pg.connectTimeout > 0 {
		writeConfig.ConnConfig.ConnectTimeout = pg.connectTimeout
		readConfig.ConnConfig.ConnectTimeout = pg.connectTimeout
	}

	// Keep connections alive when a query's context is canceled (see setContextWatcherHandler).
	setContextWatcherHandler(writeConfig.ConnConfig)
	setContextWatcherHandler(readConfig.ConnConfig)

	writeConfig.ConnConfig.Tracer = otelpgx.NewTracer()
	readConfig.ConnConfig.Tracer = otelpgx.NewTracer()

	// Create connection pools for both writing and reading operations using the configured settings.
	pg.WritePool, pg.ReadPool, err = createPools(
		context.Background(), // Context used to control the lifecycle of the pools.
		writeConfig,          // Configuration settings for the write pool.
		readConfig,           // Configuration settings for the read pool.
	)
	// Handle errors during the creation of the connection pools.
	if err != nil {
		return nil, err
	}

	return pg, nil
}

func (p *Postgres) GetMaxDataPerWrite() int {
	return p.maxDataPerWrite
}

func (p *Postgres) GetMaxRetries() int {
	return p.maxRetries
}

func (p *Postgres) GetWatchBufferSize() int {
	return p.watchBufferSize
}

// GetEngineType - Get the engine type which is postgresql in string
func (p *Postgres) GetEngineType() string {
	return "postgres"
}

// Close - Close postgresql instance
func (p *Postgres) Close() error {
	p.ReadPool.Close()
	p.WritePool.Close()
	return nil
}

// IsReady - Check if database is ready
func (p *Postgres) IsReady(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := p.ReadPool.Ping(ctx); err != nil {
		return false, err
	}
	return true, nil
}

var queryExecModes = map[string]pgx.QueryExecMode{
	"cache_statement": pgx.QueryExecModeCacheStatement,
	"cache_describe":  pgx.QueryExecModeCacheDescribe,
	"describe_exec":   pgx.QueryExecModeDescribeExec,
	"mode_exec":       pgx.QueryExecModeExec,
	"simple_protocol": pgx.QueryExecModeSimpleProtocol,
}

func setDefaultQueryExecMode(config *pgx.ConnConfig) {
	// Default mode if no specific mode is found in the connection string
	defaultMode := "cache_statement"

	// Iterate through the map keys to check if any are mentioned in the connection string
	for key := range queryExecModes {
		if strings.Contains(config.ConnString(), "default_query_exec_mode="+key) {
			config.DefaultQueryExecMode = queryExecModes[key]
			slog.Info("setDefaultQueryExecMode", slog.String("mode", key))
			return
		}
	}

	// Set to default mode if no matching mode is found
	config.DefaultQueryExecMode = queryExecModes[defaultMode]
	slog.Warn("setDefaultQueryExecMode", slog.String("mode", defaultMode))
}

var planCacheModes = map[string]string{
	"auto":              "auto",
	"force_custom_plan": "force_custom_plan",
	"disable":           "disable",
}

func setPlanCacheMode(config *pgx.ConnConfig) {
	// Default plan cache mode
	const defaultMode = "auto"

	// Extract connection string
	connStr := config.ConnString()
	planCacheMode := defaultMode

	// Check for specific plan cache modes in the connection string
	for key, value := range planCacheModes {
		if strings.Contains(connStr, "plan_cache_mode="+key) {
			if key == "disable" {
				delete(config.RuntimeParams, "plan_cache_mode")
				slog.Info("setPlanCacheMode", slog.String("mode", "disabled"))
				return
			}
			planCacheMode = value
			slog.Info("setPlanCacheMode", slog.String("mode", key))
			break
		}
	}

	// Set the plan cache mode
	config.RuntimeParams["plan_cache_mode"] = planCacheMode
	if planCacheMode == defaultMode {
		slog.Warn("setPlanCacheMode", slog.String("mode", defaultMode))
	}
}

const (
	// _cancelRequestDelay is how long a canceled query may keep running before a cancel request is sent.
	// Most queries finish well within it, so the connection is returned to the pool untouched.
	_cancelRequestDelay = 20 * time.Millisecond
	// _cancelDeadlineDelay is how long to wait for the server to honor the cancel before the connection is closed.
	_cancelDeadlineDelay = 2 * time.Second
)

// setContextWatcherHandler replaces pgx's default handling of canceled contexts. The default sets an
// immediate deadline on the socket, which closes the connection. The check engine cancels sibling
// branches as soon as one of them resolves, so under load the pool would otherwise reconnect (TCP,
// TLS, auth, new backend) for a large share of queries.
func setContextWatcherHandler(config *pgx.ConnConfig) {
	config.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{
			Conn:               conn,
			CancelRequestDelay: _cancelRequestDelay,
			DeadlineDelay:      _cancelDeadlineDelay,
		}
	}
}

// createPools initializes read and write connection pools with appropriate configurations and error handling.
func createPools(ctx context.Context, wConfig, rConfig *pgxpool.Config) (*pgxpool.Pool, *pgxpool.Pool, error) {
	// Context with timeout for creating the pools
	initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	// Create write pool
	writePool, err := pgxpool.NewWithConfig(initCtx, wConfig)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create write pool: %w", err)
	}

	// Create read pool using the same configuration
	readPool, err := pgxpool.NewWithConfig(initCtx, rConfig)
	if err != nil {
		writePool.Close() // Ensure write pool is closed on failure
		return nil, nil, fmt.Errorf("failed to create read pool: %w", err)
	}

	// Set up retry policy for pinging pools
	retryPolicy := backoff.NewExponentialBackOff()
	retryPolicy.MaxElapsedTime = 1 * time.Minute

	// Attempt to ping both pools to confirm connectivity
	err = backoff.Retry(func() error {
		pingCtx, pingCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer pingCancel()

		if err := writePool.Ping(pingCtx); err != nil {
			return fmt.Errorf("write pool ping failed: %w", err)
		}
		if err := readPool.Ping(pingCtx); err != nil {
			return fmt.Errorf("read pool ping failed: %w", err)
		}
		return nil
	}, retryPolicy)
	// Handle errors from pinging
	if err != nil {
		writePool.Close()
		readPool.Close()
		return nil, nil, fmt.Errorf("pinging pools failed: %w", err)
	}

	return writePool, readPool, nil
}
