ALTER TABLE deals
    ADD COLUMN IF NOT EXISTS is_starred BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS position DOUBLE PRECISION NOT NULL DEFAULT 0;

WITH ranked AS (
    SELECT id,
           (row_number() OVER (PARTITION BY stage ORDER BY created_at, id) * 1000.0)::double precision AS pos
      FROM deals
)
UPDATE deals d
   SET position = ranked.pos
  FROM ranked
 WHERE d.id = ranked.id
   AND d.position = 0;

CREATE INDEX IF NOT EXISTS idx_deals_stage_priority_position
    ON deals (stage, is_starred DESC, position ASC, created_at ASC, id ASC)
    WHERE deleted_at IS NULL;
