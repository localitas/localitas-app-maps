-- Migration: basemap_regions
-- Created: 2026-12-31T07:46:10Z

-- A region of the basemap a family keeps: the box and zooms cut from a
-- Protomaps build, the build, and the managed file it was stored as, held
-- by ID. status is installing, installed or failed; the newest installed
-- one is the map's.
CREATE TABLE IF NOT EXISTS basemap_regions (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    min_lon REAL NOT NULL,
    min_lat REAL NOT NULL,
    max_lon REAL NOT NULL,
    max_lat REAL NOT NULL,
    min_zoom INTEGER NOT NULL,
    max_zoom INTEGER NOT NULL,
    source_url TEXT NOT NULL,
    status TEXT NOT NULL,
    bytes_done INTEGER NOT NULL DEFAULT 0,
    bytes_total INTEGER NOT NULL DEFAULT 0,
    file_id TEXT NOT NULL DEFAULT '',
    file_size INTEGER NOT NULL DEFAULT 0,
    file_hash TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_basemap_regions_status ON basemap_regions(status, updated_at);
