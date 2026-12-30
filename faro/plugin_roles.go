package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/flanksource/commons-db/plugin"
	"github.com/flanksource/commons-db/plugin/datasource"

	"github.com/flanksource/incident-commander/clientcmd/mccontext"
)

// A link to faro of one of these names on $PATH adds Mission Control to the
// programs that look for plugins, such as query and gavel.
const (
	dataSourceRole = "datasource-faro"
	connectionRole = "connection-faro"
)

// connectionType is the type of a saved context as a connection.
const connectionType = "faro"

// servePlugin serves the plugin that program is the name of, and is false when
// it is the name of none.
func servePlugin(ctx context.Context, program string) (bool, error) {
	var serve func() error
	switch strings.TrimSuffix(filepath.Base(program), ".exe") {
	case dataSourceRole:
		serve = func() error { return datasource.Serve(ctx, &missionControlSource{reading: make(chan struct{}, 1)}) }
	case connectionRole:
		serve = func() error { return plugin.Serve(ctx, connectionHandler) }
	default:
		return false, nil
	}
	// Messages that tell the user what to run name the program after os.Args[0].
	os.Args[0] = "faro"
	return true, serve()
}

// savedServers are the saved contexts that name a server, by name.
func savedServers() ([]mccontext.MCContext, error) {
	config, err := mccontext.LoadConfig()
	if err != nil {
		return nil, err
	}
	servers := slices.DeleteFunc(slices.Clone(config.Contexts), func(c mccontext.MCContext) bool { return c.Server == "" })
	slices.SortFunc(servers, func(a, b mccontext.MCContext) int { return strings.Compare(a.Name, b.Name) })
	return servers, nil
}

func savedServer(name string) (mccontext.MCContext, error) {
	servers, err := savedServers()
	if err != nil {
		return mccontext.MCContext{}, err
	}
	names := make([]string, 0, len(servers))
	for _, server := range servers {
		if server.Name == name {
			return server, nil
		}
		names = append(names, server.Name)
	}
	return mccontext.MCContext{}, plugin.Refuse(plugin.ReasonNotFound, "faro has no saved context %q (there are: %s)", name, strings.Join(names, ", "))
}
