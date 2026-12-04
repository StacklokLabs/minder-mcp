package tools

import (
	"context"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listArtifactsInput struct {
	ProjectID string `json:"project_id,omitempty"`
	Provider  string `json:"provider,omitempty"`
}

type getArtifactInput struct {
	ArtifactID string `json:"artifact_id,omitempty"`
	Name       string `json:"name,omitempty"`
	ProjectID  string `json:"project_id,omitempty"`
	Provider   string `json:"provider,omitempty"`
}

func (t *Tools) listArtifacts(ctx context.Context, input listArtifactsInput) (*mcp.CallToolResult, error) {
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

	// Use multi-project aggregation when no project_id specified
	artifacts, err := forEachProject(ctx, client, projectID, func(ctx context.Context, projID string) ([]*minderv1.Artifact, error) {
		reqProto := &minderv1.ListArtifactsRequest{
			Context: &minderv1.Context{
				Project: &projID,
			},
		}
		if provider != "" {
			reqProto.Context.Provider = &provider
		}
		resp, err := client.Artifacts().ListArtifacts(ctx, reqProto)
		if err != nil {
			return nil, err
		}
		return resp.Results, nil
	})
	if err != nil {
		return newToolResultError(MapGRPCError(err)), nil
	}

	return marshalResult(artifactList{Artifacts: nonNil(artifacts)})
}

func (t *Tools) getArtifact(ctx context.Context, input getArtifactInput) (*mcp.CallToolResult, error) {
	artifactID := input.ArtifactID
	name := input.Name
	projectID := input.ProjectID
	provider := input.Provider

	// Validate parameters
	if errMsg := ValidateLookupParams(artifactID, name, "artifact_id", paramName, map[string]string{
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

	var artifact *minderv1.Artifact

	if artifactID != "" {
		// Lookup by ID - no project context needed
		resp, err := client.Artifacts().GetArtifactById(ctx, &minderv1.GetArtifactByIdRequest{
			Id: artifactID,
		})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
		artifact = resp.Artifact
	} else {
		// Lookup by name - search across projects if none specified
		artifact, err = findInProjects(ctx, client, projectID, func(ctx context.Context, projID string) (*minderv1.Artifact, error) {
			reqProto := &minderv1.GetArtifactByNameRequest{
				Name: name,
				Context: &minderv1.Context{
					Project: &projID,
				},
			}
			if provider != "" {
				reqProto.Context.Provider = &provider
			}
			resp, err := client.Artifacts().GetArtifactByName(ctx, reqProto)
			if err != nil {
				return nil, err
			}
			return resp.Artifact, nil
		})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
	}

	return marshalResult(artifact)
}
