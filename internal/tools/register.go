package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/stacklok/minder-mcp/internal/config"
	"github.com/stacklok/minder-mcp/internal/middleware"
	"github.com/stacklok/minder-mcp/internal/minder"
	"github.com/stacklok/minder-mcp/internal/resources"
)

const (
	paramProjectID   = "project_id"
	paramProvider    = "provider"
	paramName        = "name"
	paramCursor      = "cursor"
	paramLimit       = "limit"
	paramProfileID   = "profile_id"
	paramLabelFilter = "label_filter"

	titleProjectID        = "Project ID"
	titleProvider         = "Provider"
	titlePaginationCursor = "Pagination Cursor"
	titlePageSize         = "Page Size"
	titleProfileID        = "Profile ID"
	titleProfileName      = "Profile Name"
	titleLabelFilter      = "Label Filter"

	descProjectScopeName = "Project scope. Only valid with name lookup"
	descPaginationCursor = "Cursor from previous response for pagination. Omit for first page"
)

// listPage is the result of a list tool that can page through one project. Its
// fields are in alphabetical order, so the JSON keys keep the order of the map
// these tools returned before.
type listPage[T any] struct {
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor,omitempty"`
	Results    []T    `json:"results"`
}

// resultList is the result of a list tool without pagination information.
type resultList[T any] struct {
	Results []T `json:"results"`
}

// The results of the list tools that return one kind of object. Every tool
// result is a JSON object, which MCP clients on protocol versions before
// 2026-07-28 require of structuredContent and outputSchema. The keys follow the
// matching Minder List*Response, except artifacts: ListArtifactsResponse uses
// "results", which the compliance dashboard reads as a repository list.
type (
	projectList struct {
		Projects []*minderv1.Project `json:"projects"`
	}
	profileList struct {
		Profiles []*minderv1.Profile `json:"profiles"`
	}
	ruleTypeList struct {
		RuleTypes []*minderv1.RuleType `json:"rule_types"`
	}
	dataSourceList struct {
		DataSources []*minderv1.DataSource `json:"data_sources"`
	}
	artifactList struct {
		Artifacts []*minderv1.Artifact `json:"artifacts"`
	}
)

// nonNil returns an empty slice for nil, so a list encodes as [] rather than null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// JSON Schema type names used in selfMarshalingTypes.
const (
	jsonArray  = "array"
	jsonObject = "object"
	jsonString = "string"
)

// anyJSONValue matches any JSON value. The types are listed because, for a
// *structpb.Value field, For adds "null" to the type list, and an empty list
// would then allow only null.
var anyJSONValue = []string{"null", "boolean", "number", jsonString, jsonArray, jsonObject}

// selfMarshalingTypes are the types in tool results whose MarshalJSON writes
// something other than their Go fields, which is what jsonschema.For would
// describe: structpb values encode as plain JSON, and Minder's severity and
// release phase enums encode as their names.
var selfMarshalingTypes = map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[structpb.Struct]():               {Type: jsonObject},
	reflect.TypeFor[structpb.ListValue]():            {Type: jsonArray},
	reflect.TypeFor[structpb.Value]():                {Types: anyJSONValue},
	reflect.TypeFor[minderv1.Severity_Value]():       {Type: jsonString},
	reflect.TypeFor[minderv1.RuleTypeReleasePhase](): {Type: jsonString},
}

// oneofFields lists the protobuf oneof fields in tool results with the wrapper
// types that implement them. A oneof is a Go interface, which jsonschema.For
// describes as any value. encoding/json writes the wrapper struct, such as
// {"Rest": {...}} for DataSource_Rest, or null when the oneof is unset. A
// oneof whose wrappers hold another oneof is listed after it.
var oneofFields = []struct {
	field    reflect.StructField
	wrappers []reflect.Type
}{
	{
		oneofField[minderv1.RestDataSource_Def]("Body"),
		[]reflect.Type{
			reflect.TypeFor[minderv1.RestDataSource_Def_Bodyobj](),
			reflect.TypeFor[minderv1.RestDataSource_Def_Bodystr](),
			reflect.TypeFor[minderv1.RestDataSource_Def_BodyFromField](),
		},
	},
	{
		oneofField[minderv1.DataSource]("Driver"),
		[]reflect.Type{
			reflect.TypeFor[minderv1.DataSource_Structured](),
			reflect.TypeFor[minderv1.DataSource_Rest](),
		},
	},
	{
		oneofField[minderv1.ProviderParameter]("Parameters"),
		[]reflect.Type{reflect.TypeFor[minderv1.ProviderParameter_GithubApp]()},
	},
	{
		oneofField[minderv1.DepsType]("EntityType"),
		[]reflect.Type{
			reflect.TypeFor[minderv1.DepsType_Repo](),
			reflect.TypeFor[minderv1.DepsType_Pr](),
		},
	},
}

