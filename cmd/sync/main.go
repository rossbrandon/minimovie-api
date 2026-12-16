package main

import (
	"context"
	"flag"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rossbrandon/minimovie-api/config"
	"github.com/rossbrandon/minimovie-api/internal/catalog"
	"github.com/rossbrandon/minimovie-api/internal/metrics"
	"github.com/rossbrandon/minimovie-api/internal/store"
	"github.com/rossbrandon/minimovie-api/internal/tmdb"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

const (
	stepChanges = "changes"
	stepRefresh = "refresh"
	stepHydrate = "hydrate"
	stepPurge   = "purge"
	stepStats   = "stats"

	// allEntities labels a step that succeeds or fails as a whole.
	allEntities = "all"

	metricsFlushTimeout = 10 * time.Second
)

var entities = []catalog.Entity{catalog.EntityMovie, catalog.EntitySeries, catalog.EntityPerson}

type job struct {
	svc       *catalog.Service
	jobs      *store.SyncJobStore
	purgeable []store.Purgeable
	failed    bool
}

func main() {
	zerolog.TimeFieldFormat = zerolog.TimeFormatUnix

	overrideStart, overrideEnd := parseDateFlags()

	cfg, err := config.Load()
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to load config")
	}
	if level, err := zerolog.ParseLevel(cfg.LogLevel); err == nil {
		zerolog.SetGlobalLevel(level)
	}

	ctx := context.Background()
	start := time.Now()

	metricsShutdown, err := metrics.Init(ctx, metrics.Config{Enabled: cfg.OTelEnabled})
	if err != nil {
		log.Warn().Err(err).Msg("Failed to initialize metrics, continuing without")
		metricsShutdown = func(context.Context) error { return nil }
	}

	pool, err := store.NewPool(ctx, cfg.DatabaseURL, store.PoolConfig{
		MaxConns: cfg.DbMaxConns,
		MinConns: cfg.DbMinConns,
	})
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to connect to database")
	}
	defer pool.Close()

	j := newJob(pool, cfg)
	for _, entity := range entities {
		j.syncChanges(ctx, entity, overrideStart, overrideEnd)
	}
	j.refresh(ctx)
	j.hydrateNew(ctx, cfg.SyncHydrateBudget)
	j.purge(ctx)
	j.logStats(ctx)

	metrics.M.RecordSyncDuration(ctx, time.Since(start))
	flushMetrics(ctx, metricsShutdown)

	if j.failed {
		log.Error().Msg("Sync job completed with errors")
		pool.Close()
		os.Exit(1)
	}
	log.Info().Msg("Sync job completed successfully")
}

// flushMetrics sends the run's last readings; the process exits before the next periodic export.
func flushMetrics(ctx context.Context, shutdown func(context.Context) error) {
	ctx, cancel := context.WithTimeout(ctx, metricsFlushTimeout)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		log.Warn().Err(err).Msg("could not send the final metrics")
	}
}

func newJob(pool *pgxpool.Pool, cfg *config.Config) *job {
	movies := store.NewMovieStore(pool)
	series := store.NewSeriesStore(pool)
	seasons := store.NewSeasonStore(pool)
	episodes := store.NewEpisodeStore(pool)
	people := store.NewPersonStore(pool)
	collections := store.NewCollectionStore(pool)
	svc := catalog.New(catalog.Deps{
		Pool:        pool,
		Movies:      movies,
		Series:      series,
		Seasons:     seasons,
		Episodes:    episodes,
		People:      people,
		Collections: collections,
		TMDB: tmdb.NewClient(tmdb.Config{
			BaseURL:     cfg.TmdbBaseUrl,
			Timeout:     cfg.TmdbTimeout,
			AccessToken: cfg.TmdbAccessToken,
			RateLimit:   cfg.TmdbRateLimit,
		}),
	})
	return &job{
		svc:  svc,
		jobs: store.NewSyncJobStore(pool),
		purgeable: []store.Purgeable{
			movies, series, seasons, episodes, collections, people,
			store.NewSessionStore(pool),
			store.NewAuthCodeStore(pool, nil),
			store.NewNotificationSeenStore(pool),
		},
	}
}

// syncChanges runs one entity's changes window as a sync job, so a finished run becomes the next
// run's starting point and a failed one is retried from the same place.
func (j *job) syncChanges(ctx context.Context, entity catalog.Entity, start, end string) {
	var err error
	if start == "" {
		if start, end, err = j.svc.ChangeWindow(ctx, j.jobs, entity); err != nil {
			j.fail(err, entity, "could not resolve the changes window")
			return
		}
	}
	run, err := j.jobs.StartJob(ctx, entity.SyncJobType(), start, end)
	if err != nil {
		j.fail(err, entity, "could not start the sync job")
		return
	}
	changed, marked, err := j.svc.SyncChanges(ctx, entity, start, end)
	if err != nil {
		if failErr := j.jobs.FailJob(ctx, run.ID, err.Error()); failErr != nil {
			log.Error().Err(failErr).Msg("could not record the failed sync job")
		}
		j.fail(err, entity, "changes sync failed")
		return
	}
	if err := j.jobs.CompleteJob(ctx, run.ID, changed, nil, marked); err != nil {
		j.fail(err, entity, "could not record the completed sync job")
		return
	}
	log.Info().Str("entity", entity.String()).Str("start", start).Str("end", end).
		Int("changed", changed).Int64("flagged", marked).Msg("changes flagged")
	metrics.M.RecordSyncRows(ctx, stepChanges, entity.String(), "changed", int64(changed))
	metrics.M.RecordSyncRows(ctx, stepChanges, entity.String(), "flagged", marked)
	metrics.M.RecordSyncSuccess(ctx, stepChanges, entity.String())
}

