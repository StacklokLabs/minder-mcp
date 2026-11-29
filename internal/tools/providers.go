package tools

import (
	"context"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listProvidersInput struct {
	ProjectID string  `json:"project_id,omitempty"`
	Cursor    string  `json:"cursor,omitempty"`
	Limit     float64 `json:"limit,omitempty"`
}

type getProviderInput struct {
	Name      string `json:"name"`
	ProjectID string `json:"project_id,omitempty"`
}

func (t *Tools) listProviders(ctx context.Context, input listProvidersInput) (*mcp.CallToolResult, error) {
	client, err := t.getClient(ctx)
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	defer func() { _ = client.Close() }()

	if errResult := checkHealth(ctx, client); errResult != nil {
		return errResult, nil
	}

	projectID := input.ProjectID
	cursor := input.Cursor
	limit := int(input.Limit)

	// Single project mode - preserves pagination
	if projectID != "" {
		reqProto := &minderv1.ListProvidersRequest{
			Context: &minderv1.Context{
				Project: &projectID,
			},
		}
		if cursor != "" {
			reqProto.Cursor = cursor
		}
		if limit > 0 && limit <= 100 {
			reqProto.Limit = int32(limit) //nolint:gosec // limit is bounded by schema validation (1-100)
		}

		resp, err := client.Providers().ListProviders(ctx, reqProto)
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}

		result := map[string]any{
			keyResults: resp.Providers,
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
	providers, err := forEachProject(
		ctx, client, projectID,
		func(ctx context.Context, projID string) ([]*minderv1.Provider, error) {
			reqProto := &minderv1.ListProvidersRequest{
				Context: &minderv1.Context{
					Project: &projID,
				},
			}
			resp, err := client.Providers().ListProviders(ctx, reqProto)
			if err != nil {
				return nil, err
			}
			return resp.Providers, nil
		})
	if err != nil {
		return newToolResultError(MapGRPCError(err)), nil
	}

	result := map[string]any{
		keyResults: providers,
		keyHasMore: false,
	}

	return marshalResult(result)
}

func (t *Tools) getProvider(ctx context.Context, input getProviderInput) (*mcp.CallToolResult, error) {
	client, err := t.getClient(ctx)
	if err != nil {
		return newToolResultError(err.Error()), nil
	}
	defer func() { _ = client.Close() }()

	if errResult := checkHealth(ctx, client); errResult != nil {
		return errResult, nil
	}

	name := input.Name
	projectID := input.ProjectID

	if name == "" {
		return newToolResultError("name is required"), nil
	}

	// Search across projects if none specified
	provider, err := findInProjects(ctx, client, projectID, func(ctx context.Context, projID string) (*minderv1.Provider, error) {
		resp, err := client.Providers().GetProvider(ctx, &minderv1.GetProviderRequest{
			Name: name,
			Context: &minderv1.Context{
				Project: &projID,
			},
		})
		if err != nil {
			return nil, err
		}
		return resp.Provider, nil
	})
	if err != nil {
		return newToolResultError(MapGRPCError(err)), nil
	}

	return marshalResult(provider)
}