func oneofField[T any](name string) reflect.StructField {
	f, ok := reflect.TypeFor[T]().FieldByName(name)
	if !ok || f.Type.Kind() != reflect.Interface || f.Tag.Get("protobuf_oneof") == "" {
		panic(fmt.Sprintf("%s.%s is not a oneof field", reflect.TypeFor[T](), name))
	}
	return f
}

// typeSchemas are the schemas jsonschema.For uses for the types it cannot
// infer from the Go fields.
var typeSchemas = func() map[reflect.Type]*jsonschema.Schema {
	m := maps.Clone(selfMarshalingTypes)
	for _, o := range oneofFields {
		anyOf := []*jsonschema.Schema{{Type: "null"}}
		for _, w := range o.wrappers {
			s, err := jsonschema.ForType(w, &jsonschema.ForOptions{TypeSchemas: m})
			if err != nil {
				panic(fmt.Sprintf("inferring schema for %s: %v", w, err))
			}
			anyOf = append(anyOf, s)
		}
		m[o.field.Type] = &jsonschema.Schema{AnyOf: anyOf}
	}
	return m
}()

// outputSchema infers a tool's output schema from the Go type it returns. The
// structured content is that value encoded with encoding/json, the same as the
// text content, so the schema matches what the tool sends.
func outputSchema[T any]() *jsonschema.Schema {
	// A pointer result would make the root type ["null", "object"]. Tools never
	// return a null result (marshalResult turns one into an error), so infer
	// from the pointed-to type, as go-sdk does for typed outputs.
	t := reflect.TypeFor[T]()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	s, err := jsonschema.ForType(t, &jsonschema.ForOptions{TypeSchemas: typeSchemas})
	if err != nil {
		panic(fmt.Sprintf("inferring output schema for %s: %v", t, err))
	}
	return s
}

// Tools holds the tool handlers and configuration.
type Tools struct {
	cfg            *config.Config
	clientFactory  ClientFactory
	logger         *slog.Logger
	tokenRefresher *minder.TokenRefresher
}

// New creates a new Tools instance with the default client factory.
func New(cfg *config.Config, logger *slog.Logger) *Tools {
	t := &Tools{
		cfg:            cfg,
		logger:         logger,
		tokenRefresher: minder.NewTokenRefresher(),
	}
	t.clientFactory = t.defaultClientFactory
	return t
}

// NewWithClientFactory creates a new Tools instance with a custom client factory.
// This is useful for testing with mock clients.
func NewWithClientFactory(cfg *config.Config, logger *slog.Logger, factory ClientFactory) *Tools {
	return &Tools{
		cfg:           cfg,
		clientFactory: factory,
		logger:        logger,
		// tokenRefresher not needed when using custom factory (e.g., for tests)
	}
}

// Close releases resources held by the Tools instance.
func (t *Tools) Close() {
	if t.tokenRefresher != nil {
		t.tokenRefresher.Close()
	}
}

func parseLogParams(req *mcp.CallToolRequest) any {
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return map[string]any{}
	}
	var parsed any
	if err := json.Unmarshal(req.Params.Arguments, &parsed); err != nil {
		return string(req.Params.Arguments)
	}
	if parsed == nil {
		return map[string]any{}
	}
	return parsed
}

