// Package pluginlist holds the public list of plugins (index.toml), built into Baton so that showing it asks nobody.
package pluginlist

import _ "embed"

// Index is index.toml.
//
//go:embed index.toml
var Index []byte
