package tools

import (
	"context"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listProjectsInput struct {
	ProjectID string `json:"project_id,omitempty"`
}

func (t *Tools) listProjects(ctx context.Context, input listProjectsInput) (*mcp.CallToolResult, error) {
	client, err := t.getClient(ctx)
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	defer func() { _ = client.Close() }()

	if errResult := checkHealth(ctx, client); errResult != nil {
		return errResult, nil
	}

	projectID := input.ProjectID

	var projects []*minderv1.Project
	if projectID != "" {
		// List child projects of the specified parent
		resp, err := client.Projects().ListChildProjects(ctx, &minderv1.ListChildProjectsRequest{
			Context: &minderv1.ContextV2{
				ProjectId: projectID,
			},
		})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
		projects = resp.Projects
	} else {
		// List all accessible projects
		resp, err := client.Projects().ListProjects(ctx, &minderv1.ListProjectsRequest{})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
		projects = resp.Projects
	}

	return marshalResult(projectList{Projects: nonNil(projects)})
}
