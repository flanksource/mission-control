package main

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/flanksource/clicky/jsonrpc"
	"github.com/flanksource/commons-db/plugin"

	"github.com/flanksource/incident-commander/clientcmd/mccontext"
)

// connectionProtocol is declared by commons-db's connection/plugin package,
// whose types would bring the whole of commons-db here. These are the parts of
// it that a type with no credential to give needs.
const connectionProtocol = "flanksource.connections/v1"

type connectionEntry struct {
	Ref   string `json:"ref"`
	Name  string `json:"name"`
	Type  string `json:"type"`
	Label string `json:"label,omitempty"`
	URL   string `json:"url,omitempty"`
}

func connectionHandler(plugin.Notify) jsonrpc.Handler {
	logins := &signIns{pending: map[string]*signIn{}}
	return func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if answer, err, asked := logins.answer(ctx, method, params); asked {
			return answer, plugin.ToRPC(err)
		}
		answer, err := answerConnection(method, params)
		return answer, plugin.ToRPC(err)
	}
}

func answerConnection(method string, params json.RawMessage) (any, error) {
	type reference struct {
		Ref string `json:"ref"`
	}
	switch method {
	case plugin.MethodInitialize:
		return map[string]any{
			"protocol": connectionProtocol, "version": currentBuildInfo().String(),
			"type": connectionType, "label": "Mission Control", "icon": "mission-control",
			"capabilities": []string{"signin"},
		}, nil
	case "connections/list":
		return plugin.With(params, listConnections)
	case "connections/describe":
		return plugin.With(params, func(request reference) (any, error) {
			server, err := referredServer(request.Ref)
			return entryOf(server), err
		})
	case "connections/resolve":
		return plugin.With(params, func(request reference) (any, error) {
			server, err := referredServer(request.Ref)
			// No token: whoever reads through the context asks faro, which has the login.
			return map[string]any{"connection": map[string]any{"type": connectionType, "url": map[string]any{"value": server.Server}}}, err
		})
	}
	return nil, plugin.Refuse(plugin.ReasonUnsupported, "faro connections do not support %s", method)
}

type listConnectionsRequest struct {
	// Type asks for connections with a child of that type, and these have none.
	Type string `json:"type"`
	Text string `json:"text"`
}

func listConnections(request listConnectionsRequest) (any, error) {
	servers, err := savedServers()
	if err != nil {
		return nil, err
	}
	entries := []connectionEntry{}
	text := strings.ToLower(request.Text)
	for _, server := range servers {
		if request.Type == "" && strings.Contains(strings.ToLower(server.Name+" "+server.Server), text) {
			entries = append(entries, entryOf(server))
		}
	}
	return map[string]any{"items": entries}, nil
}

func entryOf(server mccontext.MCContext) connectionEntry {
	return connectionEntry{Ref: "connection://" + connectionType + "/" + server.Name, Name: server.Name, Type: connectionType, Label: server.Server, URL: server.Server}
}

func referredServer(ref string) (mccontext.MCContext, error) {
	name, ok := strings.CutPrefix(ref, "connection://"+connectionType+"/")
	if !ok {
		return mccontext.MCContext{}, plugin.Refuse(plugin.ReasonNotFound, "%q is not a connection://%s/<context> reference", ref, connectionType)
	}
	return savedServer(name)
}
