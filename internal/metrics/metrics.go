package metrics

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

const meterName = "minimovie-api"

var M = initNoopMetrics()

type Metrics struct {
	HttpRequestsTotal   metric.Int64Counter
	HttpRequestDuration metric.Float64Histogram

	TmdbRequestsTotal   metric.Int64Counter
	TmdbRequestDuration metric.Float64Histogram

	DbOperationsTotal   metric.Int64Counter
	DbOperationDuration metric.Float64Histogram

	CacheOperationsTotal metric.Int64Counter
	DbRowsPurgedTotal    metric.Int64Counter

	AugurRequestsTotal       metric.Int64Counter
	AugurRequestDuration     metric.Float64Histogram
	AugurFieldsTotal         metric.Int64Counter
	AugurTokensTotal         metric.Int64Counter
	AuthEventsTotal          metric.Int64Counter
	WatchlistOperationsTotal metric.Int64Counter
	WatchEventsTotal         metric.Int64Counter
	AchievementsEarnedTotal  metric.Int64Counter

	BgPersistOutcomeTotal metric.Int64Counter

	// Gauges, not counters: the sync job is gone minutes after it reports, and a counter that appears
	// once and stops has no rate.
	SyncLastSuccess metric.Int64Gauge
	SyncDuration    metric.Float64Gauge
	SyncRows        metric.Int64Gauge
	CatalogRows     metric.Int64Gauge

	DbPoolAcquiredConns        metric.Int64ObservableGauge
	DbPoolIdleConns            metric.Int64ObservableGauge
	DbPoolMaxConns             metric.Int64ObservableGauge
	DbPoolAcquireCount         metric.Int64ObservableCounter
	DbPoolCanceledAcquireCount metric.Int64ObservableCounter
}

type Config struct {
	Enabled bool
}

func Init(ctx context.Context, cfg Config) (func(context.Context) error, error) {
	if !cfg.Enabled {
		log.Info().Msg("Metrics disabled, using noop provider")
		return func(context.Context) error { return nil }, nil
	}

	exporter, err := otlpmetrichttp.New(ctx)
	if err != nil {
		return nil, err
	}

	provider := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(exporter,
				sdkmetric.WithInterval(30*time.Second),
			),
		),
	)
	otel.SetMeterProvider(provider)

	meter := provider.Meter(meterName)
	M, err = initMetrics(meter)
	if err != nil {
		return nil, err
	}

	log.Info().Msg("Metrics initialized")
	return provider.Shutdown, nil
}