// wrapTool wraps a typed tool handler with auth token resolution and debug logging.
func wrapTool[In any](
	t *Tools,
	name string,
	handler func(context.Context, In) (*mcp.CallToolResult, error),
) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		if req != nil && req.Extra != nil {
			if headerToken := middleware.ExtractBearerToken(req.Extra.Header); headerToken != "" {
				ctx = middleware.ContextWithToken(ctx, headerToken)
			}
		}
		if middleware.TokenFromContext(ctx) == "" && t.cfg != nil && t.cfg.Minder.AuthToken != "" {
			ctx = middleware.ContextWithToken(ctx, t.cfg.Minder.AuthToken)
		}

		start := time.Now()
		t.logger.DebugContext(ctx, "tool invoked", "tool", name, "params", parseLogParams(req))
		result, err := handler(ctx, input)
		hasError := err != nil || (result != nil && result.IsError)
		t.logger.DebugContext(ctx, "tool completed", "tool", name, "duration", time.Since(start), "error", hasError)
		return result, nil, err
	}
}

type propDef struct {
	name   string
	schema *jsonschema.Schema
}

func prop(name string, s *jsonschema.Schema) propDef {
	return propDef{name: name, schema: s}
}

func stringProp(title, description string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "string",
		Title:       title,
		Description: description,
	}
}

func filterListProp(title, description string, values ...string) *jsonschema.Schema {
	alt := strings.Join(values, "|")
	pattern := fmt.Sprintf("^(?:|(?:%s)(?:,(?:%s))*|!(?:%s)(?:,!(?:%s))*)$", alt, alt, alt, alt)
	return &jsonschema.Schema{
		Type:        "string",
		Title:       title,
		Description: description,
		Pattern:     pattern,
	}
}

func numberProp(title, description string, minVal, maxVal float64) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "number",
		Title:       title,
		Description: description,
		Minimum:     jsonschema.Ptr(minVal),
		Maximum:     jsonschema.Ptr(maxVal),
	}
}

func objectSchema(required []string, props ...propDef) *jsonschema.Schema {
	s := &jsonschema.Schema{
		Type: "object",
	}
	if len(props) > 0 {
		s.Properties = make(map[string]*jsonschema.Schema, len(props))
		s.PropertyOrder = make([]string, 0, len(props))
		for _, p := range props {
			s.Properties[p.name] = p.schema
			s.PropertyOrder = append(s.PropertyOrder, p.name)
		}
	}
	if len(required) > 0 {
		s.Required = required
	}
	return s
}

func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:        title,
		ReadOnlyHint: true,
	}
}

