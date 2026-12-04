package tools

import (
	"context"

	minderv1 "github.com/mindersec/minder/pkg/api/protobuf/go/minder/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type listRuleTypesInput struct {
	ProjectID string `json:"project_id,omitempty"`
}

type getRuleTypeInput struct {
	RuleTypeID string `json:"rule_type_id,omitempty"`
	Name       string `json:"name,omitempty"`
	ProjectID  string `json:"project_id,omitempty"`
}

func (t *Tools) listRuleTypes(ctx context.Context, input listRuleTypesInput) (*mcp.CallToolResult, error) {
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
	ruleTypes, err := forEachProject(ctx, client, projectID, func(ctx context.Context, projID string) ([]*minderv1.RuleType, error) {
		resp, err := client.RuleTypes().ListRuleTypes(ctx, &minderv1.ListRuleTypesRequest{
			Context: &minderv1.Context{
				Project: &projID,
			},
		})
		if err != nil {
			return nil, err
		}
		return resp.RuleTypes, nil
	})
	if err != nil {
		return newToolResultError(MapGRPCError(err)), nil
	}

	return marshalResult(ruleTypeList{RuleTypes: nonNil(ruleTypes)})
}

func (t *Tools) getRuleType(ctx context.Context, input getRuleTypeInput) (*mcp.CallToolResult, error) {
	ruleTypeID := input.RuleTypeID
	name := input.Name
	projectID := input.ProjectID

	// Validate parameters
	if errMsg := ValidateLookupParams(ruleTypeID, name, "rule_type_id", paramName, map[string]string{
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

	var ruleType *minderv1.RuleType

	if ruleTypeID != "" {
		// Lookup by ID - no project context needed
		resp, err := client.RuleTypes().GetRuleTypeById(ctx, &minderv1.GetRuleTypeByIdRequest{
			Id: ruleTypeID,
		})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
		ruleType = resp.RuleType
	} else {
		// Lookup by name - search across projects if none specified
		ruleType, err = findInProjects(ctx, client, projectID, func(ctx context.Context, projID string) (*minderv1.RuleType, error) {
			resp, err := client.RuleTypes().GetRuleTypeByName(ctx, &minderv1.GetRuleTypeByNameRequest{
				Name: name,
				Context: &minderv1.Context{
					Project: &projID,
				},
			})
			if err != nil {
				return nil, err
			}
			return resp.RuleType, nil
		})
		if err != nil {
			return newToolResultError(MapGRPCError(err)), nil
		}
	}

	return marshalResult(ruleType)
}
