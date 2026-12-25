-- Whose the task is now (GitLab assignees, '?' = not read yet), the developer's «важная» mark, and when the linked
-- MRs were last read (they are re-read in the background to notice a merge).
ALTER TABLE issues ADD COLUMN assignees TEXT NOT NULL DEFAULT '?';
ALTER TABLE issues ADD COLUMN important INTEGER NOT NULL DEFAULT 0;
ALTER TABLE issues ADD COLUMN links_synced_at TEXT NOT NULL DEFAULT '';
