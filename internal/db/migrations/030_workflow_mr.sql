-- The process ends with a draft MR (docs/WORKFLOW.md): its link, and the developer's «без MR» ('none').
ALTER TABLE workflows ADD COLUMN mr_url TEXT NOT NULL DEFAULT '';
ALTER TABLE workflows ADD COLUMN mr_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE workflows ADD COLUMN mr_note TEXT NOT NULL DEFAULT '';