func initMetrics(meter metric.Meter) (*Metrics, error) {
	m := &Metrics{}
	var err error

	m.HttpRequestsTotal, err = meter.Int64Counter("http_requests_total",
		metric.WithDescription("Total number of HTTP requests"),
		metric.WithUnit("{request}"),
	)
	if err != nil {
		return nil, err
	}

	m.HttpRequestDuration, err = meter.Float64Histogram("http_request_duration_seconds",
		metric.WithDescription("HTTP request duration in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.025, 0.05, 0.1, 0.25, 0.5, 1, 5, 10),
	)
	if err != nil {
		return nil, err
	}

	m.TmdbRequestsTotal, err = meter.Int64Counter("tmdb_requests_total",
		metric.WithDescription("Total number of TMDB API requests"),
		metric.WithUnit("{request}"),
	)
	if err != nil {
		return nil, err
	}

	m.TmdbRequestDuration, err = meter.Float64Histogram("tmdb_request_duration_seconds",
		metric.WithDescription("TMDB API request duration in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5),
	)
	if err != nil {
		return nil, err
	}

	m.DbOperationsTotal, err = meter.Int64Counter("db_operations_total",
		metric.WithDescription("Total number of database operations"),
		metric.WithUnit("{operation}"),
	)
	if err != nil {
		return nil, err
	}

	m.DbOperationDuration, err = meter.Float64Histogram("db_operation_duration_seconds",
		metric.WithDescription("Database operation duration in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1),
	)
	if err != nil {
		return nil, err
	}

	m.CacheOperationsTotal, err = meter.Int64Counter("cache_operations_total",
		metric.WithDescription("Total number of cache operations"),
		metric.WithUnit("{operation}"),
	)
	if err != nil {
		return nil, err
	}

	m.DbRowsPurgedTotal, err = meter.Int64Counter("db_rows_purged_total",
		metric.WithDescription("Total number of expired rows purged from cache tables"),
		metric.WithUnit("{row}"),
	)
	if err != nil {
		return nil, err
	}

	m.AugurRequestsTotal, err = meter.Int64Counter("augur_requests_total",
		metric.WithDescription("Total number of Augur LLM enrichment requests"),
		metric.WithUnit("{request}"),
	)
	if err != nil {
		return nil, err
	}

	// Expected Augur response time is 5-30s; buckets concentrate resolution in that band
	// with a short low-end runway (fast failures) and a small tail for outliers.
	m.AugurRequestDuration, err = meter.Float64Histogram("augur_request_duration_seconds",
		metric.WithDescription("Augur LLM enrichment request duration in seconds"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(1, 2.5, 5, 7.5, 10, 12.5, 15, 20, 25, 30, 45, 60),
	)
	if err != nil {
		return nil, err
	}

	m.AugurFieldsTotal, err = meter.Int64Counter("augur_fields_total",
		metric.WithDescription("Total number of Augur fields by outcome (returned vs rejected by confidence threshold)"),
		metric.WithUnit("{field}"),
	)
	if err != nil {
		return nil, err
	}

	m.AugurTokensTotal, err = meter.Int64Counter("augur_tokens_total",
		metric.WithDescription("Total tokens consumed by Augur LLM calls, split by input vs output and model"),
		metric.WithUnit("{token}"),
	)
	if err != nil {
		return nil, err
	}

	m.AuthEventsTotal, err = meter.Int64Counter("auth_events_total",
		metric.WithDescription("Total authentication events by provider and event type"),
		metric.WithUnit("{event}"),
	)
	if err != nil {
		return nil, err
	}

	m.WatchlistOperationsTotal, err = meter.Int64Counter("watchlist_operations_total",
		metric.WithDescription("Total watchlist mutations by operation and media type"),
		metric.WithUnit("{operation}"),
	)
	if err != nil {
		return nil, err
	}

	m.WatchEventsTotal, err = meter.Int64Counter("watch_events_total",
		metric.WithDescription("Total watch events by operation and media type"),
		metric.WithUnit("{event}"),
	)
	if err != nil {
		return nil, err
	}

	m.AchievementsEarnedTotal, err = meter.Int64Counter("achievements_earned_total",
		metric.WithDescription("Total achievements awarded by achievement type"),
		metric.WithUnit("{achievement}"),
	)
	if err != nil {
		return nil, err
	}

	m.BgPersistOutcomeTotal, err = meter.Int64Counter("bg_persist_outcome_total",
		metric.WithDescription("Outcome of background persist tasks (success|error|deadline_exceeded)"),
		metric.WithUnit("{task}"),
	)
	if err != nil {
		return nil, err
	}

	m.SyncLastSuccess, err = meter.Int64Gauge("sync_last_success_timestamp_seconds",
		metric.WithDescription("Unix time a step of the daily job last succeeded, by step and entity"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, err
	}

	m.SyncDuration, err = meter.Float64Gauge("sync_duration_seconds",
		metric.WithDescription("Duration of the last daily job run in seconds"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, err
	}

	m.SyncRows, err = meter.Int64Gauge("sync_rows",
		metric.WithDescription("Rows handled by the last daily job run, by step, entity, and outcome"),
		metric.WithUnit("{row}"),
	)
	if err != nil {
		return nil, err
	}

	m.CatalogRows, err = meter.Int64Gauge("catalog_rows",
		metric.WithDescription("Catalog rows at the end of the last daily job run, by table and state"),
		metric.WithUnit("{row}"),
	)
	if err != nil {
		return nil, err
	}

	m.DbPoolAcquiredConns, err = meter.Int64ObservableGauge("db_pool_acquired_conns",
		metric.WithDescription("Number of pgxpool connections currently acquired"),
		metric.WithUnit("{connection}"),
	)
	if err != nil {
		return nil, err
	}

	m.DbPoolIdleConns, err = meter.Int64ObservableGauge("db_pool_idle_conns",
		metric.WithDescription("Number of pgxpool connections currently idle"),
		metric.WithUnit("{connection}"),
	)
	if err != nil {
		return nil, err
	}

	m.DbPoolMaxConns, err = meter.Int64ObservableGauge("db_pool_max_conns",
		metric.WithDescription("Configured pgxpool max connections"),
		metric.WithUnit("{connection}"),
	)
	if err != nil {
		return nil, err
	}

	m.DbPoolAcquireCount, err = meter.Int64ObservableCounter("db_pool_acquire_count_total",
		metric.WithDescription("Cumulative count of pgxpool connection acquisitions"),
		metric.WithUnit("{acquire}"),
	)
	if err != nil {
		return nil, err
	}

	m.DbPoolCanceledAcquireCount, err = meter.Int64ObservableCounter("db_pool_canceled_acquire_count_total",
		metric.WithDescription("Cumulative count of pgxpool acquisitions canceled by context (signal of pool saturation under timeout pressure)"),
		metric.WithUnit("{acquire}"),
	)
	if err != nil {
		return nil, err
	}

	return m, nil
}

func initNoopMetrics() *Metrics {
	m, _ := initMetrics(otel.GetMeterProvider().Meter(meterName))
	return m
}

func (m *Metrics) RecordHttpRequest(ctx context.Context, method, endpoint string, statusCode int, duration time.Duration) {
	attrs := []attribute.KeyValue{
		attribute.String("method", method),
		attribute.String("endpoint", endpoint),
		attribute.Int("status_code", statusCode),
	}
	m.HttpRequestsTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
	m.HttpRequestDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("method", method),
		attribute.String("endpoint", endpoint),
	))
}

func (m *Metrics) RecordTmdbRequest(ctx context.Context, endpoint, status string, status_code int, duration time.Duration) {
	attrs := []attribute.KeyValue{
		attribute.String("endpoint", endpoint),
		attribute.String("status", status),
		attribute.Int("status_code", status_code),
	}
	m.TmdbRequestsTotal.Add(ctx, 1, metric.WithAttributes(attrs...))
	m.TmdbRequestDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("endpoint", endpoint),
	))
}

func (m *Metrics) RecordDbOperation(ctx context.Context, operation string, duration time.Duration) {
	entity, _, _ := strings.Cut(operation, ".")
	m.DbOperationsTotal.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation)))
	m.DbOperationDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(attribute.String("entity", entity)))
}