// Register registers all MCP tools with the server.
func (t *Tools) Register(s *mcp.Server) {
	// Projects
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_projects",
		Description: "List projects accessible to the current user. " +
			"If project_id is provided, lists child projects of that project. " +
			"Otherwise, lists all top-level accessible projects.",
		Annotations:  readOnlyAnnotations("List Projects"),
		OutputSchema: outputSchema[projectList](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"UUID of a parent project to list children for. Omit to list all accessible projects",
			)),
		),
	}, wrapTool(t, "minder_list_projects", t.listProjects))

	// Repositories
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_repositories",
		Description: "List repositories registered with Minder. " +
			"Returns repository details including ID, name, owner, provider, and registration status. " +
			"Supports cursor-based pagination.",
		Annotations:  readOnlyAnnotations("List Repositories"),
		OutputSchema: outputSchema[listPage[*minderv1.Repository]](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Filter repositories by project UUID. Omit to list from all accessible projects",
			)),
			prop(paramProvider, stringProp(
				titleProvider,
				"Filter repositories by provider name (e.g., 'github')",
			)),
			prop(paramCursor, stringProp(titlePaginationCursor, descPaginationCursor)),
			prop(paramLimit, numberProp(
				titlePageSize,
				"Maximum number of results per page (1-100)",
				1, 100,
			)),
		),
	}, wrapTool(t, "minder_list_repositories", t.listRepositories))

	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_get_repository",
		Description: "Get a repository by ID or owner/name. " +
			"Use repository_id for UUID lookup, or provide both owner and name for name lookup.",
		Annotations:  readOnlyAnnotations("Get Repository"),
		OutputSchema: outputSchema[*minderv1.Repository](),
		InputSchema: objectSchema(nil,
			prop("repository_id", stringProp(
				"Repository ID",
				"UUID of the repository. Mutually exclusive with owner/name",
			)),
			prop("owner", stringProp(
				"Owner",
				"Repository owner or organization. Required with name for name lookup",
			)),
			prop(paramName, stringProp(
				"Name",
				"Repository name without owner prefix. Required with owner for name lookup",
			)),
			prop(paramProjectID, stringProp(titleProjectID, "Project scope. Only valid with owner/name lookup")),
			prop(paramProvider, stringProp(titleProvider, "Provider filter. Only valid with owner/name lookup")),
		),
	}, wrapTool(t, "minder_get_repository", t.getRepository))

	// Profiles
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_profiles",
		Description: "List security profiles configured in Minder. " +
			"Returns profile names, IDs, and associated rule configurations.",
		Annotations:  readOnlyAnnotations("List Profiles"),
		OutputSchema: outputSchema[profileList](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Filter profiles by project UUID. Omit to list from all accessible projects",
			)),
			prop(paramLabelFilter, stringProp(titleLabelFilter, "Filter profiles by label selector expression")),
		),
	}, wrapTool(t, "minder_list_profiles", t.listProfiles))

	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_get_profile",
		Description: "Get a security profile by ID or name. " +
			"Use profile_id for UUID lookup, or name for name lookup.",
		Annotations:  readOnlyAnnotations("Get Profile"),
		OutputSchema: outputSchema[*minderv1.Profile](),
		InputSchema: objectSchema(nil,
			prop(paramProfileID, stringProp(titleProfileID, "UUID of the profile. Mutually exclusive with name")),
			prop(paramName, stringProp(titleProfileName, "Name of the profile. Mutually exclusive with profile_id")),
			prop(paramProjectID, stringProp(titleProjectID, descProjectScopeName)),
		),
	}, wrapTool(t, "minder_get_profile", t.getProfile))

	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_get_profile_status",
		Description: "Get the current evaluation status of a profile by ID or name. " +
			"Use profile_id for UUID lookup, or name for name lookup. " +
			"Returns compliance status and detailed per-rule evaluation results for all entities.",
		Annotations: readOnlyAnnotations("Get Profile Status"),
		// The by-ID and by-name responses have the same fields.
		OutputSchema: outputSchema[*minderv1.GetProfileStatusByNameResponse](),
		InputSchema: objectSchema(nil,
			prop(paramProfileID, stringProp(titleProfileID, "UUID of the profile. Mutually exclusive with name")),
			prop(paramName, stringProp(titleProfileName, "Name of the profile. Mutually exclusive with profile_id")),
			prop(paramProjectID, stringProp(titleProjectID, descProjectScopeName)),
		),
	}, wrapTool(t, "minder_get_profile_status", t.getProfileStatus))

	// Rule Types
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_rule_types",
		Description: "List available rule types that can be used in profiles. " +
			"Returns rule type names, descriptions, and parameter schemas.",
		Annotations:  readOnlyAnnotations("List Rule Types"),
		OutputSchema: outputSchema[ruleTypeList](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Filter rule types by project UUID. Omit to list from all accessible projects",
			)),
		),
	}, wrapTool(t, "minder_list_rule_types", t.listRuleTypes))

	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_get_rule_type",
		Description: "Get a rule type by ID or name. " +
			"Use rule_type_id for UUID lookup, or name for name lookup.",
		Annotations:  readOnlyAnnotations("Get Rule Type"),
		OutputSchema: outputSchema[*minderv1.RuleType](),
		InputSchema: objectSchema(nil,
			prop("rule_type_id", stringProp("Rule Type ID", "UUID of the rule type. Mutually exclusive with name")),
			prop(paramName, stringProp("Rule Type Name", "Name of the rule type. Mutually exclusive with rule_type_id")),
			prop(paramProjectID, stringProp(titleProjectID, descProjectScopeName)),
		),
	}, wrapTool(t, "minder_get_rule_type", t.getRuleType))

	// Data Sources
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_data_sources",
		Description: "List data sources available for rule evaluations. " +
			"Returns data source names, types, and configuration details.",
		Annotations:  readOnlyAnnotations("List Data Sources"),
		OutputSchema: outputSchema[dataSourceList](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Filter data sources by project UUID. Omit to list from all accessible projects",
			)),
		),
	}, wrapTool(t, "minder_list_data_sources", t.listDataSources))

	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_get_data_source",
		Description: "Get a data source by ID or name. " +
			"Use data_source_id for UUID lookup, or name for name lookup.",
		Annotations:  readOnlyAnnotations("Get Data Source"),
		OutputSchema: outputSchema[*minderv1.DataSource](),
		InputSchema: objectSchema(nil,
			prop("data_source_id", stringProp("Data Source ID", "UUID of the data source. Mutually exclusive with name")),
			prop(paramName, stringProp("Data Source Name", "Name of the data source. Mutually exclusive with data_source_id")),
			prop(paramProjectID, stringProp(titleProjectID, descProjectScopeName)),
		),
	}, wrapTool(t, "minder_get_data_source", t.getDataSource))

	// Providers
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_providers",
		Description: "List configured providers (e.g., GitHub, GitLab). " +
			"Returns provider names, types, and connection status. Supports cursor-based pagination.",
		Annotations:  readOnlyAnnotations("List Providers"),
		OutputSchema: outputSchema[listPage[*minderv1.Provider]](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Filter providers by project UUID. Omit to list from all accessible projects",
			)),
			prop(paramCursor, stringProp(titlePaginationCursor, descPaginationCursor)),
			prop(paramLimit, numberProp(
				titlePageSize,
				"Maximum number of results per page (1-100)",
				1, 100,
			)),
		),
	}, wrapTool(t, "minder_list_providers", t.listProviders))

	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_get_provider",
		Description: "Get detailed information about a provider by its name. " +
			"Returns provider configuration and capabilities.",
		Annotations:  readOnlyAnnotations("Get Provider"),
		OutputSchema: outputSchema[*minderv1.Provider](),
		InputSchema: objectSchema([]string{paramName},
			prop(paramName, stringProp("Provider Name", "Name of the provider to retrieve (e.g., 'github')")),
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Project UUID to scope the lookup. Omit to search all accessible projects",
			)),
		),
	}, wrapTool(t, "minder_get_provider", t.getProvider))

	// Artifacts
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_artifacts",
		Description: "List artifacts (container images, packages) tracked by Minder. " +
			"Returns artifact names, versions, and associated repositories.",
		Annotations:  readOnlyAnnotations("List Artifacts"),
		OutputSchema: outputSchema[artifactList](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Filter artifacts by project UUID. Omit to list from all accessible projects",
			)),
			prop(paramProvider, stringProp(
				titleProvider,
				"Filter artifacts by provider name (e.g., 'github')",
			)),
		),
	}, wrapTool(t, "minder_list_artifacts", t.listArtifacts))

	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_get_artifact",
		Description: "Get an artifact by ID or name. " +
			"Use artifact_id for UUID lookup, or name for name lookup.",
		Annotations:  readOnlyAnnotations("Get Artifact"),
		OutputSchema: outputSchema[*minderv1.Artifact](),
		InputSchema: objectSchema(nil,
			prop("artifact_id", stringProp("Artifact ID", "UUID of the artifact. Mutually exclusive with name")),
			prop(paramName, stringProp(
				"Artifact Name",
				"Full artifact name including registry path. Mutually exclusive with artifact_id",
			)),
			prop(paramProjectID, stringProp(titleProjectID, descProjectScopeName)),
			prop(paramProvider, stringProp(titleProvider, "Provider filter. Only valid with name lookup")),
		),
	}, wrapTool(t, "minder_get_artifact", t.getArtifact))

	// Evaluation Results
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_list_evaluation_history",
		Description: "List historical evaluation results for profile rules. " +
			"Returns evaluation timestamps, statuses, and entity details with filtering support. " +
			"Supports cursor-based pagination with total record count.",
		Annotations:  readOnlyAnnotations("List Evaluation History"),
		OutputSchema: outputSchema[resultList[*minderv1.EvaluationHistory]](),
		InputSchema: objectSchema(nil,
			prop(paramProjectID, stringProp(
				titleProjectID,
				"Filter by project UUID. Omit to list from all accessible projects",
			)),
			prop("profile_name", stringProp(titleProfileName, "Filter evaluations by profile name")),
			prop("entity_type", filterListProp(
				"Entity Type",
				"Filter by entity type (repository, build_environment, artifact, pull_request). "+
					"Supports comma-separated values or '!' prefix to exclude.",
				"repository", "build_environment", "artifact", "pull_request",
			)),
			prop("entity_name", stringProp("Entity Name", "Filter evaluations by entity name")),
			prop("evaluation_status", filterListProp(
				"Evaluation Status",
				"Filter by evaluation result status (success, failure, error, skipped, pending). "+
					"Supports comma-separated values or '!' prefix to exclude.",
				"success", "failure", "error", "skipped", "pending",
			)),
			prop("remediation_status", filterListProp(
				"Remediation Status",
				"Filter by auto-remediation status (success, failure, error, skipped, not_available, pending). "+
					"Supports comma-separated values or '!' prefix to exclude.",
				"success", "failure", "error", "skipped", "not_available", "pending",
			)),
			prop("alert_status", filterListProp(
				"Alert Status",
				"Filter by alert notification status (on, off, error, skipped, not_available). "+
					"Supports comma-separated values or '!' prefix to exclude.",
				"on", "off", "error", "skipped", "not_available",
			)),
			prop("from", stringProp(
				"From Time",
				"Start of time range filter in RFC3339 format (e.g., 2024-01-15T09:00:00Z)",
			)),
			prop("to", stringProp(
				"To Time",
				"End of time range filter in RFC3339 format (e.g., 2024-01-15T17:00:00Z)",
			)),
			prop(paramCursor, stringProp(titlePaginationCursor, descPaginationCursor)),
			prop("page_size", numberProp(
				titlePageSize,
				"Number of results per page (1-100)",
				1, 100,
			)),
			prop(paramLabelFilter, stringProp(
				titleLabelFilter,
				"Filter by profile labels. '*' includes all (default), "+
					"empty for unlabeled only. Prefix with '!' to exclude (e.g., '!system').",
			)),
		),
	}, wrapTool(t, "minder_list_evaluation_history", t.listEvaluationHistory))

	// Dashboard - includes _meta.ui.resourceUri for MCP Apps support
	mcp.AddTool(s, &mcp.Tool{
		Name: "minder_show_dashboard",
		Description: "Display the Minder Compliance Dashboard - an interactive visual interface " +
			"showing repository security posture, profile compliance status, and evaluation history " +
			"across all monitored repositories",
		Annotations: readOnlyAnnotations("Show Compliance Dashboard"),
		InputSchema: objectSchema(nil),
		Meta: mcp.Meta{
			"ui": map[string]any{
				"resourceUri": resources.DashboardURI,
			},
		},
	}, wrapTool(t, "minder_show_dashboard", t.showComplianceDashboard))
}

