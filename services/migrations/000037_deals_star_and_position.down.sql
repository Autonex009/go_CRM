DROP INDEX IF EXISTS idx_deals_stage_priority_position;

ALTER TABLE deals
    DROP COLUMN IF EXISTS position,
    DROP COLUMN IF EXISTS is_starred;
