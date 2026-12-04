package tools

import (
	"context"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listDataSourcesInput struct {
	ProjectID string `json:"project_id,omitempty"`
}

type getDataSourceInput struct {
	DataSourceID string `json:"data_source_id,omitempty"`
	Name         string `json:"name,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
}

func (t *Tools) listDataSources(ctx context.Context, input listDataSourcesInput) (*mcp.CallToolResult, error) {
	client, err := t.getClient(ctx)
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	defer func() { _ = client.Close() }()

	if errResult := checkHealth(ctx, client); errResult != nil {
		return errResult, nil
	}

	projectID := input.ProjectID

	// Use multi-project aggregation when no project_id specified
	dataSources, err := forEachProject(
		ctx, client, projectID,
		func(ctx context.Context, projID string) ([]*minderv1.DataSource, error) {
			resp, err := client.DataSources().ListDataSources(ctx, &minderv1.ListDataSourcesRequest{
				Context: &minderv1.ContextV2{
					ProjectId: projID,
				},
			})
			if err != nil {
				return nil, err
			}
			return resp.DataSources, nil
		})
	if err != nil {
		return newToolResultError(MapGRPCError(err)), nil
	}

	return marshalResult(dataSourceList{DataSources: nonNil(dataSources)})
}

func (t *Tools) getDataSource(ctx context.Context, input getDataSourceInput) (*mcp.CallToolResult, error) {
	dataSourceID := input.DataSourceID
	name := input.Name
	projectID := input.ProjectID

	// Validate parameters
	if errMsg := ValidateLookupParams(dataSourceID, name, "data_source_id", paramName, map[string]string{
		paramProjectID: projectID,
	}); errMsg != "" {
		return newToolResultError(errMsg), nil
	}

	client, err := t.getClient(ctx)
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	defer func() { _ = client.Close() }()

	if errResult := checkHealth(ctx, client); errResult != nil {
		return errResult, nil
	}

	var dataSource *minderv1.DataSource

	if dataSourceID != "" {
		// Lookup by ID - no project context needed
		resp, err := client.DataSources().GetDataSourceById(ctx, &minderv1.GetDataSourceByIdRequest{
			Id: dataSourceID,
		})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
		dataSource = resp.DataSource
	} else {
		// Lookup by name - search across projects if none specified
		dataSource, err = findInProjects(
			ctx, client, projectID,
			func(ctx context.Context, projID string) (*minderv1.DataSource, error) {
				resp, err := client.DataSources().GetDataSourceByName(ctx, &minderv1.GetDataSourceByNameRequest{
					Name: name,
					Context: &minderv1.ContextV2{
						ProjectId: projID,
					},
				})
				if err != nil {
					return nil, err
				}
				return resp.DataSource, nil
			})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
	}

	return marshalResult(dataSource)
}
