package agenttools

import (
	"strings"

	"baton/internal/backlog"
	"baton/internal/mcpserver"
	"baton/internal/plugins"
)

// TagFromPlugin marks a task a plugin's trigger proposed.
const TagFromPlugin = "from-plugin"

// PluginTask is the item a plugin's task is filed as: a stranger's words, so the title is cleaned, the text
// quoted, and nothing starts it but the owner. It takes any task: one odd title must not stop the ones after it.
func PluginTask(plugin string, t plugins.Task) backlog.Item {
	title := backlog.CleanTitle(t.Title, maxTitle)
	if title == "" {
		title = "Task from the plugin " + plugin
	}
	it, _ := mcpserver.NewTaskItem(title, "", "", 0) // fails only for an empty title, a size or a priority
	it.Owner = "agent"
	it.Tags = append([]string{backlog.TagHeld, TagFromPlugin}, riskTags(t.Title, t.Text)...)
	lines := append([]string{t.Key}, strings.Split(t.Text, "\n")...)
	it.Body = append(backlog.QuoteBody(lines, maxBodyLines, maxBodyRunes), "Proposed by the plugin "+plugin+".")
	return it
}
