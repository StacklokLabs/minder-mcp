package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	testProjectID = "6f3c0b3a-6f42-4a3e-9d1e-5a2b8f0c1d23"
	testEntityID  = "0b9f7e1c-2d4a-4c5e-8f6a-1b2c3d4e5f60"
)

// outputSchemaMockClient fills every service with data that uses the shapes
// most likely to break an inferred schema: oneofs, timestamps, structpb
// values, enums and maps.
func outputSchemaMockClient(t *testing.T) *mockMinderClient {
	t.Helper()

	ts := timestamppb.New(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	props, err := structpb.NewStruct(map[string]any{"is_fork": false, "stars": 42, "topics": []any{"go"}})
	require.NoError(t, err)
	output, err := structpb.NewValue(map[string]any{"findings": []any{"a", "b"}})
	require.NoError(t, err)
	ruleDef, err := structpb.NewStruct(map[string]any{"branch": "main"})
	require.NoError(t, err)
	repoID := testEntityID

	m := newMockClient()

	project := &minderv1.Project{ProjectId: testProjectID, Name: "acme", CreatedAt: ts}
	m.projects.listResp = &minderv1.ListProjectsResponse{Projects: []*minderv1.Project{project}}
	m.projects.listChildResp = &minderv1.ListChildProjectsResponse{Projects: []*minderv1.Project{project}}

	repo := &minderv1.Repository{
		Id: &repoID, Owner: "acme", Name: "api", RepoId: 7, IsPrivate: true,
		CreatedAt: ts, DefaultBranch: "main", Properties: props,
	}
	m.repositories.listResp = &minderv1.ListRepositoriesResponse{Results: []*minderv1.Repository{repo}, Cursor: "next-page"}
	m.repositories.getByIDResp = &minderv1.GetRepositoryByIdResponse{Repository: repo}

	profile := &minderv1.Profile{
		Id: &repoID, Name: "baseline", Labels: []string{"security"},
		Repository: []*minderv1.Profile_Rule{{Type: "branch_protection", Def: ruleDef}},
	}
	m.profiles.listResp = &minderv1.ListProfilesResponse{Profiles: []*minderv1.Profile{profile}}
	m.profiles.getByIDResp = &minderv1.GetProfileByIdResponse{Profile: profile}
	m.profiles.getStatusByIDResp = &minderv1.GetProfileStatusByIdResponse{
		ProfileStatus: &minderv1.ProfileStatus{ProfileId: testEntityID, ProfileName: "baseline", ProfileStatus: "failure", LastUpdated: ts},
		RuleEvaluationStatus: []*minderv1.RuleEvaluationStatus{{
			RuleName: "branch_protection", Status: "failure", LastUpdated: ts,
			EntityInfo: map[string]string{"repo_name": "api"},
			Severity:   &minderv1.Severity{Value: minderv1.Severity_VALUE_HIGH},
			Output:     output,
		}},
	}

	ruleType := &minderv1.RuleType{
		Id: &repoID, Name: "branch_protection",
		Def: &minderv1.RuleType_Definition{
			InEntity:   "repository",
			RuleSchema: ruleDef,
			Ingest:     &minderv1.RuleType_Definition_Ingest{Type: "git"},
			Eval:       &minderv1.RuleType_Definition_Eval{Type: "rego"},
		},
		Severity: &minderv1.Severity{Value: minderv1.Severity_VALUE_MEDIUM},
	}
	m.ruleTypes.listResp = &minderv1.ListRuleTypesResponse{RuleTypes: []*minderv1.RuleType{ruleType}}
	m.ruleTypes.getByIDResp = &minderv1.GetRuleTypeByIdResponse{RuleType: ruleType}

	dataSource := &minderv1.DataSource{
		Id: testEntityID, Name: "osv", Version: "v1",
		Driver: &minderv1.DataSource_Rest{Rest: &minderv1.RestDataSource{}},
	}
	m.dataSources.listResp = &minderv1.ListDataSourcesResponse{DataSources: []*minderv1.DataSource{dataSource}}
	m.dataSources.getByIDResp = &minderv1.GetDataSourceByIdResponse{DataSource: dataSource}

	provider := &minderv1.Provider{
		Name: "github-app-acme", Class: "github-app", Config: props,
		Implements: []minderv1.ProviderType{minderv1.ProviderType_PROVIDER_TYPE_GITHUB},
		AuthFlows:  []minderv1.AuthorizationFlow{minderv1.AuthorizationFlow_AUTHORIZATION_FLOW_GITHUB_APP_FLOW},
	}
	m.providers.listResp = &minderv1.ListProvidersResponse{Providers: []*minderv1.Provider{provider}, Cursor: "next-page"}
	m.providers.getResp = &minderv1.GetProviderResponse{Provider: provider}

	artifact := &minderv1.Artifact{ArtifactPk: testEntityID, Owner: "acme", Name: "api", Type: "container", CreatedAt: ts}
	m.artifacts.listResp = &minderv1.ListArtifactsResponse{Results: []*minderv1.Artifact{artifact}}
	m.artifacts.getByIDResp = &minderv1.GetArtifactByIdResponse{Artifact: artifact}

	m.evalResults.listResp = &minderv1.ListEvaluationHistoryResponse{Data: []*minderv1.EvaluationHistory{{
		Id: testEntityID, EvaluatedAt: ts,
		Status: &minderv1.EvaluationHistoryStatus{Status: "failure", Details: "no protection"},
	}}}

	return m
}

// Every data tool advertises an output schema, and the structured content it
// returns validates against that schema and carries the same JSON as its text
// content.
func TestToolOutputMatchesOutputSchema(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	toolsInstance := newTestTools(outputSchemaMockClient(t))
	defer toolsInstance.Close()

	server := mcp.NewServer(&mcp.Implementation{Name: "minder-mcp", Version: "0.1.0"}, nil)
	toolsInstance.Register(server)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	defer func() { _ = serverSession.Close() }()
	clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	defer func() { _ = clientSession.Close() }()

	listed, err := clientSession.ListTools(ctx, nil)
	require.NoError(t, err)
	schemas := map[string]*jsonschema.Resolved{}
	for _, tool := range listed.Tools {
		if tool.Name == "minder_show_dashboard" {
			// Returns UI metadata for MCP Apps clients, not data.
			assert.Nil(t, tool.OutputSchema, tool.Name)
			continue
		}
		require.NotNil(t, tool.OutputSchema, "%s has no output schema", tool.Name)
		raw, err := json.Marshal(tool.OutputSchema)
		require.NoError(t, err)
		var schema jsonschema.Schema
		require.NoError(t, json.Unmarshal(raw, &schema))
		// Clients on protocol versions before 2026-07-28 accept only object
		// output schemas.
		assert.Equal(t, "object", schema.Type, "%s: output schema root", tool.Name)
		assert.Empty(t, schema.Types, "%s: output schema root", tool.Name)
		assertNoAnySubschema(t, tool.Name, &schema)
		resolved, err := schema.Resolve(nil)
		require.NoError(t, err, tool.Name)
		schemas[tool.Name] = resolved
	}

	calls := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"list projects", "minder_list_projects", nil},
		{"list child projects", "minder_list_projects", map[string]any{"project_id": testProjectID}},
		{"list repositories (paged)", "minder_list_repositories", map[string]any{"project_id": testProjectID}},
		{"list repositories (all projects)", "minder_list_repositories", nil},
		{"get repository", "minder_get_repository", map[string]any{"repository_id": testEntityID}},
		{"list profiles", "minder_list_profiles", nil},
		{"get profile", "minder_get_profile", map[string]any{"profile_id": testEntityID}},
		{"get profile status", "minder_get_profile_status", map[string]any{"profile_id": testEntityID}},
		{"list rule types", "minder_list_rule_types", nil},
		{"get rule type", "minder_get_rule_type", map[string]any{"rule_type_id": testEntityID}},
		{"list data sources", "minder_list_data_sources", nil},
		{"get data source", "minder_get_data_source", map[string]any{"data_source_id": testEntityID}},
		{"list providers (paged)", "minder_list_providers", map[string]any{"project_id": testProjectID}},
		{"list providers (all projects)", "minder_list_providers", nil},
		{"get provider", "minder_get_provider", map[string]any{"name": "github-app-acme"}},
		{"list artifacts", "minder_list_artifacts", nil},
		{"get artifact", "minder_get_artifact", map[string]any{"artifact_id": testEntityID}},
		{"list evaluation history", "minder_list_evaluation_history", nil},
	}

	covered := map[string]bool{}
	for _, c := range calls {
		res, err := clientSession.CallTool(ctx, &mcp.CallToolParams{Name: c.tool, Arguments: c.args})
		require.NoError(t, err, c.name)
		require.False(t, res.IsError, "%s: %s", c.name, getResultText(t, res))
		require.NotNil(t, res.StructuredContent, c.name)

		structured, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var instance any
		require.NoError(t, json.Unmarshal(structured, &instance))
		assert.IsType(t, map[string]any{}, instance, "%s: structured content must be an object", c.name)
		require.NoError(t, schemas[c.tool].Validate(instance), "%s: output does not match the output schema", c.name)

		// The text content is the same JSON, for clients without structured content.
		var text any
		require.NoError(t, json.Unmarshal([]byte(getResultText(t, res)), &text))
		assert.Equal(t, instance, text, c.name)
		covered[c.tool] = true
	}

	for name := range schemas {
		assert.True(t, covered[name], "%s is not called by this test", name)
	}
}

