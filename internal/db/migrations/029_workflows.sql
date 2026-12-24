-- The autonomous process of a task (docs/WORKFLOW.md): plan → implement → review → test → summary.
-- The work of a stage is an ordinary run; these tables hold what the dashboard decides around the runs.
CREATE TABLE IF NOT EXISTS workflows (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    issue_id INTEGER NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    status TEXT NOT NULL,                      -- running | paused | blocked | done | cancelled
    stage TEXT NOT NULL,                       -- plan | implement | review | test | done
    cause TEXT NOT NULL DEFAULT '',            -- why the current stage runs: start | next | review | test | requirements | replan | rework | context | plan | restart
    cause_note TEXT NOT NULL DEFAULT '',
    agent TEXT NOT NULL DEFAULT '',            -- runner selector, e.g. claude:opus
    branch TEXT NOT NULL DEFAULT '',
    skip_test INTEGER NOT NULL DEFAULT 0,
    rounds INTEGER NOT NULL DEFAULT 0,         -- returns to the implementation since the developer last stepped in
    replans INTEGER NOT NULL DEFAULT 0,
    failures INTEGER NOT NULL DEFAULT 0,       -- failed attempts of the current stage in a row
    next_at TEXT NOT NULL DEFAULT '',          -- do not start the stage before this time (retry delay)
    reason TEXT NOT NULL DEFAULT '',           -- why it is blocked (code)
    note TEXT NOT NULL DEFAULT '',             -- the same for people, or what a running process waits for
    review_from INTEGER NOT NULL DEFAULT 0,    -- review steps up to this id are not a base for an incremental review
    requirements_hash TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    finished_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS workflows_issue ON workflows (issue_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS workflows_open ON workflows (issue_id) WHERE status IN ('running', 'paused', 'blocked');

CREATE TABLE IF NOT EXISTS workflow_steps (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    workflow_id INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    stage TEXT NOT NULL,
    cause TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'open',       -- open | passed | returned | failed | interrupted | stale | skipped
    note TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',         -- the branch head the result is about
    created_at TEXT NOT NULL,
    finished_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS workflow_steps_workflow ON workflow_steps (workflow_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS workflow_steps_open ON workflow_steps (workflow_id) WHERE status = 'open';

-- One run per step, ever: a repeated event cannot start a stage twice.
ALTER TABLE runs ADD COLUMN workflow_step_id INTEGER REFERENCES workflow_steps(id) ON DELETE SET NULL;
CREATE UNIQUE INDEX IF NOT EXISTS runs_workflow_step ON runs (workflow_step_id) WHERE workflow_step_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS workflow_plans (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    workflow_id INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    version INTEGER NOT NULL,
    body TEXT NOT NULL,
    author TEXT NOT NULL,                      -- agent | user
    reason TEXT NOT NULL DEFAULT '',
    run_id INTEGER REFERENCES runs(id) ON DELETE SET NULL,
    created_at TEXT NOT NULL,
    UNIQUE (workflow_id, version)
);

CREATE TABLE IF NOT EXISTS workflow_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    workflow_id INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    at TEXT NOT NULL,
    kind TEXT NOT NULL,                        -- transition | decision | answer | context | plan | error | control
    actor TEXT NOT NULL,                       -- system | agent | user
    stage TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT '',
    run_id INTEGER REFERENCES runs(id) ON DELETE SET NULL
);
CREATE INDEX IF NOT EXISTS workflow_events_workflow ON workflow_events (workflow_id, id);

-- The agent process of a running run: after a crash of the dashboard it may still be alive and writing to the workspace.
ALTER TABLE runs ADD COLUMN agent_pid INTEGER NOT NULL DEFAULT 0;
