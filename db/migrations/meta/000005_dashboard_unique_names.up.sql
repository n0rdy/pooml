-- Dashboard names are unique, ignoring ASCII case: the name is how a person
-- tells dashboards apart, and import needs "this name is taken" to mean one
-- thing. Existing duplicates are renamed BEFORE this runs, in Go
-- (db/migrate_names.go): that needs a loop and byte-aware trimming.
-- IF NOT EXISTS so a hand repair can run this again: migrations have no
-- transaction, and a crash right after this leaves the index in place.
CREATE UNIQUE INDEX IF NOT EXISTS dashboards_name_unique ON dashboards(name COLLATE NOCASE);