func (m *Metrics) RecordCacheHit(ctx context.Context, store string) {
	m.CacheOperationsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("operation", "hit"),
		attribute.String("store", store),
	))
}

func (m *Metrics) RecordCacheMiss(ctx context.Context, store string) {
	m.CacheOperationsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("operation", "miss"),
		attribute.String("store", store),
	))
}

func (m *Metrics) RecordCacheWriteOutcome(ctx context.Context, store, outcome string) {
	m.CacheOperationsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("operation", "write"),
		attribute.String("store", store),
		attribute.String("outcome", outcome),
	))
}

func (m *Metrics) RecordDbPurge(ctx context.Context, table string, count int64) {
	m.DbRowsPurgedTotal.Add(ctx, count, metric.WithAttributes(
		attribute.String("table", table),
	))
}

func (m *Metrics) RecordAugurRequest(ctx context.Context, queryType, status string, duration time.Duration) {
	m.AugurRequestsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("query_type", queryType),
		attribute.String("status", status),
	))
	m.AugurRequestDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("query_type", queryType),
	))
}

func (m *Metrics) RecordAugurField(ctx context.Context, field, outcome string) {
	m.AugurFieldsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("field", field),
		attribute.String("outcome", outcome),
	))
}

func (m *Metrics) RecordAugurUsage(ctx context.Context, queryType, model string, inputTokens, outputTokens int64) {
	if inputTokens > 0 {
		m.AugurTokensTotal.Add(ctx, inputTokens, metric.WithAttributes(
			attribute.String("query_type", queryType),
			attribute.String("model", model),
			attribute.String("direction", "input"),
		))
	}
	if outputTokens > 0 {
		m.AugurTokensTotal.Add(ctx, outputTokens, metric.WithAttributes(
			attribute.String("query_type", queryType),
			attribute.String("model", model),
			attribute.String("direction", "output"),
		))
	}
}

