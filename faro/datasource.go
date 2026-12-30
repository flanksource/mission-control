package main

import (
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/flanksource/commons-db/plugin"
	"github.com/flanksource/commons-db/plugin/datasource"
	"github.com/flanksource/duty/models"

	"github.com/flanksource/incident-commander/clientcmd/mccontext"
	"github.com/flanksource/incident-commander/sdk"
)

// missionControlSource answers the rows of faro's queries, each read through a
// saved context.
type missionControlSource struct {
	// reading holds the one read under way: mccontext selects one context for
	// the process.
	reading   chan struct{}
	snapshots datasource.Snapshots
}

func (*missionControlSource) Info() datasource.Info {
	byName := datasource.Column{Name: "properties_by_name", Type: datasource.TypeJSON, Description: "properties, as an object keyed by name"}
	return datasource.Info{
		Type: connectionType, Label: "Mission Control", Icon: "mission-control", Version: currentBuildInfo().String(),
		ConnectionTypes: []string{connectionType},
		Tables: []datasource.Table{
			tableOf[models.ConfigItem, ProjectionConfigsQuery]("configs", "Catalog items, with config as an object", byName),
			tableOf[sdk.CatalogInsightDetail, ProjectionInsightsQuery]("insights", "Catalog insights", byName),
			tableOf[sdk.CatalogChange, ProjectionChangesQuery]("changes", "Catalog changes, newest first"),
			tableOf[RegisterIdentity, ProjectionIdentityAccessQuery]("identity_access", "Users and groups with their memberships and access"),
		},
	}
}

func (s *missionControlSource) Read(ctx context.Context, request datasource.ReadRequest) (datasource.ReadResponse, error) {
	return s.snapshots.Read(request, func() (datasource.ReadResponse, error) {
		select {
		case s.reading <- struct{}{}:
			defer func() { <-s.reading }()
		case <-ctx.Done():
			return datasource.ReadResponse{}, ctx.Err()
		}
		if err := selectContext(request.Connection.Name); err != nil {
			return datasource.ReadResponse{}, err
		}
		rows, warnings, err := readTable(ctx, request)
		if err != nil {
			// The read itself may be what found out that the login is refused.
			if refused := selectContext(request.Connection.Name); plugin.ReasonOf(refused) == plugin.ReasonAuthRequired {
				return datasource.ReadResponse{}, refused
			}
			return datasource.ReadResponse{}, err
		}
		answer := datasource.ReadResponse{Rows: rows}
		for _, warning := range warnings {
			answer.Warnings = append(answer.Warnings, datasource.Warning(warning))
		}
		return answer, nil
	})
}

func selectContext(name string) error {
	server, err := savedServer(name)
	if err != nil {
		return err
	}
	if !server.HasAuth() {
		return &plugin.Error{Reason: plugin.ReasonAuthRequired, Message: fmt.Sprintf("context %q has no working login", name), Command: "faro " + server.LoginCommand()}
	}
	mccontext.ContextFlag = name
	return nil
}

func readTable(ctx context.Context, request datasource.ReadRequest) ([]map[string]any, []ProjectionWarning, error) {
	switch request.Table {
	case "configs":
		return queried(ctx, request, queryConfigProjection)
	case "insights":
		return queried(ctx, request, queryInsightProjection)
	case "changes":
		return queried(ctx, request, func(ctx context.Context, query ProjectionChangesQuery) ([]map[string]any, error) {
			return queryChangeProjection(ctx, query, time.Now().UTC())
		})
	case "identity_access":
		query, err := queryOf[ProjectionIdentityAccessQuery](request)
		if err != nil {
			return nil, nil, err
		}
		return queryIdentityAccessProjection(ctx, query, map[string]any{"name": request.Connection.Name})
	}
	return nil, nil, fmt.Errorf("table %s is declared and cannot be read", request.Table)
}

func queried[Q interface{ validate() error }](ctx context.Context, request datasource.ReadRequest, run func(context.Context, Q) ([]map[string]any, error)) ([]map[string]any, []ProjectionWarning, error) {
	query, err := queryOf[Q](request)
	if err != nil {
		return nil, nil, err
	}
	rows, err := run(ctx, query)
	return rows, nil, err
}

// queryOf is request's arguments as the query they are named after.
func queryOf[Q interface{ validate() error }](request datasource.ReadRequest) (Q, error) {
	var query Q
	encoded, err := json.Marshal(request.Arguments)
	if err != nil {
		return query, err
	}
	if err := json.Unmarshal(encoded, &query); err != nil {
		return query, fmt.Errorf("table %s: %w", request.Table, err)
	}
	if err := query.validate(); err != nil {
		return query, fmt.Errorf("table %s: %w", request.Table, err)
	}
	return query, nil
}

// tableOf is a table of Rows, narrowed by the fields of Query, so that neither
// can gain a field the table does not declare. A field of Query that is not
// omitempty is required.
func tableOf[Row, Query any](name, description string, added ...datasource.Column) datasource.Table {
	table := datasource.Table{Name: name, Description: description}
	for _, field := range jsonFields[Row]() {
		typ := field.typ
		if name == "configs" && field.name == "config" {
			typ = datasource.TypeJSON // stored as text, and answered decoded
		}
		table.Columns = append(table.Columns, datasource.Column{Name: field.name, Type: typ})
	}
	table.Columns = append(table.Columns, added...)
	for _, field := range jsonFields[Query]() {
		table.Arguments = append(table.Arguments, datasource.Argument{Name: field.name, Type: field.typ, Required: !field.optional})
	}
	return table
}

type jsonField struct {
	name     string
	typ      datasource.ValueType
	optional bool
}

func jsonFields[T any]() []jsonField {
	var fields []jsonField
	for _, field := range reflect.VisibleFields(reflect.TypeFor[T]()) {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "" || name == "-" {
			continue
		}
		fields = append(fields, jsonField{name: name, typ: valueType(field.Type), optional: strings.Contains(options, "omitempty")})
	}
	return fields
}

func valueType(typ reflect.Type) datasource.ValueType {
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ == reflect.TypeFor[time.Time]() {
		return datasource.TypeTime
	}
	if typ.Implements(reflect.TypeFor[encoding.TextMarshaler]()) {
		return datasource.TypeText
	}
	switch typ.Kind() {
	case reflect.String:
		return datasource.TypeText
	case reflect.Bool:
		return datasource.TypeBoolean
	case reflect.Int, reflect.Int32, reflect.Int64:
		return datasource.TypeInteger
	case reflect.Float32, reflect.Float64:
		return datasource.TypeReal
	}
	return datasource.TypeJSON
}
