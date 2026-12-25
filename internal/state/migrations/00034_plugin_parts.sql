-- +goose Up
-- Plugins, stage 2 (T-114): triggers that propose tasks and channels that carry Baton's messages.
ALTER TABLE plugins ADD COLUMN source_path TEXT NOT NULL DEFAULT '';
-- the owner's ticks for the two parts; like the tools' they count only while the approved digest is the current one
ALTER TABLE plugins ADD COLUMN allow_channel INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plugins ADD COLUMN allow_trigger INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plugins ADD COLUMN channel_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plugins ADD COLUMN channel_error TEXT NOT NULL DEFAULT '';
CREATE TABLE plugin_settings (
  plugin_id INTEGER NOT NULL REFERENCES plugins (id) ON DELETE CASCADE,
  -- '' for a setting of the whole plugin
  project_id TEXT NOT NULL DEFAULT '',
  name TEXT NOT NULL,
  value TEXT NOT NULL,
  PRIMARY KEY (plugin_id, project_id, name)
);
CREATE TABLE plugin_triggers (
  plugin_id INTEGER NOT NULL REFERENCES plugins (id) ON DELETE CASCADE,
  project_id TEXT NOT NULL,
  last_run INTEGER NOT NULL,
  error TEXT NOT NULL DEFAULT '',
  fails INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (plugin_id, project_id)
);
-- what a trigger proposed and Baton filed: each key once per project. By the plugin's name, not its row: a new
-- version is installed anew and must not file everything again.
CREATE TABLE plugin_filed (
  plugin TEXT NOT NULL,
  project_id TEXT NOT NULL,
  key TEXT NOT NULL,
  item_id TEXT NOT NULL,
  filed_at INTEGER NOT NULL,
  seen_at INTEGER NOT NULL,
  PRIMARY KEY (plugin, project_id, key)
);

-- +goose Down
DROP TABLE plugin_filed;
DROP TABLE plugin_triggers;
DROP TABLE plugin_settings;
ALTER TABLE plugins DROP COLUMN channel_error;
ALTER TABLE plugins DROP COLUMN channel_at;
ALTER TABLE plugins DROP COLUMN allow_trigger;
ALTER TABLE plugins DROP COLUMN allow_channel;
ALTER TABLE plugins DROP COLUMN source_path;