func TrackDbDuration(ctx context.Context, operation string) func() {
	start := time.Now()
	return func() {
		M.RecordDbOperation(ctx, operation, time.Since(start))
	}
}

func (m *Metrics) RecordAuthEvent(ctx context.Context, provider, event string) {
	m.AuthEventsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("event", event),
	))
}

func (m *Metrics) RecordWatchlistOperation(ctx context.Context, operation, mediaType string) {
	m.WatchlistOperationsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("operation", operation),
		attribute.String("media_type", mediaType),
	))
}

func (m *Metrics) RecordWatchEvent(ctx context.Context, operation, mediaType string) {
	m.WatchEventsTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("operation", operation),
		attribute.String("media_type", mediaType),
	))
}

func (m *Metrics) RecordAchievementEarned(ctx context.Context, achievementID string) {
	m.AchievementsEarnedTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("achievement_id", achievementID),
	))
}

func (m *Metrics) RecordBgPersist(ctx context.Context, task, outcome string) {
	m.BgPersistOutcomeTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String("task", task),
		attribute.String("outcome", outcome),
	))
}

func (m *Metrics) RecordSyncSuccess(ctx context.Context, step, entity string) {
	m.SyncLastSuccess.Record(ctx, time.Now().Unix(), metric.WithAttributes(
		attribute.String("step", step),
		attribute.String("entity", entity),
	))
}

func (m *Metrics) RecordSyncDuration(ctx context.Context, duration time.Duration) {
	m.SyncDuration.Record(ctx, duration.Seconds())
}

func (m *Metrics) RecordSyncRows(ctx context.Context, step, entity, outcome string, count int64) {
	m.SyncRows.Record(ctx, count, metric.WithAttributes(
		attribute.String("step", step),
		attribute.String("entity", entity),
		attribute.String("outcome", outcome),
	))
}

func (m *Metrics) RecordCatalogRows(ctx context.Context, table, state string, count int) {
	m.CatalogRows.Record(ctx, int64(count), metric.WithAttributes(
		attribute.String("table", table),
		attribute.String("state", state),
	))
}

func (m *Metrics) RegisterDbPoolGauges(pool *pgxpool.Pool) error {
	meter := otel.GetMeterProvider().Meter(meterName)
	_, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		stat := pool.Stat()
		o.ObserveInt64(m.DbPoolAcquiredConns, int64(stat.AcquiredConns()))
		o.ObserveInt64(m.DbPoolIdleConns, int64(stat.IdleConns()))
		o.ObserveInt64(m.DbPoolMaxConns, int64(stat.MaxConns()))
		o.ObserveInt64(m.DbPoolAcquireCount, stat.AcquireCount())
		o.ObserveInt64(m.DbPoolCanceledAcquireCount, stat.CanceledAcquireCount())
		return nil
	},
		m.DbPoolAcquiredConns,
		m.DbPoolIdleConns,
		m.DbPoolMaxConns,
		m.DbPoolAcquireCount,
		m.DbPoolCanceledAcquireCount,
	)
	return err
}
