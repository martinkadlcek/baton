-- +goose Up
-- Plugins (T-114): separate programs whose MCP tools agents may call. Keys are never here (credentials store).
CREATE TABLE plugins (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  source_kind TEXT NOT NULL,
  source_ref TEXT NOT NULL,
  source_version TEXT NOT NULL DEFAULT '',
  manifest TEXT NOT NULL,
  -- slot 1..16 of a plugin that is a program, NULL for an address
  slot INTEGER UNIQUE,
  is_on INTEGER NOT NULL DEFAULT 0,
  -- digest of what is offered now, and of what the owner approved ('' = nothing)
  digest TEXT NOT NULL,
  approved_digest TEXT NOT NULL DEFAULT '',
  approved_by TEXT NOT NULL DEFAULT '',
  approved_at INTEGER NOT NULL DEFAULT 0,
  -- why Baton stopped it itself ('' = it did not)
  problem TEXT NOT NULL DEFAULT '',
  created INTEGER NOT NULL,
  created_by TEXT NOT NULL
);
CREATE TABLE plugin_tools (
  plugin_id INTEGER NOT NULL REFERENCES plugins (id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  agent_name TEXT NOT NULL,
  description TEXT NOT NULL,
  schema TEXT NOT NULL,
  -- the plugin's own claim
  read_only INTEGER NOT NULL DEFAULT 0,
  allowed INTEGER NOT NULL DEFAULT 0,
  -- what the owner saw when he last approved ('' = never)
  approved_text TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (plugin_id, name)
);
CREATE UNIQUE INDEX plugin_tools_agent_name ON plugin_tools (agent_name);
CREATE TABLE plugin_projects (
  plugin_id INTEGER NOT NULL REFERENCES plugins (id) ON DELETE CASCADE,
  project_id TEXT NOT NULL,
  allowed_by TEXT NOT NULL,
  allowed_at INTEGER NOT NULL,
  PRIMARY KEY (plugin_id, project_id)
);

-- +goose Down
DROP TABLE plugin_projects;
DROP TABLE plugin_tools;
DROP TABLE plugins;
