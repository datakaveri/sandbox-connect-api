-- MAH-1411: carry the dataset (databank) ID from "Open in Sandbox" through the
-- booking to the notebook, where the worker exposes it as DATABANK_ID.
-- Safe to re-run. Apply before deploying the API, slot lifecycle and worker.
BEGIN;

ALTER TABLE bookings ADD COLUMN IF NOT EXISTS databank_id VARCHAR(128);
ALTER TABLE notebooks ADD COLUMN IF NOT EXISTS databank_id VARCHAR(128);

COMMIT;
