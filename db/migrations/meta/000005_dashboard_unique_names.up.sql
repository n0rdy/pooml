-- Dashboard names are unique, ignoring ASCII case: the name is how a person
-- tells dashboards apart, and import needs "this name is taken" to mean one
-- thing. Existing duplicates are renamed BEFORE this runs, in Go
-- (db/migrate_names.go): that needs a loop and byte-aware trimming.
CREATE UNIQUE INDEX dashboards_name_unique ON dashboards(name COLLATE NOCASE);
