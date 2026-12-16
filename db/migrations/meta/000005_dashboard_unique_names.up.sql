-- Dashboard names are unique, ignoring ASCII case: the name is how a person
-- tells dashboards apart, and import needs "this name is taken" to mean one
-- thing. Existing duplicates are renamed first: every dashboard after the
-- oldest of its name gets " (2)", " (3)"...
WITH ranked AS (
    SELECT id, ROW_NUMBER() OVER (PARTITION BY name COLLATE NOCASE ORDER BY id) AS rn
    FROM dashboards
)
UPDATE dashboards
SET name = substr(name, 1, 90) || ' (' || (SELECT rn FROM ranked WHERE ranked.id = dashboards.id) || ')'
WHERE id IN (SELECT id FROM ranked WHERE rn > 1);

-- a new name can itself be taken ("Errors (2)" already existed): those few
-- get their id, which nothing else can share
WITH ranked AS (
    SELECT id, ROW_NUMBER() OVER (PARTITION BY name COLLATE NOCASE ORDER BY id) AS rn
    FROM dashboards
)
UPDATE dashboards
SET name = substr(name, 1, 80) || ' #' || id
WHERE id IN (SELECT id FROM ranked WHERE rn > 1);

CREATE UNIQUE INDEX dashboards_name_unique ON dashboards(name COLLATE NOCASE);
