package plugins

import (
	"errors"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

// Listed is one entry of the public list (plugins/index.toml): what the owner would otherwise type to add it.
type Listed struct {
	Name        string `toml:"name" json:"name"`
	Description string `toml:"description" json:"description"`
	// Offers says what kind of plugin it is; the permission screen shows what it really holds.
	Offers  []string          `toml:"offers" json:"offers"`
	Kind    string            `toml:"kind" json:"kind"`
	Ref     string            `toml:"ref" json:"ref"`
	Version string            `toml:"version" json:"version,omitempty"`
	Path    string            `toml:"path" json:"path,omitempty"`
	Hosts   []string          `toml:"hosts" json:"hosts,omitempty"`
	Keys    []string          `toml:"keys" json:"keys,omitempty"`
	Args    []string          `toml:"args" json:"args,omitempty"`
	Headers map[string]string `toml:"headers" json:"headers,omitempty"`
}

var offers = []string{"tools", "tasks", "notifications", "skills", "routines"}

// Source is where the entry points to.
func (l Listed) Source() Source {
	return Source{Kind: l.Kind, Ref: l.Ref, Version: l.Version, Path: l.Path}
}

// Manifest is what Baton writes for an entry that is no git repository.
func (l Listed) Manifest() Manifest {
	m := Manifest{Name: l.Name, Description: l.Description, Network: Network{Hosts: l.Hosts}, MCP: []MCPServer{{Headers: l.Headers, Command: l.Args}}}
	for _, k := range l.Keys {
		m.Secrets = append(m.Secrets, Secret{Name: k})
	}
	return m
}

// ParseIndex reads and checks the public list: every entry must be one the Add form would take.
func ParseIndex(b []byte) ([]Listed, error) {
	var f struct {
		Plugins []Listed `toml:"plugin"`
	}
	md, err := toml.Decode(string(b), &f)
	if err != nil {
		return nil, err
	}
	if un := md.Undecoded(); len(un) > 0 {
		return nil, fmt.Errorf("unknown key %q", un[0].String())
	}
	for i, l := range f.Plugins {
		if err := l.check(); err != nil {
			return nil, fmt.Errorf("%q: %w", l.Name, err)
		}
		if i > 0 && f.Plugins[i-1].Name >= l.Name {
			return nil, fmt.Errorf("%q: entries are sorted by name and each name is there once", l.Name)
		}
	}
	return f.Plugins, nil
}

func (l Listed) check() error {
	if len(l.Name) < 2 || len(l.Name) > 31 || !nameRe.MatchString(l.Name) {
		return errors.New("name: want 2 to 31 small letters, digits and single dashes")
	}
	if l.Description == "" || !oneLine(l.Description) || utf8.RuneCountInString(l.Description) > 160 {
		return errors.New("description: want one line of at most 160 characters")
	}
	if len(l.Offers) == 0 || slices.ContainsFunc(l.Offers, func(o string) bool { return !slices.Contains(offers, o) }) {
		return fmt.Errorf("offers: want some of %v", offers)
	}
	if l.Kind == KindGit {
		if len(l.Hosts)+len(l.Keys)+len(l.Args)+len(l.Headers) > 0 {
			return errors.New("a git plugin says itself which hosts, keys and arguments it has")
		}
		return l.Source().Validate()
	}
	if l.Kind == KindURL && len(l.Hosts)+len(l.Args) > 0 {
		return errors.New("an address has no hosts or args")
	}
	_, err := Wrap(l.Source(), l.Manifest())
	return err
}