// refresh refetches every row the changes feed flagged and every row nearing the six-month cap.
func (j *job) refresh(ctx context.Context) {
	for _, entity := range entities {
		_, err := j.hydrate(ctx, stepRefresh, catalog.HydrateOptions{
			Entity:  entity,
			Classes: []store.WorkClass{store.WorkStale, store.WorkExpiring},
		})
		if err == nil {
			metrics.M.RecordSyncSuccess(ctx, stepRefresh, entity.String())
		}
	}
}

// hydrateNew spends the budget on the most popular skeletons, table by table. It reports success once
// for the step: a table the budget never reached has not failed.
func (j *job) hydrateNew(ctx context.Context, budget int) {
	remaining := budget
	ok := true
	for _, entity := range entities {
		if remaining <= 0 {
			break
		}
		stats, err := j.hydrate(ctx, stepHydrate, catalog.HydrateOptions{
			Entity:        entity,
			Budget:        remaining,
			Classes:       []store.WorkClass{store.WorkUnhydrated},
			MinPopularity: store.MinHydratePopularity,
		})
		remaining -= stats.Attempted
		ok = ok && err == nil
	}
	if ok {
		metrics.M.RecordSyncSuccess(ctx, stepHydrate, allEntities)
	}
}

// hydrate runs one hydration and logs its summary; a run that trips the failure streak is an error
// for the job but does not stop the steps after it.
func (j *job) hydrate(ctx context.Context, step string, opts catalog.HydrateOptions) (catalog.HydrateStats, error) {
	opts.OnRow = func(r catalog.RowResult) {
		if r.Outcome == catalog.OutcomeFailed {
			log.Warn().Err(r.Err).Str("entity", opts.Entity.String()).Int("source_id", r.SourceID).Msg("row failed")
		}
	}
	stats, err := j.svc.Hydrate(ctx, opts)
	if err != nil {
		j.fail(err, opts.Entity, "hydration stopped")
	}
	log.Info().Str("entity", opts.Entity.String()).Int("attempted", stats.Attempted).Int("ok", stats.OK).
		Int("gone", stats.Gone).Int("failed", stats.Failed).Int("people_fetched", stats.PeopleFetched).
		Msg("hydration finished")
	entity := opts.Entity.String()
	metrics.M.RecordSyncRows(ctx, step, entity, "ok", int64(stats.OK))
	metrics.M.RecordSyncRows(ctx, step, entity, "gone", int64(stats.Gone))
	metrics.M.RecordSyncRows(ctx, step, entity, "failed", int64(stats.Failed))
	return stats, err
}

func (j *job) purge(ctx context.Context) {
	ok := true
	for _, table := range j.purgeable {
		count, err := table.DeleteExpired(ctx)
		if err != nil {
			log.Error().Err(err).Str("table", table.TableName()).Msg("purge failed")
			j.failed = true
			ok = false
			continue
		}
		log.Info().Str("table", table.TableName()).Int64("rows_purged", count).Msg("purged expired rows")
	}
	if ok {
		metrics.M.RecordSyncSuccess(ctx, stepPurge, allEntities)
	}
}

func (j *job) logStats(ctx context.Context) {
	all, err := j.svc.Stats(ctx)
	if err != nil {
		log.Error().Err(err).Msg("stats failed")
		j.failed = true
		return
	}
	for _, st := range all {
		log.Info().Str("table", st.Table).Int("rows", st.Rows).Int("hydrated", st.Hydrated).
			Int("stale", st.Stale).Int("expiring", st.Expiring).Int("oldest_days", st.OldestDays).Msg("table stats")
		metrics.M.RecordCatalogRows(ctx, st.Table, "total", st.Rows)
		metrics.M.RecordCatalogRows(ctx, st.Table, "hydrated", st.Hydrated)
		metrics.M.RecordCatalogRows(ctx, st.Table, "stale", st.Stale)
		metrics.M.RecordCatalogRows(ctx, st.Table, "expiring", st.Expiring)
	}
	metrics.M.RecordSyncSuccess(ctx, stepStats, allEntities)
}

func (j *job) fail(err error, entity catalog.Entity, msg string) {
	log.Error().Err(err).Str("entity", entity.String()).Msg(msg)
	j.failed = true
}

func parseDateFlags() (startDate, endDate string) {
	flag.StringVar(&startDate, "start", os.Getenv("SYNC_START_DATE"), "Start date override (YYYY-MM-DD)")
	flag.StringVar(&endDate, "end", os.Getenv("SYNC_END_DATE"), "End date override (YYYY-MM-DD)")
	flag.Parse()

	if (startDate == "") != (endDate == "") {
		log.Fatal().Msg("-start and -end go together")
	}
	if startDate != "" {
		if _, err := time.Parse(time.DateOnly, startDate); err != nil {
			log.Fatal().Str("start", startDate).Msg("Invalid start date format, expected YYYY-MM-DD")
		}
	}
	if endDate != "" {
		if _, err := time.Parse(time.DateOnly, endDate); err != nil {
			log.Fatal().Str("end", endDate).Msg("Invalid end date format, expected YYYY-MM-DD")
		}
	}
	if startDate != "" && endDate != "" && startDate > endDate {
		log.Fatal().
			Str("start", startDate).
			Str("end", endDate).
			Msg("Start date must not be after end date")
	}

	return startDate, endDate
}

func init() {
	output := zerolog.ConsoleWriter{Out: os.Stderr, TimeFormat: time.RFC3339}
	log.Logger = zerolog.New(output).With().Timestamp().Logger()
}
