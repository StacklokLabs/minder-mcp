package tools

import (
	"context"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listRepositoriesInput struct {
	ProjectID string  `json:"project_id,omitempty"`
	Provider  string  `json:"provider,omitempty"`
	Cursor    string  `json:"cursor,omitempty"`
	Limit     float64 `json:"limit,omitempty"`
}

type getRepositoryInput struct {
	RepositoryID string `json:"repository_id,omitempty"`
	Owner        string `json:"owner,omitempty"`
	Name         string `json:"name,omitempty"`
	ProjectID    string `json:"project_id,omitempty"`
	Provider     string `json:"provider,omitempty"`
}

func (t *Tools) listRepositories(ctx context.Context, input listRepositoriesInput) (*mcp.CallToolResult, error) {
	client, err := t.getClient(ctx)
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	defer func() { _ = client.Close() }()

	if errResult := checkHealth(ctx, client); errResult != nil {
		return errResult, nil
	}

	projectID := input.ProjectID
	provider := input.Provider
	cursor := input.Cursor
	limit := int(input.Limit)

	// Single project mode - preserves pagination
	if projectID != "" {
		reqProto := &minderv1.ListRepositoriesRequest{
			Context: &minderv1.Context{
				Project: &projectID,
			},
		}
		if provider != "" {
			reqProto.Context.Provider = &provider
		}
		if cursor != "" {
			reqProto.Cursor = cursor
		}
		if limit > 0 && limit <= 100 {
			reqProto.Limit = int64(limit) //nolint:gosec // limit is bounded by schema validation (1-100)
		}

		resp, err := client.Repositories().ListRepositories(ctx, reqProto)
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}

		result := map[string]any{
			keyResults: resp.Results,
		}
		if resp.Cursor != "" {
			result[keyNextCursor] = resp.Cursor
			result[keyHasMore] = true
		} else {
			result[keyHasMore] = false
		}
		return marshalResult(result)
	}

	// Multi-project aggregation - pagination not supported
	repos, err := forEachProject(
		ctx, client, projectID,
		func(ctx context.Context, projID string) ([]*minderv1.Repository, error) {
			reqProto := &minderv1.ListRepositoriesRequest{
				Context: &minderv1.Context{
					Project: &projID,
				},
			}
			if provider != "" {
				reqProto.Context.Provider = &provider
			}
			resp, err := client.Repositories().ListRepositories(ctx, reqProto)
			if err != nil {
				return nil, err
			}
			return resp.Results, nil
		})
	if err != nil {
		return newToolResultError(MapGRPCError(err)), nil
	}

	result := map[string]any{
		keyResults: repos,
		keyHasMore: false,
	}

	return marshalResult(result)
}

func (t *Tools) getRepository(ctx context.Context, input getRepositoryInput) (*mcp.CallToolResult, error) {
	repoID := input.RepositoryID
	owner := input.Owner
	name := input.Name
	projectID := input.ProjectID
	provider := input.Provider

	// Validate parameters
	if errMsg := ValidateRepositoryLookupParams(repoID, owner, name, map[string]string{
		paramProjectID: projectID,
		paramProvider:  provider,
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

	var repository *minderv1.Repository

	if repoID != "" {
		// Lookup by ID - no project context needed
		resp, err := client.Repositories().GetRepositoryById(ctx, &minderv1.GetRepositoryByIdRequest{
			RepositoryId: repoID,
		})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
		repository = resp.Repository
	} else {
		// Lookup by owner/name - search across projects if none specified
		fullName := owner + "/" + name
		repository, err = findInProjects(
			ctx, client, projectID,
			func(ctx context.Context, projID string) (*minderv1.Repository, error) {
				reqProto := &minderv1.GetRepositoryByNameRequest{
					Name: fullName,
					Context: &minderv1.Context{
						Project: &projID,
					},
				}
				if provider != "" {
					reqProto.Context.Provider = &provider
				}
				resp, err := client.Repositories().GetRepositoryByName(ctx, reqProto)
				if err != nil {
					return nil, err
				}
				return resp.Repository, nil
			})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
	}

	return marshalResult(repository)
}