// getClient returns a MinderClient using the configured factory.
func (t *Tools) getClient(ctx context.Context) (MinderClient, error) {
	return t.clientFactory(ctx)
}

// defaultClientFactory creates a real Minder client using the token from context.
// If the token is an offline/refresh token or expired, it will be refreshed automatically.
func (t *Tools) defaultClientFactory(ctx context.Context) (MinderClient, error) {
	token := middleware.TokenFromContext(ctx)

	// Log token status for debugging
	if token == "" {
		t.logger.WarnContext(ctx, "no authentication token provided",
			"hint", "set MINDER_AUTH_TOKEN or pass Authorization header")
		return nil, fmt.Errorf("no authentication token: set MINDER_AUTH_TOKEN environment variable or pass Authorization header")
	}

	serverCfg := minder.ServerConfig{
		Host:     t.cfg.Minder.Host,
		Port:     t.cfg.Minder.Port,
		Insecure: t.cfg.Minder.Insecure,
	}

	// Validate and potentially refresh the token
	validToken, err := t.tokenRefresher.GetValidAccessToken(ctx, token, serverCfg)
	if err != nil {
		t.logger.ErrorContext(ctx, "token validation failed",
			"error", err,
			"server_host", t.cfg.Minder.Host,
			"server_port", t.cfg.Minder.Port,
			"insecure", t.cfg.Minder.Insecure,
		)
		return nil, fmt.Errorf("token validation failed: %w", err)
	}

	t.logger.DebugContext(ctx, "token validated successfully")

	return minder.NewClient(minder.ClientConfig{
		Host:     t.cfg.Minder.Host,
		Port:     t.cfg.Minder.Port,
		Insecure: t.cfg.Minder.Insecure,
		Token:    validToken,
	})
}
