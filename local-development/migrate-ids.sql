-- ============================================================
-- One-time, local: make every catalog row's id equal to its source_id.
--
-- The catalog was loaded with identity ids of our own. Ids are now set from the provider's id when a
-- row is inserted (see init.sql), so the same title has the same id in every database. This script
-- renumbers the rows already loaded. It calls no API and re-imports nothing.
--
--   psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f local-development/migrate-ids.sql
--
-- Everything runs in one transaction: a failure leaves the database exactly as it was. Take a dump
-- of the catalog tables first if you want a way back after it commits.
-- ============================================================

\set ON_ERROR_STOP on

begin;

do $$ begin
    if not exists (
        select 1 from pg_attribute
        where attrelid = 'movies'::regclass and attname = 'id' and attidentity <> ''
    ) then
        raise exception 'movies.id is not an identity column: this database is already migrated';
    end if;
end $$;

-- Seasons and episodes whose series was deleted (a 404 at the provider) are unreachable, and would
-- otherwise keep pointing at an id that is about to mean a different series.
delete from episodes e where not exists (select 1 from series s where s.id = e.series_id);
delete from seasons  n where not exists (select 1 from series s where s.id = n.series_id);
update movies m set collection_id = null
where m.collection_id is not null and not exists (select 1 from collections c where c.id = m.collection_id);

-- Local user rows hold our old ids. Two passes through negative values, so a new id can never
-- collide with another row's old one under the (user, type, id) unique constraints.
update watchlist_item w set media_id = -m.source_id from movies m where w.media_type = 'movie'  and m.id = w.media_id;
update watchlist_item w set media_id = -s.source_id from series s where w.media_type = 'series' and s.id = w.media_id;
update watchlist_item set media_id = -media_id where media_id < 0;

update watch_event e set series_id = s.source_id from series s where e.series_id is not null and s.id = e.series_id;
update watch_event e set media_id = -m.source_id  from movies m    where e.media_type = 'movie'   and m.id  = e.media_id;
update watch_event e set media_id = -s.source_id  from series s    where e.media_type = 'series'  and s.id  = e.media_id;
update watch_event e set media_id = -n.source_id  from seasons n   where e.media_type = 'season'  and n.id  = e.media_id;
update watch_event e set media_id = -ep.source_id from episodes ep where e.media_type = 'episode' and ep.id = e.media_id;
update watch_event set media_id = -media_id where media_id < 0;

update user_achievement a set earned_via_media_id = m.source_id from movies m
where a.earned_via_media_type = 'movie' and m.id = a.earned_via_media_id;
update user_achievement a set earned_via_media_id = s.source_id from series s
where a.earned_via_media_type = 'series' and s.id = a.earned_via_media_id;

-- Parents are still on their old ids here, so each child can find its parent's source_id.
update movies m set collection_id = c.source_id from collections c where c.id = m.collection_id;

-- The text-search indexes are rebuilt after the rewrite; maintaining them row by row is far slower.
drop index if exists idx_movies_search, idx_movies_title_trgm,
                     idx_series_search, idx_series_name_trgm,
                     idx_people_search, idx_people_name_trgm;

alter table movies      alter column id drop identity, drop constraint movies_pkey;
alter table series      alter column id drop identity, drop constraint series_pkey;
alter table seasons     alter column id drop identity, drop constraint seasons_pkey;
alter table episodes    alter column id drop identity, drop constraint episodes_pkey;
alter table collections alter column id drop identity, drop constraint collections_pkey;
alter table people      alter column id drop identity, drop constraint people_pkey;

-- Seasons and episodes first: each reads its series' old id to find the series' source_id.
update seasons n set id = n.source_id, series_id = s.source_id from series s where s.id = n.series_id;
update episodes e set id = e.source_id, series_id = s.source_id from series s where s.id = e.series_id;

update movies      set id = source_id;
update series      set id = source_id;
update collections set id = source_id;
update people      set id = source_id;

alter table movies      add primary key (id);
alter table series      add primary key (id);
alter table seasons     add primary key (id);
alter table episodes    add primary key (id);
alter table collections add primary key (id);
alter table people      add primary key (id);

create index idx_movies_search     on movies using gin (search_vector);
create index idx_movies_title_trgm on movies using gin (title gin_trgm_ops);
create index idx_series_search     on series using gin (search_vector);
create index idx_series_name_trgm  on series using gin (name gin_trgm_ops);
create index idx_people_search     on people using gin (search_vector);
create index idx_people_name_trgm  on people using gin (name gin_trgm_ops);

-- Every count in the first column must be 0.
select 'movies' as tbl, count(*) filter (where id <> source_id) as mismatched, count(*) as total from movies
union all select 'series',      count(*) filter (where id <> source_id), count(*) from series
union all select 'seasons',     count(*) filter (where id <> source_id), count(*) from seasons
union all select 'episodes',    count(*) filter (where id <> source_id), count(*) from episodes
union all select 'collections', count(*) filter (where id <> source_id), count(*) from collections
union all select 'people',      count(*) filter (where id <> source_id), count(*) from people;

select 'seasons without a series' as orphan_check, count(*) from seasons n
where not exists (select 1 from series s where s.id = n.series_id)
union all select 'episodes without a series', count(*) from episodes e
where not exists (select 1 from series s where s.id = e.series_id)
union all select 'movies with a missing collection', count(*) from movies m
where m.collection_id is not null and not exists (select 1 from collections c where c.id = m.collection_id);

-- Fight Club, The Dark Knight, Breaking Bad: the slug now leads with the provider's id.
select 'movie' as kind, id, slug from movies where source_id in (550, 155)
union all select 'series', id, slug from series where source_id = 1396;

commit;

-- The rewrite leaves every table at about twice its size until it is compacted. Optional, slow,
-- and takes an exclusive lock per table; a dump and restore achieves the same.
-- vacuum (full, analyze) movies; vacuum (full, analyze) series; vacuum (full, analyze) seasons;
-- vacuum (full, analyze) episodes; vacuum (full, analyze) collections; vacuum (full, analyze) people;
analyze movies; analyze series; analyze seasons; analyze episodes; analyze collections; analyze people;