// assertNoAnySubschema fails for a subschema that allows any value, such as the
// `true` schema jsonschema.For infers for an interface field: it would leave
// part of the output undescribed.
func assertNoAnySubschema(t *testing.T, tool string, root *jsonschema.Schema) {
	t.Helper()
	raw, err := json.Marshal(root)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))

	var walk func(path string, schema any)
	walk = func(path string, schema any) {
		obj, ok := schema.(map[string]any)
		if !ok || len(obj) == 0 {
			assert.Fail(t, "a subschema allows any value", "%s: %s is %v", tool, path, schema)
			return
		}
		for _, key := range []string{"properties", "$defs", "patternProperties"} {
			if m, ok := obj[key].(map[string]any); ok {
				for name, sub := range m {
					walk(path+"/"+key+"/"+name, sub)
				}
			}
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if sub, ok := obj[key]; ok && sub != false {
				walk(path+"/"+key, sub)
			}
		}
		for _, key := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
			if l, ok := obj[key].([]any); ok {
				for i, sub := range l {
					walk(fmt.Sprintf("%s/%s/%d", path, key, i), sub)
				}
			}
		}
	}
	walk("#", doc)
}

// Empty lists encode as [], and a get that returns no message is an error
// result rather than null structured content.
func TestToolOutputEmptyAndMissing(t *testing.T) {
	t.Parallel()

	m := newMockClient()
	m.projects.listResp = &minderv1.ListProjectsResponse{Projects: []*minderv1.Project{{ProjectId: testProjectID}}}
	m.profiles.listResp = &minderv1.ListProfilesResponse{}
	m.artifacts.getByIDResp = &minderv1.GetArtifactByIdResponse{}
	toolsInstance := newTestTools(m)
	defer toolsInstance.Close()

	res, err := toolsInstance.listProfiles(context.Background(), listProfilesInput{})
	require.NoError(t, err)
	require.False(t, res.IsError, getResultText(t, res))
	assert.JSONEq(t, `{"profiles": []}`, getResultText(t, res))

	res, err = toolsInstance.getArtifact(context.Background(), getArtifactInput{ArtifactID: testEntityID})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Nil(t, res.StructuredContent)
}

// findInProjects reports not found, not a nil result, when there is no
// project to search.
func TestFindInProjectsNoProjects(t *testing.T) {
	t.Parallel()

	m := newMockClient()
	m.projects.listResp = &minderv1.ListProjectsResponse{}
	got, err := findInProjects(context.Background(), m, "", func(_ context.Context, _ string) (*minderv1.Project, error) {
		t.Fatal("no project to search")
		return nil, nil
	})
	assert.Nil(t, got)
	assert.Equal(t, codes.NotFound, status.Code(err))
}

// A paged list keeps the JSON keys the map it replaced produced.
func TestListPageJSON(t *testing.T) {
	t.Parallel()

	paged, err := json.Marshal(listPage[string]{HasMore: true, NextCursor: "c", Results: []string{"a"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"has_more": true, "next_cursor": "c", "results": ["a"]}`, string(paged))

	last, err := json.Marshal(listPage[string]{Results: []string{"a"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"has_more": false, "results": ["a"]}`, string(last))
}
