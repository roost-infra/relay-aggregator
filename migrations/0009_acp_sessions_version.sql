-- 0009_acp_sessions_version.sql
--
-- Forward-only upgrade for databases that already recorded 0008. Migrate skips
-- a version it has applied, so the upgrade that used to live at the bottom of
-- 0008 does not run again. This file is the one that runs next:
--
--   * add user_id when an older 0008 created the table without it
--   * add the fencing version used by SaveRecord
--   * replace a primary key that is not (org_id, user_id, session_id)
--
-- Existing rows keep their state. user_id defaults to '' and version to 1.
-- No column is dropped and no row is deleted.

ALTER TABLE acp_sessions ADD COLUMN IF NOT EXISTS user_id text NOT NULL DEFAULT '';
ALTER TABLE acp_sessions ADD COLUMN IF NOT EXISTS version bigint NOT NULL DEFAULT 1;

DO $$
DECLARE
    primary_key_name    text;
    primary_key_columns text;
BEGIN
    SELECT c.conname,
           array_to_string(array_agg(a.attname ORDER BY k.ordinality), ',')
      INTO primary_key_name, primary_key_columns
      FROM pg_constraint c
      CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, ordinality)
      JOIN pg_attribute a
        ON a.attrelid = c.conrelid AND a.attnum = k.attnum
     WHERE c.conrelid = 'acp_sessions'::regclass
       AND c.contype = 'p'
     GROUP BY c.conname;

    IF primary_key_columns IS DISTINCT FROM 'org_id,user_id,session_id' THEN
        IF primary_key_name IS NOT NULL THEN
            EXECUTE format('ALTER TABLE acp_sessions DROP CONSTRAINT %I', primary_key_name);
        END IF;
        EXECUTE 'ALTER TABLE acp_sessions ADD PRIMARY KEY (org_id, user_id, session_id)';
    END IF;
END $$;
